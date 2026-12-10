package vcsclient

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v74/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jfrog/froggit-go/vcsutils"
)

const (
	testSarifScanContent                           = "{\n    \"version\": \"2.1.0\",\n    \"$schema\": \"https://json.schemastore.org/sarif-2.1.0-rtm.5.json\",\n    \"runs\": [\n      {\n        \"tool\": {\n          \"driver\": {\n            \"informationUri\": \"https://jfrog.com/xray/\",\n            \"name\": \"Xray\",\n            \"rules\": [\n              {\n                \"id\": \"XRAY-174176\",\n                \"shortDescription\": null,\n                \"fullDescription\": {\n                  \"text\": \"json Package for Node.js lib/json.js _parseString() Function -d Argument Handling Local Code Execution Weakness\"\n                },\n                \"properties\": {\n                  \"security-severity\": \"8\"\n                }\n              }\n            ]\n          }\n        },\n        \"results\": [\n          {\n            \"ruleId\": \"XRAY-174176\",\n            \"ruleIndex\": 1,\n            \"message\": {\n              \"text\": \"json 9.0.6. Fixed in Versions: [11.0.0]\"\n            },\n            \"locations\": [\n              {\n                \"physicalLocation\": {\n                  \"artifactLocation\": {\n                    \"uri\": \"package.json\"\n                  }\n                }\n              }\n            ]\n          }\n        ]\n      }\n    ]\n  }"
	mockOrgSecret                                  = "my-mock-secret"
	allowFrogbotWorkflowRepoID               int64 = 42
	allowFrogbotWorkflowPermsPath                  = "/orgs/jfrog/actions/permissions"
	allowFrogbotWorkflowSelectedPath               = allowFrogbotWorkflowPermsPath + "/selected-actions"
	allowFrogbotWorkflowGetPerms                   = "GET " + allowFrogbotWorkflowPermsPath
	allowFrogbotWorkflowPutPerms                   = "PUT " + allowFrogbotWorkflowPermsPath
	allowFrogbotWorkflowGetSelected                = "GET " + allowFrogbotWorkflowSelectedPath
	allowFrogbotWorkflowPutSelected                = "PUT " + allowFrogbotWorkflowSelectedPath
	allowFrogbotWorkflowAddRepo                    = "PUT " + allowFrogbotWorkflowPermsPath + "/repositories/42"
	allowFrogbotWorkflowCallNone                   = allowFrogbotWorkflowPutPerms + ` {"enabled_repositories":"none"}`
	allowFrogbotWorkflowCallSwitch                 = allowFrogbotWorkflowPutPerms + ` {"enabled_repositories":"selected"}`
	allowFrogbotWorkflowCallSelSel                 = allowFrogbotWorkflowPutPerms + ` {"allowed_actions":"selected","enabled_repositories":"selected"}`
	allowFrogbotWorkflowCallSelLocal               = allowFrogbotWorkflowPutPerms + ` {"allowed_actions":"local_only","enabled_repositories":"selected"}`
	allowFrogbotWorkflowCallAllSel                 = allowFrogbotWorkflowPutPerms + ` {"allowed_actions":"selected","enabled_repositories":"all"}`
	allowFrogbotWorkflowCallAllLocal               = allowFrogbotWorkflowPutPerms + ` {"allowed_actions":"local_only","enabled_repositories":"all"}`
	allowFrogbotWorkflowCallFresh                  = allowFrogbotWorkflowPutSelected + ` {"github_owned_allowed":false,"patterns_allowed":["actions/checkout@v*","jfrog/frogbot@v*"],"verified_allowed":false}`
	allowFrogbotWorkflowCallMerged                 = allowFrogbotWorkflowPutSelected + ` {"github_owned_allowed":true,"patterns_allowed":["org/tool@v1","actions/checkout@v*","jfrog/frogbot@v*"],"verified_allowed":false}`
	allowFrogbotWorkflowCallOriginal               = allowFrogbotWorkflowPutSelected + ` {"github_owned_allowed":true,"patterns_allowed":["org/tool@v1"],"verified_allowed":false}`
	allowFrogbotWorkflowCallEmptyMerged            = allowFrogbotWorkflowPutSelected + ` {"github_owned_allowed":true,"patterns_allowed":["actions/checkout@v*","jfrog/frogbot@v*"],"verified_allowed":false}`
	allowFrogbotWorkflowCallEmptyOriginal          = allowFrogbotWorkflowPutSelected + ` {"github_owned_allowed":true,"patterns_allowed":[],"verified_allowed":false}`
	allowFrogbotWorkflowStoredBody                 = `{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":["org/tool@v1"]}`
	allowFrogbotWorkflowOrdinaryAttemptLimit       = 2 * time.Second
	allowFrogbotWorkflowTimeoutCaseLimit           = 100 * time.Millisecond
	allowFrogbotWorkflowDefaultRollbackLimit       = 5 * time.Second
	allowFrogbotWorkflowHoldSafetyLimit            = 5 * time.Second
	allowFrogbotWorkflowRefusedBody                = `{"message":"refused"}`
)

var (
	allowFrogbotWorkflowStored        = allowFrogbotWorkflowReply{body: allowFrogbotWorkflowStoredBody}
	allowFrogbotWorkflowErr5          = allowFrogbotWorkflowReply{status: http.StatusInternalServerError, body: `{"message":"boom"}`}
	allowFrogbotWorkflowConflict      = allowFrogbotWorkflowReply{status: http.StatusConflict, body: `{"message":"conflict"}`}
	allowFrogbotWorkflowRefused       = allowFrogbotWorkflowReply{status: http.StatusForbidden, body: allowFrogbotWorkflowRefusedBody}
	allowFrogbotWorkflowUnprocessable = allowFrogbotWorkflowReply{status: http.StatusUnprocessableEntity, body: allowFrogbotWorkflowRefusedBody}
	allowFrogbotWorkflowHold          = allowFrogbotWorkflowReply{hold: true}
	allowFrogbotWorkflowRateLimit     = allowFrogbotWorkflowReply{
		status:  http.StatusForbidden,
		body:    `{"message":"API rate limit exceeded"}`,
		headers: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Limit": "5000", "X-RateLimit-Reset": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)},
	}
)

type allowFrogbotWorkflowReply struct {
	status  int
	body    string
	headers map[string]string
	hold    bool
	cancel  bool
}

type allowFrogbotWorkflowReplies map[string][]allowFrogbotWorkflowReply

type allowFrogbotWorkflowCase struct {
	name            string
	replies         allowFrogbotWorkflowReplies
	want            []string
	msgs            []string
	wantStatus      int
	wantIs          error
	wantRate        bool
	owner           string
	repoID          int64
	attemptTimeout  time.Duration
	rollbackTimeout time.Duration
	deadline        time.Duration
	flowTimeout     time.Duration
}

type allowFrogbotWorkflowRecorder struct {
	t       *testing.T
	mu      sync.Mutex
	calls   []string
	replies allowFrogbotWorkflowReplies
	cancel  context.CancelFunc
}

func TestGitHubClient_Connection(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, "It's Not Easy Being Green", "/zen", createGitHubHandler)
	defer cleanUp()

	err := client.TestConnection(ctx)
	assert.NoError(t, err)

	err = createBadGitHubClient(t).TestConnection(ctx)
	assert.Error(t, err)
}

func TestGitHubClient_ConnectionWhenContextCancelled(t *testing.T) {
	ctx := context.Background()
	ctxWithCancel, cancel := context.WithCancel(ctx)
	cancel()

	client, cleanUp := createWaitingServerAndClient(t, vcsutils.GitHub, 0)
	defer cleanUp()
	err := client.TestConnection(ctxWithCancel)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestGitHubClient_ConnectionWhenContextTimesOut(t *testing.T) {
	ctx := context.Background()
	ctxWithTimeout, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()

	client, cleanUp := createWaitingServerAndClient(t, vcsutils.GitHub, 50*time.Millisecond)
	defer cleanUp()
	err := client.TestConnection(ctxWithTimeout)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestGitHubClient_ListRepositories(t *testing.T) {
	ctx := context.Background()
	expectedRepo1 := github.Repository{Name: &repo1, Owner: &github.User{Login: &username}}
	expectedRepo2 := github.Repository{Name: &repo2, Owner: &github.User{Login: &username}}
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, []github.Repository{expectedRepo1, expectedRepo2}, "/user/repos?page=1", createGitHubHandler)
	defer cleanUp()

	actualRepositories, err := client.ListRepositories(ctx)
	assert.NoError(t, err)
	assert.Equal(t, actualRepositories, map[string][]string{username: {repo1, repo2}})

	_, err = createBadGitHubClient(t).ListRepositories(ctx)
	assert.Error(t, err)
}

func TestGitHubClient_ListRepositoriesWithPagination(t *testing.T) {
	ctx := context.Background()
	const repo = "repo"
	repos := make([]github.Repository, 0)
	repoNames := make([]string, 0)
	for i := 1; i <= 31; i++ {
		repoName := fmt.Sprintf("%v%v", repo, i)
		repos = append(repos, github.Repository{Name: &repoName, Owner: &github.User{Login: &username}})
		repoNames = append(repoNames, repoName)
	}

	client, cleanUp := createBodyHandlingServerAndClient(t, vcsutils.GitHub, false, repos, "/user/repos",
		http.StatusOK, nil, http.MethodGet, createGitHubWithPaginationHandler)
	defer cleanUp()

	actualRepositories, err := client.ListRepositories(ctx)
	assert.NoError(t, err)
	assert.Equal(t, len(repos), len(actualRepositories[username]))
	assert.Equal(t, repoNames, actualRepositories[username])

	// Test Case 2 - No Items to return
	repos = make([]github.Repository, 0)
	client, cleanUp = createBodyHandlingServerAndClient(t, vcsutils.GitHub, false, repos, "/user/repos",
		http.StatusOK, nil, http.MethodGet, createGitHubWithPaginationHandler)
	defer cleanUp()

	actualRepositories, err = client.ListRepositories(ctx)
	assert.NoError(t, err)
	assert.Nil(t, actualRepositories[username])

	_, err = createBadGitHubClient(t).ListRepositories(ctx)
	assert.Error(t, err)
}

func TestGitHubClient_ListRepositoriesByOwner(t *testing.T) {
	ctx := context.Background()
	// Org listing
	expectedRepo1 := github.Repository{Name: &repo1}
	expectedRepo2 := github.Repository{Name: &repo2}
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false,
		[]github.Repository{expectedRepo1, expectedRepo2},
		fmt.Sprintf("/orgs/%s/repos?page=1", owner), createGitHubHandler)
	defer cleanUp()

	actualRepos, err := client.ListRepositoriesByOwner(ctx, owner)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{repo1, repo2}, actualRepos)

	_, err = createBadGitHubClient(t).ListRepositoriesByOwner(ctx, owner)
	assert.Error(t, err)
}

func TestGitHubClient_ListRepositoriesByOwnerUserFallback(t *testing.T) {
	ctx := context.Background()
	reposJSON, err := json.Marshal([]github.Repository{{Name: &repo1}})
	assert.NoError(t, err)

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, "",
		createGitHubHandlerWithMultiResponse(t, map[string]mockGitHubResponse{
			fmt.Sprintf("/orgs/%s/repos?page=1", owner):  {StatusCode: http.StatusNotFound, Response: []byte(`{}`)},
			fmt.Sprintf("/users/%s/repos?page=1", owner): {StatusCode: http.StatusOK, Response: reposJSON},
		}))
	defer cleanUp()

	actualRepos, err := client.ListRepositoriesByOwner(ctx, owner)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []string{repo1}, actualRepos)
}

func TestGitHubClient_ListBranches(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, []github.Branch{{Name: &branch1}, {Name: &branch2}}, fmt.Sprintf("/repos/jfrog/%s/branches", repo1), createGitHubHandler)
	defer cleanUp()

	actualBranches, err := client.ListBranches(ctx, owner, repo1)
	assert.NoError(t, err)
	assert.ElementsMatch(t, actualBranches, []string{branch1, branch2})

	_, err = createBadGitHubClient(t).ListBranches(ctx, owner, repo1)
	assert.Error(t, err)
}

func TestGitHubClient_CreateWebhook(t *testing.T) {
	ctx := context.Background()
	id := rand.Int63() // #nosec G404
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.Hook{ID: &id}, fmt.Sprintf("/repos/jfrog/%s/hooks", repo1), createGitHubHandler)
	defer cleanUp()

	actualID, token, err := client.CreateWebhook(ctx, owner, repo1, branch1, "https://jfrog.com", vcsutils.Push)
	assert.NoError(t, err)
	assert.NotEmpty(t, token)
	assert.Equal(t, actualID, strconv.FormatInt(id, 10))

	_, _, err = createBadGitHubClient(t).CreateWebhook(ctx, owner, repo1, branch1, "https://jfrog.com", vcsutils.Push)
	assert.Error(t, err)
}

func TestGitHubClient_UpdateWebhook(t *testing.T) {
	ctx := context.Background()
	id := rand.Int63() // #nosec G404
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.Hook{ID: &id}, fmt.Sprintf("/repos/jfrog/%s/hooks/%s", repo1, strconv.FormatInt(id, 10)), createGitHubHandler)
	defer cleanUp()

	err := client.UpdateWebhook(ctx, owner, repo1, branch1, "https://jfrog.com", token, strconv.FormatInt(id, 10),
		vcsutils.PrOpened, vcsutils.PrEdited, vcsutils.PrMerged, vcsutils.PrRejected, vcsutils.TagPushed, vcsutils.TagRemoved)
	assert.NoError(t, err)

	err = createBadGitHubClient(t).UpdateWebhook(ctx, owner, repo1, branch1, "https://jfrog.com", token, strconv.FormatInt(id, 10),
		vcsutils.PrOpened, vcsutils.PrEdited, vcsutils.PrMerged, vcsutils.PrRejected)
	assert.Error(t, err)
}

func TestGitHubClient_DeleteWebhook(t *testing.T) {
	ctx := context.Background()
	id := rand.Int63() // #nosec G404
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.Hook{ID: &id}, fmt.Sprintf("/repos/jfrog/%s/hooks/%s", repo1, strconv.FormatInt(id, 10)), createGitHubHandler)
	defer cleanUp()

	err := client.DeleteWebhook(ctx, owner, repo1, strconv.FormatInt(id, 10))
	assert.NoError(t, err)

	err = createBadGitHubClient(t).DeleteWebhook(ctx, "", "", "")
	assert.Error(t, err)
}

func TestGitHubClient_CreateCommitStatus(t *testing.T) {
	ctx := context.Background()
	ref := "39e5418"
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.RepoStatus{}, fmt.Sprintf("/repos/jfrog/%s/statuses/%s", repo1, ref), createGitHubHandler)
	defer cleanUp()

	err := client.SetCommitStatus(ctx, Error, owner, repo1, ref, "Commit status title", "Commit status description",
		"https://httpbin.org/anything")
	assert.NoError(t, err)

	err = createBadGitHubClient(t).SetCommitStatus(ctx, Error, owner, repo1, ref, "Commit status title", "Commit status description",
		"https://httpbin.org/anything")
	assert.Error(t, err)
}

func TestGitHubClient_getRepositoryVisibility(t *testing.T) {
	visibility := "public"
	assert.Equal(t, Public, getGitHubRepositoryVisibility(&github.Repository{Visibility: &visibility}))
	visibility = "internal"
	assert.Equal(t, Internal, getGitHubRepositoryVisibility(&github.Repository{Visibility: &visibility}))
	visibility = "private"
	assert.Equal(t, Private, getGitHubRepositoryVisibility(&github.Repository{Visibility: &visibility}))
}

func TestGitHubClient_getGitHubCommitState(t *testing.T) {
	assert.Equal(t, "success", getGitHubCommitState(Pass))
	assert.Equal(t, "failure", getGitHubCommitState(Fail))
	assert.Equal(t, "error", getGitHubCommitState(Error))
	assert.Equal(t, "pending", getGitHubCommitState(InProgress))
	assert.Equal(t, "", getGitHubCommitState(5))
}

func TestGitHubClient_DownloadRepository(t *testing.T) {
	archive := createTestTarGz(t, "repo-main/README", []byte("hello"))
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer from-caller", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/repos/jfrog/Hello-World/tarball/test":
			w.Header().Set("Location", server.URL+"/archive")
			w.WriteHeader(http.StatusFound)
		case "/archive":
			_, _ = w.Write(archive)
		case "/repos/jfrog/Hello-World":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"name":"Hello-World",
				"visibility":"private",
				"clone_url":"https://github.example/jfrog/Hello-World.git",
				"ssh_url":"git@github.example:jfrog/Hello-World.git"
			}`))
		default:
			t.Fatalf("unexpected request path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer from-caller")
		return http.DefaultTransport.RoundTrip(req)
	})}
	client, err := NewGitHubClient(VcsInfo{
		APIEndpoint: server.URL,
		HTTPClient:  httpClient,
	}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)

	dir := t.TempDir()
	err = client.DownloadRepository(context.Background(), owner, "Hello-World", "test", dir)
	assert.NoError(t, err)
	fileinfo, err := os.ReadDir(dir)
	assert.NoError(t, err)
	assert.Len(t, fileinfo, 2)
	assert.Equal(t, ".git", fileinfo[0].Name())
	assert.Equal(t, "README", fileinfo[1].Name())

	err = createBadGitHubClient(t).DownloadRepository(context.Background(), owner, "Hello-World", "test", dir)
	assert.Error(t, err)
}

func TestGitHubClient_DownloadRepositoryClosesBodyOnStatusError(t *testing.T) {
	closed := false
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/jfrog/Hello-World/tarball/test":
			w.Header().Set("Location", server.URL+"/archive")
			w.WriteHeader(http.StatusFound)
		case "/archive":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("archive failed"))
		default:
			t.Fatalf("unexpected request path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil || resp == nil || resp.Body == nil || req.URL.Path != "/archive" {
			return resp, err
		}
		resp.Body = &closeTrackingBody{ReadCloser: resp.Body, closed: &closed}
		return resp, nil
	})}
	client, err := NewGitHubClient(VcsInfo{
		APIEndpoint: server.URL,
		HTTPClient:  httpClient,
	}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)

	err = client.DownloadRepository(context.Background(), owner, "Hello-World", "test", t.TempDir())
	assert.Error(t, err)
	assert.True(t, closed)
}

func TestGitHubClient_DownloadRepositoryNilResponseDoesNotPanic(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	dead.Close()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/jfrog/Hello-World/tarball/test" {
			t.Fatalf("unexpected request path %q", r.URL.Path)
		}
		w.Header().Set("Location", dead.URL+"/archive")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	client, err := NewGitHubClient(VcsInfo{APIEndpoint: server.URL}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)

	err = client.DownloadRepository(context.Background(), owner, "Hello-World", "test", t.TempDir())
	assert.Error(t, err)
}

func TestGitHubClient_DownloadArchivePreservesRateLimitError(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	defer server.Close()

	client, err := NewGitHubClient(VcsInfo{APIEndpoint: server.URL}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)

	_, err = client.executeDownloadArchiveFromLink(context.Background(), server.URL)
	var rateErr *github.RateLimitError
	assert.ErrorAs(t, err, &rateErr)
}

func TestGitHubClient_DownloadFileFromRepository(t *testing.T) {
	ctx := context.Background()
	// Positive case: file exists
	// "Hello World!" in base64
	contentB64 := "SGVsbG8gV29ybGQh"
	enc := "base64"
	tpe := "file"
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, &github.RepositoryContent{Content: &contentB64, Encoding: &enc, Type: &tpe}, "/repos/jfrog/repo-1/contents/hello-world?ref=branch-1", createGitHubHandler)
	defer cleanUp()
	content, statusCode, err := client.DownloadFileFromRepo(ctx, owner, repo1, branch1, "hello-world")
	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Equal(t, "Hello World!", string(content))

	// Negative case: file does not exist -> 404
	notFoundBody := []byte(`{"message":"Not Found"}`)
	client404, cleanUp404 := createServerAndClientReturningStatus(t, vcsutils.GitHub, false, notFoundBody, "/repos/jfrog/repo-1/contents/hello-bald?ref=branch-1", http.StatusNotFound, createGitHubHandler)
	defer cleanUp404()
	_, _, err = client404.DownloadFileFromRepo(ctx, owner, repo1, branch1, "hello-bald")
	assert.Error(t, err)

	// Bad client
	_, _, err = createBadGitHubClient(t).DownloadFileFromRepo(ctx, owner, repo1, branch1, "hello")
	assert.Error(t, err)
}

func TestGitHubClient_CreatePullRequest(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.PullRequest{}, "/repos/jfrog/repo-1/pulls", createGitHubHandler)
	defer cleanUp()

	err := client.CreatePullRequest(ctx, owner, repo1, branch1, branch2, "PR title", "PR body")
	assert.NoError(t, err)

	err = createBadGitHubClient(t).CreatePullRequest(ctx, owner, repo1, branch1, branch2, "PR title", "PR body")
	assert.Error(t, err)
}

func TestGitHubClient_UpdatePullRequest(t *testing.T) {
	pullRequestId := 3
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.PullRequest{}, fmt.Sprintf("/repos/jfrog/repo-1/pulls/%v", pullRequestId), createGitHubHandler)
	defer cleanUp()

	err := client.UpdatePullRequest(ctx, owner, repo1, "title", "body", "", pullRequestId, vcsutils.Open)
	assert.NoError(t, err)

	err = client.UpdatePullRequest(ctx, owner, repo1, "title", "body", "master", pullRequestId, vcsutils.Open)
	assert.NoError(t, err)

	err = createBadGitHubClient(t).UpdatePullRequest(ctx, owner, repo1, "title", "body", "master", pullRequestId, vcsutils.Open)
	assert.Error(t, err)
}

func TestGitHubClient_AddPullRequestComment(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.IssueComment{}, "/repos/jfrog/repo-1/issues/1/comments", createGitHubHandler)
	defer cleanUp()

	err := client.AddPullRequestComment(ctx, owner, repo1, "Comment content", 1)
	assert.NoError(t, err)

	err = createBadGitHubClient(t).AddPullRequestComment(ctx, owner, repo1, "Comment content", 1)
	assert.Error(t, err)
}

func TestGitHubClient_AddPullRequestReviewComments(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.PullRequestReview{}, "/repos/jfrog/repo-1/pulls/1/comments", createAddPullRequestReviewCommentHandler)
	defer cleanUp()

	err := client.AddPullRequestReviewComments(ctx, owner, repo1, 1, []PullRequestComment{
		{
			CommentInfo: CommentInfo{Content: "test1"},
			PullRequestDiff: PullRequestDiff{
				NewFilePath:  "requirements.txt",
				NewStartLine: 3,
			},
		},
		{
			CommentInfo: CommentInfo{Content: "test2"},
			PullRequestDiff: PullRequestDiff{
				NewFilePath:  "requirements.txt",
				NewStartLine: 1,
			},
		},
	}...)
	assert.NoError(t, err)

	err = createBadGitHubClient(t).AddPullRequestReviewComments(ctx, owner, repo1, 1, PullRequestComment{
		CommentInfo: CommentInfo{Content: "test1"},
		PullRequestDiff: PullRequestDiff{
			NewFilePath:  "requirements.txt",
			NewStartLine: 3,
		},
	})
	assert.Error(t, err)
}

func TestGitHubClient_ListPullRequestReviewComments(t *testing.T) {
	ctx := context.Background()
	id := int64(1)
	body := "test"
	created := time.Date(1970, time.January, 1, 0, 0, 0, 0, time.UTC)
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, []*github.PullRequestComment{{ID: &id, Body: &body, CreatedAt: &github.Timestamp{Time: created}}}, "/repos/jfrog/repo-1/pulls/1/comments", createGitHubHandler)
	defer cleanUp()

	commentInfo, err := client.ListPullRequestReviewComments(ctx, owner, repo1, 1)
	assert.NoError(t, err)
	assert.Len(t, commentInfo, 1)
	assert.Equal(t, id, commentInfo[0].ID)
	assert.Equal(t, body, commentInfo[0].Content)
	assert.Equal(t, created, commentInfo[0].Created)

	commentInfo, err = createBadGitHubClient(t).ListPullRequestReviewComments(ctx, owner, repo1, 1)
	assert.Empty(t, commentInfo)
	assert.Error(t, err)
}

func TestGitHubClient_GetLatestCommit(t *testing.T) {
	ctx := context.Background()
	response, err := os.ReadFile(filepath.Join("testdata", "github", "commit_list_response.json"))
	assert.NoError(t, err)

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/commits?page=1&per_page=50&sha=master", owner, repo1), createGitHubHandler)
	defer cleanUp()

	result, err := client.GetLatestCommit(ctx, owner, repo1, "master")

	assert.NoError(t, err)
	assert.Equal(t, CommitInfo{
		Hash:          "6dcb09b5b57875f334f61aebed695e2e4193db5e",
		AuthorName:    "Monalisa Octocat",
		CommitterName: "Joconde Octocat",
		Url:           "https://api.github.com/repos/octocat/Hello-World/commits/6dcb09b5b57875f334f61aebed695e2e4193db5e",
		Timestamp:     1302796850,
		Message:       "Fix all the bugs",
		ParentHashes:  []string{"6dcb09b5b57875f334f61aebed695e2e4193db5e"},
		AuthorEmail:   "support@github.com",
	}, result)

	_, err = createBadGitHubClient(t).GetLatestCommit(ctx, owner, repo1, "master")
	assert.Error(t, err)
}

func TestGitHubClient_GetCommits(t *testing.T) {
	ctx := context.Background()
	response, err := os.ReadFile(filepath.Join("testdata", "github", "commit_list_response.json"))
	assert.NoError(t, err)

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/commits?page=1&per_page=50&sha=master", owner, repo1), createGitHubHandler)
	defer cleanUp()

	result, err := client.GetCommits(ctx, owner, repo1, "master")

	assert.NoError(t, err)
	assert.Equal(t, CommitInfo{
		Hash:          "6dcb09b5b57875f334f61aebed695e2e4193db5e",
		AuthorName:    "Monalisa Octocat",
		CommitterName: "Joconde Octocat",
		Url:           "https://api.github.com/repos/octocat/Hello-World/commits/6dcb09b5b57875f334f61aebed695e2e4193db5e",
		Timestamp:     1302796850,
		Message:       "Fix all the bugs",
		ParentHashes:  []string{"6dcb09b5b57875f334f61aebed695e2e4193db5e"},
		AuthorEmail:   "support@github.com",
	}, result[0])
	assert.Equal(t, CommitInfo{
		Hash:          "6dcb09b5b57875f334f61aebed695e2e4193db5e",
		AuthorName:    "Leonardo De Vinci",
		CommitterName: "Leonardo De Vinci",
		Url:           "https://api.github.com/repos/octocat/Hello-World/commits/6dcb09b5b57875f334f61aebed695e2e4193db5e",
		Timestamp:     1302796850,
		Message:       "Fix all the bugs",
		ParentHashes:  []string{"6dcb09b5b57875f334f61aebed695e2e4193db5e"},
		AuthorEmail:   "vinci@github.com",
	}, result[1])

	_, err = createBadGitHubClient(t).GetCommits(ctx, owner, repo1, "master")
	assert.Error(t, err)
}

func TestGitHubClient_GetCommitsWithQueryOptions(t *testing.T) {
	ctx := context.Background()
	response, err := os.ReadFile(filepath.Join("testdata", "github", "commit_list_response.json"))
	assert.NoError(t, err)
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/commits?page=1&per_page=30&since=2021-01-01T00%%3A00%%3A00Z&until=", owner, repo1), createGitHubHandlerForUnknownUrl)
	defer cleanUp()

	options := GitCommitsQueryOptions{
		Since: time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC),
		ListOptions: ListOptions{
			Page:    1,
			PerPage: 30,
		},
	}
	result, err := client.GetCommitsWithQueryOptions(ctx, owner, repo1, options)

	assert.NoError(t, err)
	assert.Equal(t, CommitInfo{
		Hash:          "6dcb09b5b57875f334f61aebed695e2e4193db5e",
		AuthorName:    "Monalisa Octocat",
		CommitterName: "Joconde Octocat",
		Url:           "https://api.github.com/repos/octocat/Hello-World/commits/6dcb09b5b57875f334f61aebed695e2e4193db5e",
		Timestamp:     1302796850,
		Message:       "Fix all the bugs",
		ParentHashes:  []string{"6dcb09b5b57875f334f61aebed695e2e4193db5e"},
		AuthorEmail:   "support@github.com",
	}, result[0])
	assert.Equal(t, CommitInfo{
		Hash:          "6dcb09b5b57875f334f61aebed695e2e4193db5e",
		AuthorName:    "Leonardo De Vinci",
		CommitterName: "Leonardo De Vinci",
		Url:           "https://api.github.com/repos/octocat/Hello-World/commits/6dcb09b5b57875f334f61aebed695e2e4193db5e",
		Timestamp:     1302796850,
		Message:       "Fix all the bugs",
		ParentHashes:  []string{"6dcb09b5b57875f334f61aebed695e2e4193db5e"},
		AuthorEmail:   "vinci@github.com",
	}, result[1])

	_, err = createBadGitHubClient(t).GetCommitsWithQueryOptions(ctx, owner, repo1, options)
	assert.Error(t, err)
}

func TestGitHubClient_GetLatestCommitNotFound(t *testing.T) {
	ctx := context.Background()
	response := []byte(`{
    	"documentation_url": "https://docs.github.com/rest/reference/repos#list-commits",
    	"message": "Not Found"
	}`)

	client, cleanUp := createServerAndClientReturningStatus(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/commits?page=1&per_page=50&sha=master", owner, "unknown"), http.StatusNotFound,
		createGitHubHandler)
	defer cleanUp()

	result, err := client.GetLatestCommit(ctx, owner, "unknown", "master")

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "404 Not Found")
	assert.Empty(t, result)
}

func TestGitHubClient_GetLatestCommitUnknownBranch(t *testing.T) {
	ctx := context.Background()
	response := []byte(`{
    	"documentation_url": "https://docs.github.com/rest/reference/repos#list-commits",
    	"message": "Not Found"
	}`)

	client, cleanUp := createServerAndClientReturningStatus(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/commits?page=1&per_page=50&sha=unknown", owner, repo1), http.StatusNotFound,
		createGitHubHandler)
	defer cleanUp()

	result, err := client.GetLatestCommit(ctx, owner, repo1, "unknown")

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "404 Not Found")
	assert.Empty(t, result)
}

func TestGitHubClient_AddSshKeyToRepository(t *testing.T) {
	ctx := context.Background()
	response := []byte(`{
	 "id": 1,
	 "key": "ssh-rsa AAAA...",
	 "url": "https://api.github.com/repos/octocat/Hello-World/keys/1",
	 "title": "My deploy key",
	 "verified": true,
	 "created_at": "2014-12-10T15:53:42Z",
	 "read_only": true
	}`)

	expectedBody := []byte(`{"key":"ssh-rsa AAAA...","title":"My deploy key","read_only":true}` + "\n")

	client, closeServer := createBodyHandlingServerAndClient(t, vcsutils.GitHub, false,
		response, fmt.Sprintf("/repos/%v/%v/keys", owner, repo1), http.StatusCreated, expectedBody, http.MethodPost,
		createGitHubWithBodyHandler)
	defer closeServer()

	err := client.AddSshKeyToRepository(ctx, owner, repo1, "My deploy key", "ssh-rsa AAAA...", Read)
	assert.NoError(t, err)

	err = createBadGitHubClient(t).AddSshKeyToRepository(ctx, owner, repo1, "My deploy key", "ssh-rsa AAAA...", Read)
	assert.Error(t, err)
}

func TestGitHubClient_AddSshKeyToRepositoryReadWrite(t *testing.T) {
	ctx := context.Background()
	response := []byte(`{
	 "id": 1,
	 "key": "ssh-rsa AAAA...",
	 "url": "https://api.github.com/repos/octocat/Hello-World/keys/1",
	 "title": "My deploy key",
	 "verified": true,
	 "created_at": "2014-12-10T15:53:42Z",
	 "read_only": true
	}`)

	expectedBody := []byte(`{"key":"ssh-rsa AAAA...","title":"My deploy key","read_only":false}` + "\n")

	client, closeServer := createBodyHandlingServerAndClient(t, vcsutils.GitHub, false,
		response, fmt.Sprintf("/repos/%v/%v/keys", owner, repo1), http.StatusCreated, expectedBody, http.MethodPost,
		createGitHubWithBodyHandler)
	defer closeServer()

	err := client.AddSshKeyToRepository(ctx, owner, repo1, "My deploy key", "ssh-rsa AAAA...", ReadWrite)

	assert.NoError(t, err)
}

func TestGitHubClient_GetCommitBySha(t *testing.T) {
	ctx := context.Background()
	sha := "6dcb09b5b57875f334f61aebed695e2e4193db5e"
	response, err := os.ReadFile(filepath.Join("testdata", "github", "commit_single_response.json"))
	assert.NoError(t, err)

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/commits/%s", owner, repo1, sha), createGitHubHandler)
	defer cleanUp()

	result, err := client.GetCommitBySha(ctx, owner, repo1, sha)

	assert.NoError(t, err)
	assert.Equal(t, CommitInfo{
		Hash:          sha,
		AuthorName:    "Monalisa Octocat",
		CommitterName: "Joconde Octocat",
		Url:           "https://api.github.com/repos/octocat/Hello-World/commits/6dcb09b5b57875f334f61aebed695e2e4193db5e",
		Timestamp:     1302796850,
		Message:       "Fix all the bugs",
		ParentHashes:  []string{"5dcb09b5b57875f334f61aebed695e2e4193db5e"},
		AuthorEmail:   "support@github.com",
	}, result)

	_, err = createBadGitHubClient(t).GetCommitBySha(ctx, owner, repo1, sha)
	assert.Error(t, err)
}

func TestGitHubClient_GetCommitByWrongSha(t *testing.T) {
	ctx := context.Background()
	sha := "5dcb09b5b57875f334f61aebed695e2e4193db5e"
	response := []byte(`{
		"message": "No commit found for SHA: 5dcb09b5b57875f334f61aebed695e2e4193db5e"
	}`)

	client, cleanUp := createServerAndClientReturningStatus(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/commits/%s", owner, repo1, sha),
		http.StatusUnprocessableEntity, createGitHubHandler)
	defer cleanUp()

	result, err := client.GetCommitBySha(ctx, owner, repo1, sha)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "No commit found for SHA: 5dcb09b5b57875f334f61aebed695e2e4193db5e")
	assert.Empty(t, result)
}

func TestGitHubClient_GetRepositoryInfo(t *testing.T) {
	ctx := context.Background()
	response, err := os.ReadFile(filepath.Join("testdata", "github", "repository_response.json"))
	assert.NoError(t, err)

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response, "/repos/octocat/Hello-World", createGitHubHandler)
	defer cleanUp()

	info, err := client.GetRepositoryInfo(ctx, "octocat", "Hello-World")
	assert.NoError(t, err)
	assert.Equal(t,
		RepositoryInfo{
			RepositoryVisibility: Public,
			CloneInfo:            CloneInfo{HTTP: "https://github.com/octocat/Hello-World.git", SSH: "git@github.com:octocat/Hello-World.git"},
		},
		info,
	)

	_, err = createBadGitHubClient(t).GetRepositoryInfo(ctx, "octocat", "Hello-World")
	assert.Error(t, err)
}

func TestGitHubClient_CreateLabel(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.Label{}, fmt.Sprintf("/repos/jfrog/%s/labels", repo1), createGitHubHandler)
	defer cleanUp()

	err := client.CreateLabel(ctx, owner, repo1, LabelInfo{
		Name:        labelName,
		Description: "label-description",
		Color:       "001122",
	})
	assert.NoError(t, err)

	err = createBadGitHubClient(t).CreateLabel(ctx, owner, repo1, LabelInfo{
		Name:        labelName,
		Description: "label-description",
		Color:       "001122",
	})
	assert.Error(t, err)
}

func TestGitHubClient_GetLabel(t *testing.T) {
	ctx := context.Background()

	expectedLabel := &LabelInfo{Name: labelName, Description: "label-description", Color: "001122"}
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false,
		github.Label{Name: &expectedLabel.Name, Description: &expectedLabel.Description, Color: &expectedLabel.Color},
		fmt.Sprintf("/repos/jfrog/%s/labels/%s", repo1, url.PathEscape(expectedLabel.Name)), createGitHubHandler)
	defer cleanUp()

	actualLabel, err := client.GetLabel(ctx, owner, repo1, expectedLabel.Name)
	assert.NoError(t, err)

	assert.Equal(t, expectedLabel, actualLabel)
	_, err = createBadGitHubClient(t).GetLabel(ctx, owner, repo1, expectedLabel.Name)
	assert.Error(t, err)
}

func TestGitGubClient_GetLabelNotExisted(t *testing.T) {
	ctx := context.Background()

	client, cleanUp := createBodyHandlingServerAndClient(t, vcsutils.GitHub, false, github.Label{},
		fmt.Sprintf("/repos/jfrog/%s/labels/%s", repo1, "not-existed"), http.StatusNotFound, []byte{}, http.MethodGet, createGitHubWithBodyHandler)
	defer cleanUp()

	actualLabel, err := client.GetLabel(ctx, owner, repo1, "not-existed")
	assert.NoError(t, err)
	assert.Nil(t, actualLabel)
}

func TestGitHubClient_ListPullRequestLabels(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, []*github.Label{{Name: &labelName}}, "/repos/jfrog/repo-1/issues/1/labels", createGitHubHandler)
	defer cleanUp()

	labels, err := client.ListPullRequestLabels(ctx, owner, repo1, 1)
	assert.NoError(t, err)
	assert.Len(t, labels, 1)
	assert.Equal(t, labelName, labels[0])

	_, err = createBadGitHubClient(t).ListPullRequestLabels(ctx, owner, repo1, 1)
	assert.Error(t, err)
}

func TestGitHubClient_ListOpenPullRequests(t *testing.T) {
	ctx := context.Background()
	response, err := os.ReadFile(filepath.Join("testdata", "github", "pull_requests_list_response.json"))
	assert.NoError(t, err)
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/pulls?state=open", owner, repo1), createGitHubHandler)
	defer cleanUp()

	result, err := client.ListOpenPullRequests(ctx, owner, repo1)
	assert.NoError(t, err)
	assert.Len(t, result, 1)
	assert.NoError(t, err)
	assert.EqualValues(t, PullRequestInfo{
		ID:     1347,
		Title:  "Amazing new feature",
		Author: "octocat",
		Source: BranchInfo{Name: "new-topic", Repository: "Hello-World", Owner: owner},
		Target: BranchInfo{Name: "master", Repository: "Hello-World", Owner: owner},
		URL:    "https://github.com/octocat/Hello-World/pull/1347",
		Status: "open",
	}, result[0])

	_, err = createBadGitHubClient(t).ListPullRequestComments(ctx, owner, repo1, 1)
	assert.Error(t, err)

	// With body:
	result, err = client.ListOpenPullRequestsWithBody(ctx, owner, repo1)
	assert.NoError(t, err)
	assert.Len(t, result, 1)
	assert.NoError(t, err)
	assert.EqualValues(t, PullRequestInfo{
		ID:     1347,
		Title:  "Amazing new feature",
		Body:   "hello world",
		Author: "octocat",
		Source: BranchInfo{Name: "new-topic", Repository: "Hello-World", Owner: owner},
		Target: BranchInfo{Name: "master", Repository: "Hello-World", Owner: owner},
		URL:    "https://github.com/octocat/Hello-World/pull/1347",
		Status: "open",
	}, result[0])

	_, err = createBadGitHubClient(t).ListPullRequestComments(ctx, owner, repo1, 1)
	assert.Error(t, err)
}

func TestGitHubClient_GetPullRequestByID(t *testing.T) {
	ctx := context.Background()
	pullRequestId := 1347
	repoName := "Hello-World"
	forkedOwner := owner + "Forked"

	// Successful response
	// This response mimics a pull request from a forked source
	response, err := os.ReadFile(filepath.Join("testdata", "github", "pull_request_info_response.json"))
	assert.NoError(t, err)
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repoName, pullRequestId), createGitHubHandler)
	defer cleanUp()
	result, err := client.GetPullRequestByID(ctx, owner, repoName, pullRequestId)
	assert.NoError(t, err)
	assert.EqualValues(t, PullRequestInfo{
		ID:     int64(pullRequestId),
		Title:  "Amazing new feature",
		Source: BranchInfo{Name: "new-topic", Repository: "Hello-World", Owner: owner},
		Target: BranchInfo{Name: "master", Repository: "Hello-World", Owner: forkedOwner},
		URL:    "https://github.com/octocat/Hello-World/pull/1347",
		Author: "octocat",
		Status: "open",
	}, result)

	// Bad Labels
	badLabels, err := os.ReadFile(filepath.Join("testdata", "github", "pull_request_info_response_bad_labels.json"))
	assert.NoError(t, err)
	badLabelsClient, badLabelClientCleanUp := createServerAndClient(t, vcsutils.GitHub, false, badLabels,
		fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repoName, pullRequestId), createGitHubHandler)
	defer badLabelClientCleanUp()
	_, err = badLabelsClient.GetPullRequestByID(ctx, owner, repoName, pullRequestId)
	assert.Error(t, err)

	// Bad client
	_, err = createBadGitHubClient(t).GetPullRequestByID(ctx, owner, repoName, pullRequestId)
	assert.Error(t, err)

	// Bad Response
	badResponseClient, badResponseCleanUp := createServerAndClient(t, vcsutils.GitHub, false, "{",
		fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repoName, pullRequestId), createGitHubHandler)
	defer badResponseCleanUp()
	_, err = badResponseClient.GetPullRequestByID(ctx, owner, repoName, pullRequestId)
	assert.Error(t, err)

}

func TestGitHubClient_ListPullRequestComments(t *testing.T) {
	ctx := context.Background()
	response, err := os.ReadFile(filepath.Join("testdata", "github", "pull_request_comments_list_response.json"))
	assert.NoError(t, err)
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/issues/1/comments", owner, repo1), createGitHubHandler)
	defer cleanUp()

	result, err := client.ListPullRequestComments(ctx, owner, repo1, 1)
	assert.NoError(t, err)
	assert.Len(t, result, 2)
	expectedCreated, err := time.Parse(time.RFC3339, "2011-04-14T16:00:49Z")
	assert.NoError(t, err)
	assert.Equal(t, CommentInfo{
		ID:      10,
		Content: "Great stuff!",
		Created: expectedCreated,
	}, result[0])

	_, err = createBadGitHubClient(t).ListPullRequestComments(ctx, owner, repo1, 1)
	assert.Error(t, err)
}

func TestGitHubClient_ListPullRequestReviews(t *testing.T) {
	ctx := context.Background()
	response, err := os.ReadFile(filepath.Join("testdata", "github", "pull_request_reviews_response.json"))
	assert.NoError(t, err)
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repo1, 1), createGitHubHandler)
	defer cleanUp()

	result, err := client.ListPullRequestReviews(ctx, owner, repo1, 1)
	assert.NoError(t, err)
	assert.Len(t, result, 1)
	assert.Equal(t, PullRequestReviewDetails{
		ID:          80,
		Reviewer:    "octocat",
		Body:        "This is close to perfect! Please address the suggested inline change.",
		SubmittedAt: "2019-11-17 17:43:43 +0000 UTC",
		CommitID:    "ecdd80bb57125d7ba9641ffaa4d7d2c19d3f3091",
		State:       "CHANGES_REQUESTED",
	}, result[0])

	_, err = createBadGitHubClient(t).ListPullRequestReviews(ctx, owner, repo1, 1)
	assert.Error(t, err)
}

func TestGitHubClient_ListPullRequestsAssociatedWithCommit(t *testing.T) {
	ctx := context.Background()
	response, err := os.ReadFile(filepath.Join("testdata", "github", "pull_requests_associated_with_commit_response.json"))
	assert.NoError(t, err)
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/commits/%s/pulls", owner, repo1, "commitSHA"), createGitHubHandler)
	defer cleanUp()

	result, err := client.ListPullRequestsAssociatedWithCommit(ctx, owner, repo1, "commitSHA")
	assert.NoError(t, err)
	assert.Len(t, result, 1)

	expected := PullRequestInfo{
		ID:   1347,
		Body: "",
		URL:  "https://github.com/octocat/Hello-World/pull/1347",
		Source: BranchInfo{
			Name:       "new-topic",
			Repository: "Hello-World",
			Owner:      "octocat",
		},
		Target: BranchInfo{
			Name:       "master",
			Repository: "Hello-World",
			Owner:      "octocat",
		},
	}

	assert.Equal(t, expected.ID, result[0].ID)
	assert.Equal(t, expected.Body, result[0].Body)
	assert.Equal(t, expected.URL, result[0].URL)
	assert.Equal(t, expected.Source, result[0].Source)
	assert.Equal(t, expected.Target, result[0].Target)

	_, err = createBadGitHubClient(t).ListPullRequestsAssociatedWithCommit(ctx, owner, repo1, "commitSHA")
	assert.Error(t, err)
}

func TestGitHubClient_UnlabelPullRequest(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, &github.PullRequest{}, fmt.Sprintf("/repos/jfrog/repo-1/issues/1/labels/%s", url.PathEscape(labelName)), createGitHubHandler)
	defer cleanUp()

	err := client.UnlabelPullRequest(ctx, owner, repo1, labelName, 1)
	assert.NoError(t, err)

	err = createBadGitHubClient(t).UnlabelPullRequest(ctx, owner, repo1, labelName, 1)
	assert.Error(t, err)
}

func TestGitHubClient_UploadScanningAnalysis(t *testing.T) {
	ctx := context.Background()
	response, err := os.ReadFile(filepath.Join("testdata", "github", "commit_list_response.json"))
	assert.NoError(t, err)
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
		fmt.Sprintf("/repos/%s/%s/commits?page=1&per_page=50&sha=master", owner, repo1), createGitHubSarifUploadHandler)
	defer cleanUp()

	sarifID, err := client.UploadCodeScanning(ctx, owner, repo1, "master", testSarifScanContent)
	assert.NoError(t, err)
	assert.Equal(t, "", sarifID)

	_, err = createBadGitHubClient(t).UploadCodeScanning(ctx, owner, repo1, "master", testSarifScanContent)
	assert.Error(t, err)
}

func TestGitHubClient_UploadScanningWithRef(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil,
		fmt.Sprintf("/repos/%s/%s/code-scanning/sarifs", owner, repo1), createGitHubSarifUploadWithRefHandler)
	defer cleanUp()

	sarifID, err := client.UploadCodeScanningWithRef(ctx, owner, repo1, "refs/pull/123/head", "66d9a06b02a9f3f5fb47bb026a6fa5577647d96e", testSarifScanContent)
	assert.NoError(t, err)
	assert.Equal(t, "", sarifID)

	_, err = createBadGitHubClient(t).UploadCodeScanningWithRef(ctx, owner, repo1, "refs/pull/123/head", "66d9a06b02a9f3f5fb47bb026a6fa5577647d96e", testSarifScanContent)
	assert.Error(t, err)
}

func TestGitHubClient_GetRepositoryEnvironmentInfo(t *testing.T) {
	ctx := context.Background()

	response, err := os.ReadFile(filepath.Join("testdata", "github", "repository_environment_response.json"))
	assert.NoError(t, err)
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response, fmt.Sprintf("/repos/jfrog/repo-1/environments/%s", envName), createGitHubHandler)
	defer cleanUp()

	repositoryEnvironmentInfo, err := client.GetRepositoryEnvironmentInfo(ctx, owner, repo1, envName)
	assert.NoError(t, err)
	assert.Equal(t, envName, repositoryEnvironmentInfo.Name)
	assert.Equal(t, "https://api.github.com/repos/superfrog/test-repo/environments/frogbot", repositoryEnvironmentInfo.Url)
	assert.Equal(t, []string{"superfrog"}, repositoryEnvironmentInfo.Reviewers)

	_, err = createBadGitHubClient(t).GetRepositoryEnvironmentInfo(ctx, owner, repo1, envName)
	assert.Error(t, err)
}

func TestGitHubClient_ExtractGitHubEnvironmentReviewers(t *testing.T) {
	reviewer1, reviewer2 := "reviewer-1", "reviewer-2"
	environment := &github.Environment{
		ProtectionRules: []*github.ProtectionRule{{
			Reviewers: []*github.RequiredReviewer{
				{Reviewer: &repositoryEnvironmentReviewer{Login: reviewer1}},
				{Reviewer: &repositoryEnvironmentReviewer{Login: reviewer2}},
			},
		}},
	}

	actualReviewers, err := extractGitHubEnvironmentReviewers(environment)
	assert.NoError(t, err)
	assert.Equal(t, []string{reviewer1, reviewer2}, actualReviewers)
}

func TestGitHubClient_GetModifiedFiles(t *testing.T) {
	ctx := context.Background()

	t.Run("ok", func(t *testing.T) {
		response, err := os.ReadFile(filepath.Join("testdata", "github", "compare_commits.json"))
		assert.NoError(t, err)

		client, cleanUp := createServerAndClient(
			t,
			vcsutils.GitHub,
			false,
			response,
			"/repos/jfrog/repo-1/compare/sha-1...sha-2?per_page=1",
			createGitHubHandler,
		)
		defer cleanUp()

		fileNames, err := client.GetModifiedFiles(ctx, owner, repo1, "sha-1", "sha-2")
		assert.NoError(t, err)
		assert.Equal(t, []string{
			"README.md",
			"vcsclient/azurerepos.go",
			"vcsclient/azurerepos_test.go",
			"vcsclient/bitbucketcloud.go",
			"vcsclient/bitbucketcloud_test.go",
			"vcsclient/bitbucketcommon.go",
			"vcsclient/bitbucketserver.go",
			"vcsclient/bitbucketserver_test.go",
			"vcsclient/common_test.go",
			"vcsclient/github.go",
			"vcsclient/github_test.go",
			"vcsclient/gitlab.go",
			"vcsclient/gitlab_test.go",
			"vcsclient/gitlabcommon.go",
			"vcsclient/testdata/github/repository_environment_response.json",
			"vcsclient/vcsclient.go",
			"vcsclient/vcsclient_old.go",
		},
			fileNames,
		)
	})

	t.Run("validation fails", func(t *testing.T) {
		client := GitHubClient{}
		_, err := client.GetModifiedFiles(ctx, "", repo1, "sha-1", "sha-2")
		assert.EqualError(t, err, "validation failed: required parameter 'owner' is missing")
		_, err = client.GetModifiedFiles(ctx, owner, "", "sha-1", "sha-2")
		assert.EqualError(t, err, "validation failed: required parameter 'repository' is missing")
		_, err = client.GetModifiedFiles(ctx, owner, repo1, "", "sha-2")
		assert.EqualError(t, err, "validation failed: required parameter 'refBefore' is missing")
		_, err = client.GetModifiedFiles(ctx, owner, repo1, "sha-1", "")
		assert.EqualError(t, err, "validation failed: required parameter 'refAfter' is missing")
	})

	t.Run("failed request", func(t *testing.T) {
		client, cleanUp := createServerAndClientReturningStatus(
			t,
			vcsutils.GitHub,
			true,
			nil,
			"/repos/jfrog/repo-1/compare/sha-1...sha-2?per_page=1",
			http.StatusInternalServerError,
			createGitHubHandler,
		)
		defer cleanUp()
		_, err := client.GetModifiedFiles(ctx, owner, repo1, "sha-1", "sha-2")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "repos/jfrog/repo-1/compare/sha-1...sha-2?per_page=1: 500  []")
	})
}

func TestGitHubClient_TestGetCommitStatus(t *testing.T) {
	ctx := context.Background()
	ref := "5fbf81b31ff7a3b06bd362d1891e2f01bdb2be69"
	t.Run("Empty response", func(t *testing.T) {
		client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, fmt.Sprintf("/repos/jfrog/%s/commits/%s/status", repo1, ref), createGitHubHandler)
		defer cleanUp()
		_, err := client.GetCommitStatuses(ctx, owner, repo1, ref)
		assert.NoError(t, err)
	})
	t.Run("Full response", func(t *testing.T) {
		response, err := os.ReadFile(filepath.Join("testdata", "github", "commits_statuses.json"))
		assert.NoError(t, err)
		client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
			fmt.Sprintf("/repos/jfrog/%s/commits/%s/status", repo1, ref),
			createGitHubHandler)
		defer cleanUp()
		commitStatuses, err := client.GetCommitStatuses(ctx, owner, repo1, ref)
		assert.NoError(t, err)
		assert.Len(t, commitStatuses, 4)
		assert.Equal(t, Pass, commitStatuses[0].State)
		assert.Equal(t, InProgress, commitStatuses[1].State)
		assert.Equal(t, Fail, commitStatuses[2].State)
		assert.Equal(t, Error, commitStatuses[3].State)
	})
	t.Run("Bad response format", func(t *testing.T) {
		response, err := os.ReadFile(filepath.Join("testdata", "github", "commits_statuses_bad_json.json"))
		assert.NoError(t, err)
		client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response,
			fmt.Sprintf("/repos/jfrog/%s/commits/%s/status", repo1, ref),
			createGitHubHandler)
		defer cleanUp()
		_, err = client.GetCommitStatuses(ctx, owner, repo1, ref)
		assert.Error(t, err)
		_, err = createBadGitHubClient(t).GetCommitStatuses(ctx, owner, repo1, ref)
		assert.Error(t, err)
	})
	t.Run("Bad client", func(t *testing.T) {
		client := createBadGitHubClient(t)
		_, err := client.GetCommitStatuses(ctx, owner, repo1, ref)
		assert.Error(t, err)
	})
}

func TestGitHubClient_DeletePullRequestReviewComments(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, "", createGitHubHandlerWithoutExpectedURI)
	defer cleanUp()
	err := client.DeletePullRequestReviewComments(ctx, owner, repo1, 1, []CommentInfo{{ID: 1}, {ID: 2}}...)
	assert.NoError(t, err)
	client = createBadGitHubClient(t)
	err = client.DeletePullRequestReviewComments(ctx, owner, repo1, 1, CommentInfo{ID: 1})
	assert.Error(t, err)
}

func TestGitHubClient_DeletePullRequestComment(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, fmt.Sprintf("/repos/%v/%v/issues/comments/1", owner, repo1), createGitHubHandler)
	defer cleanUp()
	err := client.DeletePullRequestComment(ctx, owner, repo1, 1, 1)
	assert.NoError(t, err)
	client = createBadGitHubClient(t)
	err = client.DeletePullRequestComment(ctx, owner, repo1, 1, 1)
	assert.Error(t, err)
}

func TestGitHubClient_CreateBranch(t *testing.T) {
	ctx := context.Background()
	refResponse := github.Reference{
		Ref: github.Ptr("refs/heads/master"),
		Object: &github.GitObject{
			SHA: github.Ptr("abc123abc123abc123abc123abc123abc123abcd"),
		},
	}
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, refResponse, "", createGitHubHandlerWithoutExpectedURI)
	defer cleanUp()
	err := client.CreateBranch(ctx, owner, repo1, "master", "BranchForTest")
	assert.NoError(t, err)
	client = createBadGitHubClient(t)
	err = client.CreateBranch(ctx, owner, repo1, "master", "BranchForTest")
	assert.Error(t, err)
}

func TestGitHubClient_AllowWorkflows(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, fmt.Sprintf("/orgs/%v/actions/permissions", owner), createGitHubHandler)
	defer cleanUp()
	err := client.AllowWorkflows(ctx, owner)
	assert.NoError(t, err)
	assert.Error(t, client.AllowWorkflows(ctx, ""))
	client = createBadGitHubClient(t)
	err = client.AllowWorkflows(ctx, owner)
	assert.Error(t, err)
}

func TestGitHubClient_TriggerWorkflow(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil,
		fmt.Sprintf("/repos/%s/%s/dispatches", owner, repo1), createGitHubHandler)
	defer cleanUp()
	err := client.TriggerWorkflow(ctx, owner, repo1, "jfrog-auto-fix", map[string]interface{}{
		"component_name":   "org.apache.commons:commons-lang3",
		"affected_version": "3.12.0",
		"fix_version":      "3.14.0",
	})
	assert.NoError(t, err)

	// Bad client should return an error
	err = createBadGitHubClient(t).TriggerWorkflow(ctx, owner, repo1, "jfrog-auto-fix", nil)
	assert.Error(t, err)
}

func TestGitHubClient_AddOrganizationSecret(t *testing.T) {
	ctx := context.Background()
	publicKeyResponse := github.PublicKey{
		KeyID: github.Ptr("key-id"),
		Key:   github.Ptr("mfB0IZfFzP0YoJ4GzRbGVFfuR6MGlwGTi5jJ6EEXa5g="),
	}
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, publicKeyResponse, "", createGitHubHandlerWithoutExpectedURI)
	defer cleanUp()
	err := client.AddOrganizationSecret(ctx, owner, "super-duper-secret", "super-duper-secret-value")
	assert.NoError(t, err)
	client = createBadGitHubClient(t)
	err = client.AddOrganizationSecret(ctx, owner, "super-duper-secret", "super-duper-secret-value")
	assert.Error(t, err)
}

func TestGitHubClient_CheckIfOrgSecretExists(t *testing.T) {
	ctx := context.Background()
	secretResponse := github.Secret{Name: mockOrgSecret}
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, secretResponse,
		fmt.Sprintf("/orgs/jfrog/actions/secrets/%s", mockOrgSecret), createGitHubHandler)
	defer cleanUp()

	exists, err := client.CheckIfOrgSecretExists(ctx, owner, mockOrgSecret)
	assert.NoError(t, err)
	assert.True(t, exists)
}

func TestGitHubClient_CheckIfOrgSecretExistsNotFound(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createBodyHandlingServerAndClient(t, vcsutils.GitHub, false, github.Secret{},
		"/orgs/jfrog/actions/secrets/not-existed", http.StatusNotFound, []byte{}, http.MethodGet, createGitHubWithBodyHandler)
	defer cleanUp()

	exists, err := client.CheckIfOrgSecretExists(ctx, owner, "not-existed")
	assert.NoError(t, err)
	assert.False(t, exists)
}

func TestGitHubClient_CheckIfOrgSecretExistsError(t *testing.T) {
	ctx := context.Background()
	exists, err := createBadGitHubClient(t).CheckIfOrgSecretExists(ctx, owner, mockOrgSecret)
	assert.Error(t, err)
	assert.False(t, exists)
}

func TestGitHubClient_CreateOrgVariable(t *testing.T) {
	ctx := context.Background()
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.ActionsVariable{},
		"/orgs/jfrog/actions/variables", createGitHubHandler)
	defer cleanUp()

	// Test with default visibility "all"
	err := client.CreateOrgVariable(ctx, owner, "JF_URL", "test.jfrogdev.org")
	assert.NoError(t, err)

	// Test with bad client
	err = createBadGitHubClient(t).CreateOrgVariable(ctx, owner, "JF_URL", "test.jfrogdev.org")
	assert.Error(t, err)
}

func TestGitHubClient_CommitAndPushFiles(t *testing.T) {
	ctx := context.Background()
	sourceBranch := "feature-branch"
	filesToCommit := []FileToCommit{
		{Path: "example.txt", Content: "example content"},
		{Path: "example2.txt", Content: "example content 2"},
	}
	expectedResponses := map[string]mockGitHubResponse{
		"/repos/jfrog/repo-1/git/ref/heads/feature-branch": {
			StatusCode: 200,
			Response: mustMarshal(&github.Reference{
				Ref: github.Ptr("refs/heads/feature-branch"),
				Object: &github.GitObject{
					SHA: github.Ptr("abc123abc123abc123abc123abc123abc123abcd"),
				},
			}),
		},
		"/repos/jfrog/repo-1/git/commits/abc123abc123abc123abc123abc123abc123abcd": {
			StatusCode: 200,
			Response: mustMarshal(&github.Commit{
				SHA: github.Ptr("abc123abc123abc123abc123abc123abc123abcd"),
				Tree: &github.Tree{
					SHA: github.Ptr("def456def456def456def456def456def456defa"),
				},
			}),
		},
		"/repos/jfrog/repo-1/git/blobs": {
			StatusCode: 201,
			Response: mustMarshal(&github.Blob{
				SHA: github.Ptr("blobsha1234567890abcdef1234567890abcdef1234"),
			}),
		},
		"/repos/jfrog/repo-1/git/trees": {
			StatusCode: 201,
			Response: mustMarshal(&github.Tree{
				SHA: github.Ptr("tree789tree789tree789tree789tree789tree789"),
			}),
		},
		"/repos/jfrog/repo-1/git/commits": {
			StatusCode: 201,
			Response: mustMarshal(&github.Commit{
				SHA: github.Ptr("commit123commit123commit123commit123commit123"),
			}),
		},
		"/repos/jfrog/repo-1/git/refs/heads/feature-branch": {
			StatusCode: 200,
			Response: mustMarshal(&github.Reference{
				Ref: github.Ptr("refs/heads/feature-branch"),
				Object: &github.GitObject{
					SHA: github.Ptr("commit123commit123commit123commit123commit123"),
				},
			}),
		},
	}

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, "", createGitHubHandlerWithMultiResponse(t, expectedResponses))
	defer cleanUp()
	err := client.CommitAndPushFiles(ctx, owner, repo1, sourceBranch, "generic commit message", "example", "example@jfrog.com", filesToCommit)
	assert.NoError(t, err)
	client = createBadGitHubClient(t)
	err = client.CommitAndPushFiles(ctx, owner, repo1, sourceBranch, "generic commit message", "example", "example@jfrog.com", filesToCommit)
	assert.Error(t, err)
}

func TestGitHubClient_GetRepoCollaborators(t *testing.T) {
	ctx := context.Background()
	response := []*github.User{
		{Login: github.Ptr("example")},
	}
	affiliation := "direct"
	permission := "maintain"
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response, fmt.Sprintf("/repos/%v/%v/collaborators?affiliation=%v&permission=%v", owner, repo1, affiliation, permission), createGitHubHandler)
	defer cleanUp()
	collaborators, err := client.GetRepoCollaborators(ctx, owner, repo1, "direct", "maintain")
	assert.NoError(t, err)
	assert.Len(t, collaborators, 1)
	assert.Equal(t, collaborators[0], *response[0].Login)
	client = createBadGitHubClient(t)
	_, err = client.GetRepoCollaborators(ctx, owner, repo1, "direct", "maintain")
	assert.Error(t, err)
}

func TestGitHubClient_GetRepoTeamsByPermissions(t *testing.T) {
	ctx := context.Background()
	response := []*github.Team{
		{
			Name:       github.Ptr("dev-team"),
			Slug:       github.Ptr("dev-team"),
			ID:         github.Ptr(int64(1234567)),
			Permission: github.Ptr("maintain"),
		},
	}
	permissions := []string{"maintain"}

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, response, fmt.Sprintf("/repos/%v/%v/teams", owner, repo1), createGitHubHandler)
	defer cleanUp()
	teams, err := client.GetRepoTeamsByPermissions(ctx, owner, repo1, permissions)
	assert.NoError(t, err)
	assert.Len(t, teams, 1)
	assert.Equal(t, teams[0], response[0].GetID())
	client = createBadGitHubClient(t)
	_, err = client.GetRepoTeamsByPermissions(ctx, owner, repo1, permissions)
	assert.Error(t, err)
}

func TestGitHubClient_CreateOrUpdateEnvironment(t *testing.T) {
	ctx := context.Background()
	teams := []int64{123467}
	environment := "frogbot"

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, fmt.Sprintf("/repos/%v/%v/environments/%v", owner, repo1, environment), createGitHubHandler)
	defer cleanUp()
	err := client.CreateOrUpdateEnvironment(ctx, owner, repo1, environment, teams, nil)
	assert.NoError(t, err)
	client = createBadGitHubClient(t)
	err = client.CreateOrUpdateEnvironment(ctx, owner, repo1, environment, teams, nil)
	assert.Error(t, err)
}

func TestGitHubClient_MergePullRequest(t *testing.T) {
	ctx := context.Background()
	prNumber := 1
	commitMessage := "merge"

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, fmt.Sprintf("/repos/%v/%v/pulls/%v/%v", owner, repo1, prNumber, commitMessage), createGitHubHandler)
	defer cleanUp()
	err := client.MergePullRequest(ctx, owner, repo1, prNumber, commitMessage)
	assert.NoError(t, err)
	client = createBadGitHubClient(t)
	err = client.MergePullRequest(ctx, owner, repo1, prNumber, commitMessage)
	assert.Error(t, err)
}

func TestGitHubClient_CreatePullRequestDetailed(t *testing.T) {
	ctx := context.Background()
	expectedURL := "https://github.com/jfrog/repo1/pull/875"
	expectedPrNumber := 1234
	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, github.PullRequest{Number: github.Ptr(expectedPrNumber), HTMLURL: github.Ptr(expectedURL)}, "/repos/jfrog/repo-1/pulls", createGitHubHandler)
	defer cleanUp()

	prInfo, err := client.CreatePullRequestDetailed(ctx, owner, repo1, branch1, branch2, "PR title", "PR body")
	assert.NoError(t, err)
	assert.Equal(t, expectedPrNumber, prInfo.Number)
	assert.Equal(t, expectedURL, prInfo.URL)

	_, err = createBadGitHubClient(t).CreatePullRequestDetailed(ctx, owner, repo1, branch1, branch2, "PR title", "PR body")
	assert.Error(t, err)
}

func createBadGitHubClient(t *testing.T) VcsClient {
	client, err := NewClientBuilder(vcsutils.GitHub).ApiEndpoint("https://badendpoint").Build()
	assert.NoError(t, err)
	return client
}

func createGitHubWithBodyHandler(t *testing.T, expectedURI string, response []byte, expectedRequestBody []byte,
	expectedStatusCode int, expectedHttpMethod string) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, expectedHttpMethod, request.Method)
		assert.Equal(t, expectedURI, request.RequestURI)
		assert.Equal(t, "Bearer "+token, request.Header.Get("Authorization"))

		b, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		assert.Equal(t, expectedRequestBody, b)

		writer.WriteHeader(expectedStatusCode)
		_, err = writer.Write(response)
		assert.NoError(t, err)
	}
}

func createGitHubWithPaginationHandler(t *testing.T, _ string, response []byte, _ []byte, expectedStatusCode int, expectedHttpMethod string) http.HandlerFunc {
	var repos []github.Repository
	err := json.Unmarshal(response, &repos)
	assert.NoError(t, err)
	const (
		defaultPerPage = 30
		perPageKey     = "perPage"
		pageKey        = "page"
		link           = "Link"
	)
	count := len(repos)
	return func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, expectedHttpMethod, request.Method)
		pageSize := defaultPerPage
		page := 1
		uri, err := url.Parse(request.RequestURI)
		assert.NoError(t, err)
		if uri.Query().Has(perPageKey) {
			pageSize, err = strconv.Atoi(uri.Query().Get(perPageKey))
			assert.NoError(t, err)
		}
		if uri.Query().Has(pageKey) {
			page, err = strconv.Atoi(uri.Query().Get(pageKey))
			assert.NoError(t, err)
			if page <= 0 {
				page = 1
			}
		}

		lastPage := int(math.Ceil(float64(count) / float64(pageSize)))
		lastLink := fmt.Sprintf("<https://api.github.com/user/repos?page=%v>; rel=\"last\"", lastPage) //https://docs.github.com/en/rest/guides/traversing-with-pagination

		writer.Header().Add(link, lastLink)
		writer.WriteHeader(expectedStatusCode)

		var pageItems []github.Repository
		if page <= lastPage {
			low := (page - 1) * pageSize
			high := page * pageSize
			if (count - page*pageSize) < 0 {
				high = count
			}
			pageItems = repos[low:high]
		}

		pageResponse, err := json.Marshal(pageItems)
		assert.NoError(t, err)

		_, err = writer.Write(pageResponse)
		assert.NoError(t, err)
	}
}

func createGitHubHandler(t *testing.T, expectedURI string, response []byte, expectedStatusCode int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, expectedURI, r.RequestURI)
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		if strings.Contains(r.RequestURI, "tarball") {
			w.Header().Add("Location", string(response))
			w.WriteHeader(expectedStatusCode)
			return
		}
		w.WriteHeader(expectedStatusCode)
		_, err := w.Write(response)
		assert.NoError(t, err)
	}
}

// Similar to createGitHubHandler but without checking if the expectedURI is equal to the request URI, only if it contained in the request URI.
func createGitHubHandlerForUnknownUrl(t *testing.T, expectedURI string, response []byte, expectedStatusCode int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Contains(t, r.RequestURI, expectedURI)
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		if strings.Contains(r.RequestURI, "tarball") {
			w.Header().Add("Location", string(response))
			w.WriteHeader(expectedStatusCode)
			return
		}
		w.WriteHeader(expectedStatusCode)
		_, err := w.Write(response)
		assert.NoError(t, err)
	}
}

func createGitHubHandlerWithoutExpectedURI(t *testing.T, _ string, response []byte, expectedStatusCode int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		if strings.Contains(r.RequestURI, "tarball") {
			w.Header().Add("Location", string(response))
			w.WriteHeader(expectedStatusCode)
			return
		}
		w.WriteHeader(expectedStatusCode)
		_, err := w.Write(response)
		assert.NoError(t, err)
	}
}

func createAddPullRequestReviewCommentHandler(t *testing.T, expectedURI string, response []byte, expectedStatusCode int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == "/repos/jfrog/repo-1/pulls/1/commits" {
			commits, err := os.ReadFile(filepath.Join("testdata", "github", "commit_list_response.json"))
			assert.NoError(t, err)
			_, err = w.Write(commits)
			assert.NoError(t, err)
			return
		}
		assert.Equal(t, expectedURI, r.RequestURI)
		w.WriteHeader(expectedStatusCode)
		_, err := w.Write(response)
		assert.NoError(t, err)
	}
}

func handleSarifUploadRequest(t *testing.T, w http.ResponseWriter, r *http.Request, expectedCommitSHA string, expectedRef string) {
	body, err := io.ReadAll(r.Body)
	assert.NoError(t, err)
	bodyAsString := string(body)
	if !strings.Contains(bodyAsString, expectedCommitSHA) {
		assert.Fail(t, "Unexpected Commit SHA")
	}
	if expectedRef != "" && !strings.Contains(bodyAsString, expectedRef) {
		assert.Fail(t, "Unexpected Ref")
	}
	w.WriteHeader(http.StatusOK)
	_, err = w.Write([]byte(`{"id" : "b16b0368-01b9-11ed-90a3-cabff0b8ad31", "url": ""}`))
	assert.NoError(t, err)
}

func createGitHubSarifUploadHandler(t *testing.T, _ string, _ []byte, _ int) http.HandlerFunc {
	resultSHA := "66d9a06b02a9f3f5fb47bb026a6fa5577647d96e"
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		switch r.RequestURI {
		case "/repos/jfrog/repo-1/commits?page=1&per_page=50&sha=master":
			w.WriteHeader(http.StatusOK)
			repositoryCommits := []*github.RepositoryCommit{
				{
					SHA: &resultSHA,
				},
			}
			jsonRepositoryCommits, err := json.Marshal(repositoryCommits)
			assert.NoError(t, err)
			_, err = w.Write(jsonRepositoryCommits)
			assert.NoError(t, err)
		case "/repos/jfrog/repo-1/code-scanning/sarifs":
			handleSarifUploadRequest(t, w, r, resultSHA, "")
		default:
			assert.Fail(t, "Unexpected Request URI", r.RequestURI)
		}
	}
}

func createGitHubSarifUploadWithRefHandler(t *testing.T, _ string, _ []byte, _ int) http.HandlerFunc {
	resultSHA := "66d9a06b02a9f3f5fb47bb026a6fa5577647d96e"
	expectedRef := "refs/pull/123/head"
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		switch r.RequestURI {
		case "/repos/jfrog/repo-1/code-scanning/sarifs":
			handleSarifUploadRequest(t, w, r, resultSHA, expectedRef)
		default:
			assert.Fail(t, "Unexpected Request URI", r.RequestURI)
		}
	}
}

func TestGitHubClient_UsesCallerHTTPClientInsteadOfToken(t *testing.T) {
	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`"Keep it logically awesome."`))
	}))
	defer server.Close()

	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer from-caller")
		return http.DefaultTransport.RoundTrip(req)
	})}
	client, err := NewGitHubClient(VcsInfo{
		APIEndpoint: server.URL,
		Token:       "must-not-be-sent",
		HTTPClient:  httpClient,
	}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)

	err = client.TestConnection(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, "Bearer from-caller", auth)
}

func TestGitHubClient_WarnsWhenTokenIgnored(t *testing.T) {
	logger := &recordingLogger{}
	_, err := NewGitHubClient(VcsInfo{
		Token:      "secret",
		HTTPClient: &http.Client{},
	}, logger)
	assert.NoError(t, err)
	assert.Equal(t, []string{"GitHub token is ignored because an HTTP client was provided"}, logger.warnings)

	logger = &recordingLogger{}
	_, err = NewGitHubClient(VcsInfo{HTTPClient: &http.Client{}}, logger)
	assert.NoError(t, err)
	assert.Empty(t, logger.warnings)

	logger = &recordingLogger{}
	_, err = NewGitHubClient(VcsInfo{Token: "secret"}, logger)
	assert.NoError(t, err)
	assert.Empty(t, logger.warnings)
}

func TestGitHubClient_DisableRateLimitRetriesCallsOnce(t *testing.T) {
	calls := 0
	client := &GitHubClient{
		vcsInfo: VcsInfo{DisableRateLimitRetries: true},
		rateLimitRetryExecutor: GitHubRateLimitRetryExecutor{RetryExecutor: vcsutils.RetryExecutor{
			Logger:                   vcsutils.EmptyLogger{},
			MaxRetries:               maxRetries,
			RetriesIntervalMilliSecs: retriesIntervalMilliSecs,
		}},
	}
	started := time.Now()
	err := client.runWithRateLimitRetries(func() (*github.Response, error) {
		calls++
		return &github.Response{Response: &http.Response{
			StatusCode: http.StatusForbidden,
			Body:       io.NopCloser(strings.NewReader("secondary rate limit")),
		}}, errors.New("secondary rate limit")
	})
	assert.Error(t, err)
	assert.Equal(t, 1, calls)
	assert.Less(t, time.Since(started), time.Second)
}

func TestGitHubClient_DisableRateLimitRetriesDisablesGoGitHubPreflight(t *testing.T) {
	calls := 0
	reset := time.Now().Add(time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
			return
		}
		_, _ = w.Write([]byte(`"Keep it logically awesome."`))
	}))
	defer server.Close()

	client, err := NewGitHubClient(VcsInfo{
		APIEndpoint:             server.URL,
		DisableRateLimitRetries: true,
	}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)

	err = client.TestConnection(context.Background())
	var rateLimitErr *github.RateLimitError
	assert.ErrorAs(t, err, &rateLimitErr)

	err = client.TestConnection(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, 2, calls, "the second call must reach the injected transport")
}

func TestGitHubClient_KeepRateLimitPreflightShortCircuitsKnownLimit(t *testing.T) {
	calls := 0
	reset := time.Now().Add(time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	defer server.Close()

	client, err := NewGitHubClient(VcsInfo{
		APIEndpoint:             server.URL,
		DisableRateLimitRetries: true,
		KeepRateLimitPreflight:  true,
	}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)

	var rateLimitErr *github.RateLimitError
	err = client.TestConnection(context.Background())
	assert.ErrorAs(t, err, &rateLimitErr)
	assert.Equal(t, 1, calls)

	err = client.TestConnection(context.Background())
	assert.ErrorAs(t, err, &rateLimitErr)
	assert.Equal(t, 1, calls, "a known limit must short-circuit without reaching GitHub")
}

func TestBuildGithubClient_RateLimitPreflightFlags(t *testing.T) {
	tests := []struct {
		name             string
		vcsInfo          VcsInfo
		wantPreflightOff bool
	}{
		{
			name:             "default keeps go-github preflight",
			vcsInfo:          VcsInfo{},
			wantPreflightOff: false,
		},
		{
			name:             "disabling retries also disables go-github preflight",
			vcsInfo:          VcsInfo{DisableRateLimitRetries: true},
			wantPreflightOff: true,
		},
		{
			name:             "keeping preflight overrides disabled retries",
			vcsInfo:          VcsInfo{DisableRateLimitRetries: true, KeepRateLimitPreflight: true},
			wantPreflightOff: false,
		},
		{
			name:             "keeping preflight alone changes nothing",
			vcsInfo:          VcsInfo{KeepRateLimitPreflight: true},
			wantPreflightOff: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ghClient, err := buildGithubClient(tt.vcsInfo, vcsutils.EmptyLogger{})
			assert.NoError(t, err)
			assert.Equal(t, tt.wantPreflightOff, ghClient.DisableRateLimitCheck)
		})
	}
}

func TestGitHubClient_ListRepositoriesByOwnerDoesNotFallbackOnRateLimit(t *testing.T) {
	orgCalls := 0
	userCalls := 0
	reset := time.Now().Add(time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/orgs/"):
			orgCalls++
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		case strings.HasPrefix(r.URL.Path, "/users/"):
			userCalls++
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Fatalf("unexpected request path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	client, err := NewGitHubClient(VcsInfo{
		APIEndpoint:             server.URL,
		DisableRateLimitRetries: true,
	}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)

	_, err = client.ListRepositoriesByOwner(context.Background(), owner)
	var rateLimitErr *github.RateLimitError
	assert.ErrorAs(t, err, &rateLimitErr)
	assert.Equal(t, 1, orgCalls)
	assert.Zero(t, userCalls, "rate limits must not be mistaken for a non-organization owner")
}

func TestGitHubClient_DownloadFilePreservesRateLimitError(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	defer server.Close()

	client, err := NewGitHubClient(VcsInfo{
		APIEndpoint:             server.URL,
		DisableRateLimitRetries: true,
	}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)

	_, _, err = client.DownloadFileFromRepo(context.Background(), owner, repo1, branch1, "README.md")
	var rateLimitErr *github.RateLimitError
	assert.ErrorAs(t, err, &rateLimitErr)
}

func TestGitHubClient_APIEndpointConfiguresUploadURL(t *testing.T) {
	client, err := NewGitHubClient(VcsInfo{APIEndpoint: "https://github.example/api/v3"}, vcsutils.EmptyLogger{})
	assert.NoError(t, err)
	assert.Equal(t, "https://github.example/api/v3/", client.ghClient.BaseURL.String())
	assert.Equal(t, "https://github.example/api/v3/", client.ghClient.UploadURL.String())
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type closeTrackingBody struct {
	io.ReadCloser
	closed *bool
}

func (b *closeTrackingBody) Close() error {
	*b.closed = true
	return b.ReadCloser.Close()
}

type recordingLogger struct {
	vcsutils.EmptyLogger
	warnings []string
}

func (l *recordingLogger) Warn(a ...interface{}) {
	l.warnings = append(l.warnings, fmt.Sprint(a...))
}

func createTestTarGz(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	assert.NoError(t, tarWriter.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o600,
		Size: int64(len(content)),
	}))
	_, err := tarWriter.Write(content)
	assert.NoError(t, err)
	assert.NoError(t, tarWriter.Close())
	assert.NoError(t, gzipWriter.Close())
	return buffer.Bytes()
}

func TestShouldRetryIfRateLimitExceeded(t *testing.T) {
	// Test case 1: ghResponse is nil
	toRetry := shouldRetryIfRateLimitExceeded(nil, nil)
	assert.False(t, toRetry)

	// Test case 2: ghResponse StatusCode is not rate limit related
	mockResponse := &github.Response{
		Response: &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader([]byte("")))},
	}
	toRetry = shouldRetryIfRateLimitExceeded(mockResponse, nil)
	assert.False(t, toRetry)

	// Test case 3: Request error indicates rate limit abuse
	mockResponse.StatusCode = http.StatusTooManyRequests
	var abuseRateLimitErr *github.AbuseRateLimitError
	toRetry = shouldRetryIfRateLimitExceeded(mockResponse, abuseRateLimitErr)
	assert.False(t, toRetry)

	// Test case 4: Response body contains 'rate limit'
	mockResponse.StatusCode = http.StatusForbidden
	mockResponse.Body = io.NopCloser(bytes.NewReader([]byte("This response contains rate limit")))
	toRetry = shouldRetryIfRateLimitExceeded(mockResponse, nil)
	assert.True(t, toRetry)
}

func TestIsRateLimitAbuseError(t *testing.T) {
	// type `Error`, should return false
	isRateLimitAbuseErr := isRateLimitAbuseError(errors.New("hello"))
	assert.False(t, isRateLimitAbuseErr)

	// type `RateLimitError`, should return true
	isRateLimitAbuseErr = isRateLimitAbuseError(&github.RateLimitError{})
	assert.True(t, isRateLimitAbuseErr)

	// type `AbuseRateLimitError`, should return true
	isRateLimitAbuseErr = isRateLimitAbuseError(&github.AbuseRateLimitError{})
	assert.True(t, isRateLimitAbuseErr)
}

func mustMarshal(v interface{}) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("failed to marshal: %v", err))
	}
	return data
}

type mockGitHubResponse struct {
	StatusCode int
	Response   []byte
}

func createGitHubHandlerWithMultiResponse(t *testing.T, expectedResponses map[string]mockGitHubResponse) func(*testing.T, string, []byte, int) http.HandlerFunc {
	return func(_ *testing.T, _ string, _ []byte, _ int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			// Look up the expected response for the URI
			resp, ok := expectedResponses[r.RequestURI]
			assert.True(t, ok, "unexpected URI: %s", r.RequestURI)

			// Check the Authorization header
			assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))

			// Handle special case for "tarball"
			if strings.Contains(r.RequestURI, "tarball") {
				w.Header().Add("Location", string(resp.Response))
				w.WriteHeader(resp.StatusCode)
				return
			}

			// Write the response for the general case
			w.WriteHeader(resp.StatusCode)
			_, err := w.Write(resp.Response)
			assert.NoError(t, err)
		}
	}
}

func TestGitHubClient_ListAppRepositories(t *testing.T) {
	ctx := context.Background()
	response := `{
	  "total_count": 1,
	  "repositories": [
	    {
	      "id": 1296269,
	      "node_id": "MDEwOlJlcG9zaXRvcnkxMjk2MjY5",
	      "name": "Hello-World",
	      "full_name": "octocat/Hello-World",
	      "owner": {
	        "login": "octocat",
	        "id": 1
	      },
	      "private": false,
	      "description": "This your first repo!",
	      "html_url": "https://github.com/octocat/Hello-World",
	      "clone_url": "https://github.com/octocat/Hello-World.git",
	      "ssh_url": "git@github.com:octocat/Hello-World.git",
	      "default_branch": "main"
	    }
	  ]
	}`

	client, cleanUp := createServerAndClient(
		t,
		vcsutils.GitHub,
		false,
		[]byte(response),
		"/installation/repositories?page=1",
		createGitHubHandler,
	)
	defer cleanUp()

	repos, err := client.ListAppRepositories(ctx)
	assert.NoError(t, err)
	assert.Len(t, repos, 1)
	repoInfo := repos[0]
	assert.Equal(t, int64(1296269), repoInfo.ID)
	assert.Equal(t, "Hello-World", repoInfo.Name)
	assert.Equal(t, "octocat/Hello-World", repoInfo.FullName)
	assert.Equal(t, "octocat", repoInfo.Owner)
	assert.Equal(t, false, repoInfo.Private)
	assert.Equal(t, "This your first repo!", repoInfo.Description)
	assert.Equal(t, "https://github.com/octocat/Hello-World", repoInfo.URL)
	assert.Equal(t, "https://github.com/octocat/Hello-World.git", repoInfo.CloneURL)
	assert.Equal(t, "git@github.com:octocat/Hello-World.git", repoInfo.SSHURL)
	assert.Equal(t, "main", repoInfo.DefaultBranch)

	// Negative test: bad client
	_, err = createBadGitHubClient(t).ListAppRepositories(ctx)
	assert.Error(t, err)
}

func TestGithubClient_UploadSnapshotToDependencyGraph(t *testing.T) {
	ctx := context.Background()
	expectedURI := fmt.Sprintf("/repos/%s/%s/dependency-graph/snapshots", owner, repo1)

	resolvedPackages := make(map[string]*ResolvedDependency)
	resolvedPackages["@actions/core"] = &ResolvedDependency{
		PackageURL:   "pkg:/npm/%40actions/core@1.1.9",
		Relationship: "direct",
		Dependencies: []string{"@actions/http-client"},
	}
	resolvedPackages["@actions/http-client"] = &ResolvedDependency{
		PackageURL:   "pkg:/npm/%40actions/http-client@1.0.1",
		Relationship: "indirect",
		Dependencies: []string{"tunnel"},
	}
	resolvedPackages["tunnel"] = &ResolvedDependency{
		PackageURL:   "pkg:/npm/tunnel@0.0.6",
		Relationship: "indirect",
	}

	manifests := make(map[string]*Manifest)
	manifests["package-lock.json"] = &Manifest{
		Name:     "package-lock.json",
		File:     &FileInfo{SourceLocation: "src/package-lock.json"},
		Resolved: resolvedPackages,
	}

	snapshot := SbomSnapshot{
		Version: 0,
		Sha:     "ce587453ced02b1526dfb4cb910479d431683101",
		Ref:     "refs/heads/master",
		Job: &JobInfo{
			Correlator: "my-workflow_my-action-name",
			ID:         "my-run-id",
		},
		Detector:  &DetectorInfo{Name: "frogbot", Version: "1.0.0", Url: "https://github.com/jfrog/frogbot"},
		Scanned:   time.Now(),
		Manifests: manifests,
	}

	client, cleanUp := createServerAndClientReturningStatus(t, vcsutils.GitHub, false, nil, expectedURI, http.StatusCreated, createGitHubHandler)
	defer cleanUp()

	err := client.UploadSnapshotToDependencyGraph(ctx, owner, repo1, &snapshot)
	assert.NoError(t, err)

	// Negative test: bad client
	err = createBadGitHubClient(t).UploadSnapshotToDependencyGraph(ctx, owner, repo1, &snapshot)
	assert.Error(t, err)
}

func TestGitHubClient_CommitAndPushFiles_SingleFileCreate(t *testing.T) {
	ctx := context.Background()
	path := ".github/workflows/jfrog-github-oidc-example.yml"
	var putHadSHA bool

	handler := func(t *testing.T, _ string, _ []byte, _ int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
			switch {
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/contents/"):
				w.WriteHeader(http.StatusNotFound)
				_, err := w.Write([]byte(`{"message":"Not Found","documentation_url":"https://docs.github.com/rest"}`))
				assert.NoError(t, err)
			case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/contents/"):
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				var opts github.RepositoryContentFileOptions
				assert.NoError(t, json.Unmarshal(body, &opts))
				putHadSHA = opts.SHA != nil && *opts.SHA != ""
				if putHadSHA {
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, err = w.Write([]byte(`{"message":"sha unexpectedly supplied for create"}`))
					assert.NoError(t, err)
					return
				}
				w.WriteHeader(http.StatusCreated)
				_, err = w.Write(mustMarshal(&github.RepositoryContentResponse{}))
				assert.NoError(t, err)
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.RequestURI)
			}
		}
	}

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, "", handler)
	defer cleanUp()

	err := client.CommitAndPushFiles(ctx, owner, repo1, "feature/oidc-example",
		"Add OIDC example workflow", "example", "example@jfrog.com",
		[]FileToCommit{{Path: path, Content: "name: jfrog-github-oidc-example\n"}})
	assert.NoError(t, err)
	assert.False(t, putHadSHA)
}

func TestGitHubClient_CommitAndPushFiles_SingleFileUpdate(t *testing.T) {
	ctx := context.Background()
	path := ".github/workflows/jfrog-github-oidc-example.yml"
	existingSHA := "existingblobsha1234567890abcdef1234567890ab"
	var putSHA string

	handler := func(t *testing.T, _ string, _ []byte, _ int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
			switch {
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/contents/"):
				w.WriteHeader(http.StatusOK)
				_, err := w.Write(mustMarshal(&github.RepositoryContent{
					SHA:  github.Ptr(existingSHA),
					Path: github.Ptr(path),
					Name: github.Ptr("jfrog-github-oidc-example.yml"),
					Type: github.Ptr("file"),
				}))
				assert.NoError(t, err)
			case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/contents/"):
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				var opts github.RepositoryContentFileOptions
				assert.NoError(t, json.Unmarshal(body, &opts))
				if opts.SHA == nil || *opts.SHA == "" {
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, err = w.Write([]byte(`{"message":"Invalid request.\n\n\"sha\" wasn't supplied.","documentation_url":"https://docs.github.com/rest/repos/contents"}`))
					assert.NoError(t, err)
					return
				}
				putSHA = *opts.SHA
				w.WriteHeader(http.StatusOK)
				_, err = w.Write(mustMarshal(&github.RepositoryContentResponse{}))
				assert.NoError(t, err)
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.RequestURI)
			}
		}
	}

	client, cleanUp := createServerAndClient(t, vcsutils.GitHub, false, nil, "", handler)
	defer cleanUp()

	err := client.CommitAndPushFiles(ctx, owner, repo1, "feature/oidc-example",
		"Update OIDC example workflow", "example", "example@jfrog.com",
		[]FileToCommit{{Path: path, Content: "name: jfrog-github-oidc-example\non:\n  workflow_dispatch:\n"}})
	assert.NoError(t, err)
	assert.Equal(t, existingSHA, putSHA)
}

func (rec *allowFrogbotWorkflowRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	assert.Equal(rec.t, "Bearer "+token, r.Header.Get("Authorization"))
	raw, _ := io.ReadAll(r.Body)
	key := r.Method + " " + r.URL.Path
	entry := key
	if len(bytes.TrimSpace(raw)) > 0 {
		var decoded map[string]any
		if !assert.NoError(rec.t, json.Unmarshal(raw, &decoded)) {
			http.Error(w, "malformed request body", http.StatusBadRequest)
			return
		}
		normalized, err := json.Marshal(decoded)
		if !assert.NoError(rec.t, err) {
			http.Error(w, "malformed request body", http.StatusBadRequest)
			return
		}
		entry += " " + string(normalized)
	}

	rec.mu.Lock()
	rec.calls = append(rec.calls, entry)
	var reply allowFrogbotWorkflowReply
	if queue := rec.replies[key]; len(queue) > 0 {
		reply = queue[0]
		rec.replies[key] = queue[1:]
	}
	cancel := rec.cancel
	rec.mu.Unlock()

	if reply.cancel {
		cancel()
	}
	if reply.hold {
		select {
		case <-r.Context().Done():
		case <-time.After(allowFrogbotWorkflowHoldSafetyLimit):
		}
		return
	}
	for k, v := range reply.headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/json")
	status, body := reply.status, reply.body
	if status == 0 {
		status = http.StatusOK
	}
	if body == "" {
		body = "{}"
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func allowFrogbotWorkflowRepeat[T any](n int, v T) []T {
	out := make([]T, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func allowFrogbotWorkflowPermissionsReply(repos, actions string) allowFrogbotWorkflowReply {
	body := `{"enabled_repositories":"` + repos + `"`
	if actions != "" {
		body += `,"allowed_actions":"` + actions + `"`
	}
	return allowFrogbotWorkflowReply{body: body + "}"}
}

func runAllowFrogbotWorkflowCase(t *testing.T, tc allowFrogbotWorkflowCase) ([]string, error) {
	t.Helper()
	oldInterval, oldAttempt, oldRollback, oldFlow := allowFrogbotWorkflowRetryIntervalMilliSecs, allowFrogbotWorkflowAttemptTimeout, allowFrogbotWorkflowRollbackTimeout, allowFrogbotWorkflowFlowTimeout
	t.Cleanup(func() {
		allowFrogbotWorkflowRetryIntervalMilliSecs, allowFrogbotWorkflowAttemptTimeout, allowFrogbotWorkflowRollbackTimeout, allowFrogbotWorkflowFlowTimeout = oldInterval, oldAttempt, oldRollback, oldFlow
	})
	if tc.flowTimeout > 0 {
		allowFrogbotWorkflowFlowTimeout = tc.flowTimeout
	}
	allowFrogbotWorkflowRetryIntervalMilliSecs = 1
	allowFrogbotWorkflowAttemptTimeout, allowFrogbotWorkflowRollbackTimeout = allowFrogbotWorkflowOrdinaryAttemptLimit, allowFrogbotWorkflowDefaultRollbackLimit
	if tc.attemptTimeout > 0 {
		allowFrogbotWorkflowAttemptTimeout = tc.attemptTimeout
	}
	if tc.rollbackTimeout > 0 {
		allowFrogbotWorkflowRollbackTimeout = tc.rollbackTimeout
	}

	rec := &allowFrogbotWorkflowRecorder{t: t, replies: tc.replies}
	server := httptest.NewServer(rec)
	defer server.Close()
	client, err := NewGitHubClient(VcsInfo{APIEndpoint: server.URL, Token: token, DisableRateLimitRetries: true}, vcsutils.EmptyLogger{})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	if tc.deadline > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), tc.deadline)
	}
	defer cancel()
	rec.cancel = cancel

	owner, repoID := "jfrog", allowFrogbotWorkflowRepoID
	if tc.owner != "" {
		owner, repoID = tc.owner, tc.repoID
	}
	err = client.AllowFrogbotWorkflow(ctx, owner, repoID)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return rec.calls, err
}

func assertAllowFrogbotWorkflowCase(t *testing.T, tc allowFrogbotWorkflowCase) {
	t.Helper()
	calls, err := runAllowFrogbotWorkflowCase(t, tc)
	assert.Equal(t, tc.want, calls)
	if len(tc.msgs) == 0 && tc.wantStatus == 0 && tc.wantIs == nil && !tc.wantRate {
		assert.NoError(t, err)
		return
	}
	require.Error(t, err)
	msg := err.Error()
	var allowErr *AllowFrogbotWorkflowError
	if strings.Contains(msg, "failed step:") {
		require.ErrorAs(t, err, &allowErr)
		assert.NotEmpty(t, allowErr.FailedStep)
		assert.Contains(t, msg, "failed step: "+allowErr.FailedStep)
		assert.Equal(t, strings.Contains(msg, "rollback restore"), len(allowErr.RestoreErrs) > 0)
	} else {
		assert.False(t, errors.As(err, &allowErr), "input validation errors are not an AllowFrogbotWorkflowError: %q", msg)
	}
	pos := 0
	for _, m := range tc.msgs {
		i := strings.Index(msg[pos:], m)
		require.GreaterOrEqual(t, i, 0, "%q missing or out of order in %q", m, msg)
		pos += i + len(m)
	}
	if i := strings.Index(msg, "failed step:"); i >= 0 {
		assert.Positive(t, i, "original error must come first: %q", msg)
	}
	if tc.wantStatus != 0 {
		var errResp *github.ErrorResponse
		require.ErrorAs(t, err, &errResp)
		assert.Equal(t, tc.wantStatus, errResp.Response.StatusCode)
	}
	if tc.wantIs != nil {
		assert.ErrorIs(t, err, tc.wantIs)
	}
	if tc.wantRate {
		var rateErr *github.RateLimitError
		assert.ErrorAs(t, err, &rateErr)
	}
}

func TestGitHubClient_AllowFrogbotWorkflow_Flow(t *testing.T) {
	tests := []allowFrogbotWorkflowCase{
		{name: "reposMode=all, actionsMode=all -> no-op", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "all")}},
			want: []string{allowFrogbotWorkflowGetPerms}},
		{name: "reposMode=all, actionsMode=local_only -> switches actions mode to selected and writes a fresh list", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "local_only")}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallAllSel, allowFrogbotWorkflowCallFresh}},
		{name: "reposMode=all, actionsMode=selected, a pattern is missing -> merges the patterns and adds no repo", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged}},
		{name: "reposMode=all, actionsMode=selected, both patterns present -> no write at all", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "selected")}, allowFrogbotWorkflowGetSelected: {{body: `{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":["org/tool@v1","actions/checkout@v*","jfrog/frogbot@v*"]}`}}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected}},
		{name: "reposMode=selected, actionsMode=all -> only adds the repo, never reads or writes the allow list", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "all")}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=selected -> merges the patterns and adds the repo", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=local_only -> switches actionsMode to selected, writes a fresh list and adds the repo", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "local_only")}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSelSel, allowFrogbotWorkflowCallFresh, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=none, actionsMode=all -> switches repos mode to selected alone, re-reads permissions and adds the repo", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), allowFrogbotWorkflowPermissionsReply("selected", "all")}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=none, actionsMode=selected -> switches repos mode to selected alone, re-reads, merges the patterns and adds the repo", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), allowFrogbotWorkflowPermissionsReply("selected", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=none, actionsMode=local_only -> switches repos mode to selected alone, re-reads, switches actions mode, writes a fresh list and adds the repo", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), allowFrogbotWorkflowPermissionsReply("selected", "local_only")}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSelSel, allowFrogbotWorkflowCallFresh, allowFrogbotWorkflowAddRepo}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertAllowFrogbotWorkflowCase(t, tc) })
	}
}

func TestGitHubClient_AllowFrogbotWorkflow_ActionsPatternsMerge(t *testing.T) {
	selected := allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "selected")}}
	withStored := func(body string) allowFrogbotWorkflowReplies {
		return allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: selected[allowFrogbotWorkflowGetPerms], allowFrogbotWorkflowGetSelected: {{body: body}}}
	}
	tests := []allowFrogbotWorkflowCase{
		{name: "reposMode=selected, actionsMode=selected, stored list has neither pattern -> appends both after the existing ones", replies: withStored(allowFrogbotWorkflowStoredBody),
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=selected, stored list has only actions/checkout@v* -> appends only jfrog/frogbot@v*", replies: withStored(`{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":["actions/checkout@v*"]}`),
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallEmptyMerged, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=selected, stored list has only jfrog/frogbot@v* -> appends only actions/checkout@v*", replies: withStored(`{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":["jfrog/frogbot@v*"]}`),
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowPutSelected + ` {"github_owned_allowed":true,"patterns_allowed":["jfrog/frogbot@v*","actions/checkout@v*"],"verified_allowed":false}`, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=selected, stored list has the narrower actions/checkout@v4 -> keeps it and appends both v* patterns", replies: withStored(`{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":["actions/checkout@v4"]}`),
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowPutSelected + ` {"github_owned_allowed":true,"patterns_allowed":["actions/checkout@v4","actions/checkout@v*","jfrog/frogbot@v*"],"verified_allowed":false}`, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=selected, stored list has the broader actions/checkout@* -> keeps it and appends both v* patterns", replies: withStored(`{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":["actions/checkout@*"]}`),
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowPutSelected + ` {"github_owned_allowed":true,"patterns_allowed":["actions/checkout@*","actions/checkout@v*","jfrog/frogbot@v*"],"verified_allowed":false}`, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=selected, stored list has both patterns -> skips the patterns write", replies: withStored(`{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":["jfrog/frogbot@v*","actions/checkout@v*"]}`),
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=selected, stored list is empty -> writes both patterns", replies: withStored(`{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":[]}`),
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallEmptyMerged, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=selected, stored list is missing -> writes both patterns", replies: withStored(`{"github_owned_allowed":true,"verified_allowed":false}`),
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallEmptyMerged, allowFrogbotWorkflowAddRepo}},
		{name: "reposMode=selected, actionsMode=selected, stored github_owned=false and verified=true -> writes both patterns and echoes both flags", replies: withStored(`{"github_owned_allowed":false,"verified_allowed":true,"patterns_allowed":[]}`),
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowPutSelected + ` {"github_owned_allowed":false,"patterns_allowed":["actions/checkout@v*","jfrog/frogbot@v*"],"verified_allowed":true}`, allowFrogbotWorkflowAddRepo}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertAllowFrogbotWorkflowCase(t, tc) })
	}
}

func TestAllowFrogbotWorkflowError(t *testing.T) {
	cause := errors.New("github is down")
	restoreErr := fmt.Errorf("rollback restore patterns failed after 3 attempts: %w", errors.New("restore failed"))
	tests := []struct {
		name    string
		err     *AllowFrogbotWorkflowError
		wantMsg string
	}{
		{name: "nothing was written - no rollback needed", err: &AllowFrogbotWorkflowError{Err: cause, FailedStep: "get permissions"},
			wantMsg: "github is down; failed step: get permissions; rolled back: nothing"},
		{name: "every restore succeeded", err: &AllowFrogbotWorkflowError{Err: cause, FailedStep: "enable repository", RolledBack: []string{"patterns", "repos mode"}},
			wantMsg: "github is down; failed step: enable repository; rolled back: patterns, repos mode"},
		{name: "one restore succeeded and one failed", err: &AllowFrogbotWorkflowError{Err: cause, FailedStep: "enable repository", RolledBack: []string{"repos mode"}, RestoreErrs: []error{restoreErr}},
			wantMsg: "github is down; failed step: enable repository; rolled back: repos mode; " + restoreErr.Error()},
		{name: "repository add outcome unknown", err: &AllowFrogbotWorkflowError{Err: cause, FailedStep: "enable repository", RolledBack: []string{"patterns"}, RepoMayBeEnabled: true},
			wantMsg: "github is down; failed step: enable repository; rolled back: patterns; repository may have been enabled"},
		{name: "every restore failed", err: &AllowFrogbotWorkflowError{Err: cause, FailedStep: "enable repository", RestoreErrs: []error{restoreErr}},
			wantMsg: "github is down; failed step: enable repository; rolled back: none succeeded (org may be changed); " + restoreErr.Error()},
		{name: "a newline inside a GitHub message becomes a separator", err: &AllowFrogbotWorkflowError{Err: fmt.Errorf("first line\nsecond line: %w", cause), FailedStep: "get permissions"},
			wantMsg: "first line; second line: github is down; failed step: get permissions; rolled back: nothing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error = tt.err
			assert.Equal(t, tt.wantMsg, err.Error())
			assert.ErrorIs(t, err, cause)
			for _, restore := range tt.err.RestoreErrs {
				assert.ErrorIs(t, err, restore)
			}
			var target *AllowFrogbotWorkflowError
			assert.ErrorAs(t, fmt.Errorf("wrapped: %w", err), &target)
		})
	}
}

func TestGitHubClient_AllowFrogbotWorkflow_AcceptsValidOwnerNames(t *testing.T) {
	tests := []string{
		"jfrog",
		"a",
		"A1b2",
		"my-org",
		"my-org-2",
		"a--b",
		"-legacy-",
		"octocat_acme",
		"123456",
		strings.Repeat("a", 39),
	}
	for _, owner := range tests {
		t.Run(owner, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"enabled_repositories":"all","allowed_actions":"all"}`))
			}))
			defer server.Close()
			client, err := NewGitHubClient(VcsInfo{APIEndpoint: server.URL, Token: token, DisableRateLimitRetries: true}, vcsutils.EmptyLogger{})
			require.NoError(t, err)

			assert.NoError(t, client.AllowFrogbotWorkflow(context.Background(), owner, allowFrogbotWorkflowRepoID))
		})
	}
}

func TestGitHubClient_AllowFrogbotWorkflow_RejectsInvalidInput(t *testing.T) {
	tests := []allowFrogbotWorkflowCase{
		{name: "owner is blank -> rejected before any call", owner: " ", repoID: allowFrogbotWorkflowRepoID, msgs: []string{"required parameter 'owner' is missing"}},
		{name: "owner has a slash -> rejected before any call", owner: "a/b", repoID: allowFrogbotWorkflowRepoID, msgs: []string{"'owner' contains characters"}},
		{name: "owner has a question mark -> rejected before any call", owner: "x?y", repoID: allowFrogbotWorkflowRepoID, msgs: []string{"'owner' contains characters"}},
		{name: "owner is a dot segment -> rejected before any call", owner: "..", repoID: allowFrogbotWorkflowRepoID, msgs: []string{"'owner' contains characters"}},
		{name: "owner has a space -> rejected before any call", owner: "my org", repoID: allowFrogbotWorkflowRepoID, msgs: []string{"'owner' contains characters"}},
		{name: "owner has a percent sign -> rejected before any call", owner: "a%2Fb", repoID: allowFrogbotWorkflowRepoID, msgs: []string{"'owner' contains characters"}},
		{name: "owner has a hash -> rejected before any call", owner: "a#b", repoID: allowFrogbotWorkflowRepoID, msgs: []string{"'owner' contains characters"}},
		{name: "repoID is 0 -> rejected before any call", owner: owner, repoID: 0, msgs: []string{"'repoID' must be positive"}},
		{name: "repoID is negative -> rejected before any call", owner: owner, repoID: -1, msgs: []string{"'repoID' must be positive"}},
		{name: "Invalid repoMode -> fails with no writes", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("bogus", "all")}}, want: []string{allowFrogbotWorkflowGetPerms},
			msgs: []string{`unexpected enabled_repositories value "bogus"`, "failed step: get permissions", "rolled back: nothing"}},
		{name: "Invalid actions mode -> fails with no writes", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "bogus")}}, want: []string{allowFrogbotWorkflowGetPerms},
			msgs: []string{`unexpected allowed_actions value "bogus"`, "failed step: get permissions", "rolled back: nothing"}},
		{name: "Missing actionsMode -> fails with no writes", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "")}}, want: []string{allowFrogbotWorkflowGetPerms},
			msgs: []string{`unexpected allowed_actions value ""`, "failed step: get permissions", "rolled back: nothing"}},
		{name: "reposMode=none, actionsMode missing after the repos switch -> fails and restores repos mode none only", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), allowFrogbotWorkflowPermissionsReply("selected", "")}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallNone},
			msgs: []string{`unexpected allowed_actions value ""`, "failed step: get permissions", "rolled back: repos mode"}},
		{name: "reposMode=none, actionsMode is invalid after the repos switch -> fails and restores repos mode none only", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), allowFrogbotWorkflowPermissionsReply("selected", "bogus")}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallNone},
			msgs: []string{`unexpected allowed_actions value "bogus"`, "failed step: get permissions", "rolled back: repos mode"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertAllowFrogbotWorkflowCase(t, tc) })
	}
}

func TestGitHubClient_AllowFrogbotWorkflow_Rollback(t *testing.T) {
	selected := allowFrogbotWorkflowPermissionsReply("selected", "selected")
	tests := []allowFrogbotWorkflowCase{
		{name: "reposMode=selected, actionsMode=selected, patterns write fails with 5xx -> restores the original patterns", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowPutSelected: allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5)},
			want:       append([]string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected}, append(allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallMerged), allowFrogbotWorkflowCallOriginal)...),
			msgs:       []string{"attempt 1 failed after", "attempt 3 failed after", "failed step: update selected actions", "rolled back: patterns"},
			wantStatus: http.StatusInternalServerError},
		{name: "reposMode=all, actionsMode=selected, patterns write fails with 5xx -> restores the original patterns, no repo call", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowPutSelected: allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5)},
			want:       append([]string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected}, append(allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallMerged), allowFrogbotWorkflowCallOriginal)...),
			msgs:       []string{"failed step: update selected actions", "rolled back: patterns"},
			wantStatus: http.StatusInternalServerError},
		{name: "reposMode=selected, actionsMode=selected, repo add fails with 5xx on all 3 attempts -> restores the original patterns and reports the repo may be enabled", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowAddRepo: allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5)},
			want:       append([]string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged}, append(allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowAddRepo), allowFrogbotWorkflowCallOriginal)...),
			msgs:       []string{"failed step: enable repository", "rolled back: patterns; repository may have been enabled"},
			wantStatus: http.StatusInternalServerError},
		{name: "reposMode=selected, actionsMode=selected, repo add refused -> restores the original patterns", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo, allowFrogbotWorkflowCallOriginal},
			msgs:       []string{"failed step: enable repository", "rolled back: patterns"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=selected, actionsMode=selected, stored list is empty, repo add refused -> restores the empty list explicitly", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {{body: `{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":[]}`}}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallEmptyMerged, allowFrogbotWorkflowAddRepo, allowFrogbotWorkflowCallEmptyOriginal},
			msgs:       []string{"failed step: enable repository", "rolled back: patterns"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=all, actionsMode=local_only, patterns write times out -> restores actions mode local_only with repos all", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "local_only")}, allowFrogbotWorkflowPutSelected: allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowHold)},
			want:   append([]string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallAllSel}, append(allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallFresh), allowFrogbotWorkflowCallAllLocal)...),
			msgs:   []string{"attempt 1 failed after", "context deadline exceeded", "failed step: update selected actions", "rolled back: actions mode"},
			wantIs: context.DeadlineExceeded, attemptTimeout: allowFrogbotWorkflowTimeoutCaseLimit},
		{name: "reposMode=none, actionsMode=selected, repo add refused -> restores patterns, then repos mode none", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo, allowFrogbotWorkflowCallOriginal, allowFrogbotWorkflowCallNone},
			msgs:       []string{"failed step: enable repository", "rolled back: patterns, repos mode"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=none, actionsMode=local_only, repo add refused -> restores actions mode, then repos mode none", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), allowFrogbotWorkflowPermissionsReply("selected", "local_only")}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSelSel, allowFrogbotWorkflowCallFresh, allowFrogbotWorkflowAddRepo, allowFrogbotWorkflowCallSelLocal, allowFrogbotWorkflowCallNone},
			msgs:       []string{"failed step: enable repository", "rolled back: actions mode, repos mode"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=none, actionsMode=all, repo add refused -> restores repos mode none alone", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), allowFrogbotWorkflowPermissionsReply("selected", "all")}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowAddRepo, allowFrogbotWorkflowCallNone},
			msgs:       []string{"failed step: enable repository", "rolled back: repos mode"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=none, repos switch fails with 5xx -> restores repos mode none", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", "")}, allowFrogbotWorkflowPutPerms: allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5)},
			want:       append(append([]string{allowFrogbotWorkflowGetPerms}, allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallSwitch)...), allowFrogbotWorkflowCallNone),
			msgs:       []string{"failed step: update permissions", "rolled back: repos mode"},
			wantStatus: http.StatusInternalServerError},
		{name: "reposMode=selected, actionsMode=local_only, actions mode write fails with 5xx -> restores actions mode local_only", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "local_only")}, allowFrogbotWorkflowPutPerms: allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5)},
			want:       append(append([]string{allowFrogbotWorkflowGetPerms}, allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallSelSel)...), allowFrogbotWorkflowCallSelLocal),
			msgs:       []string{"failed step: update permissions", "rolled back: actions mode"},
			wantStatus: http.StatusInternalServerError},
		{name: "reposMode=all, actionsMode=local_only, patterns write refused (403) -> restores actions mode local_only with repos all", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "local_only")}, allowFrogbotWorkflowPutSelected: {allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallAllSel, allowFrogbotWorkflowCallFresh, allowFrogbotWorkflowCallAllLocal},
			msgs:       []string{"failed step: update selected actions", "rolled back: actions mode"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=selected, actionsMode=selected, repo add hits a rate limit -> not retried, restores the original patterns, error stays a RateLimitError", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRateLimit}},
			want:     []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo, allowFrogbotWorkflowCallOriginal},
			msgs:     []string{"failed step: enable repository", "rolled back: patterns"},
			wantRate: true},
		{name: "reposMode=all, actionsMode=local_only, patterns write hits a rate limit -> not retried, restores actions mode local_only, error stays a RateLimitError", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "local_only")}, allowFrogbotWorkflowPutSelected: {allowFrogbotWorkflowRateLimit}},
			want:     []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallAllSel, allowFrogbotWorkflowCallFresh, allowFrogbotWorkflowCallAllLocal},
			msgs:     []string{"failed step: update selected actions", "rolled back: actions mode"},
			wantRate: true},
		{name: "reposMode=none, repos switch refused (403) -> nothing is rolled back", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", "")}, allowFrogbotWorkflowPutPerms: {allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch},
			msgs:       []string{"failed step: update permissions", "rolled back: nothing"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=selected, actionsMode=local_only, actions mode write refused (422) -> nothing is rolled back", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "local_only")}, allowFrogbotWorkflowPutPerms: {allowFrogbotWorkflowUnprocessable}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSelSel},
			msgs:       []string{"failed step: update permissions", "rolled back: nothing"},
			wantStatus: http.StatusUnprocessableEntity},
		{name: "reposMode=selected, actionsMode=selected, patterns write refused (403) -> nothing is rolled back", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowPutSelected: {allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged},
			msgs:       []string{"failed step: update selected actions", "rolled back: nothing"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=selected, actionsMode=local_only, actions mode write fails with 5xx then is refused (422) -> still restores actions mode local_only", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "local_only")}, allowFrogbotWorkflowPutPerms: {allowFrogbotWorkflowErr5, allowFrogbotWorkflowUnprocessable}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSelSel, allowFrogbotWorkflowCallSelSel, allowFrogbotWorkflowCallSelLocal},
			msgs:       []string{"failed step: update permissions", "rolled back: actions mode"},
			wantStatus: http.StatusUnprocessableEntity},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertAllowFrogbotWorkflowCase(t, tc) })
	}
}

func TestGitHubClient_AllowFrogbotWorkflow_RestoreFailures(t *testing.T) {
	selected := allowFrogbotWorkflowPermissionsReply("selected", "selected")
	tests := []allowFrogbotWorkflowCase{
		{name: "reposMode=selected, actionsMode=selected, repo add refused, patterns restore fails with 5xx on all 3 attempts -> error reports the failed restore", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}, allowFrogbotWorkflowPutSelected: append([]allowFrogbotWorkflowReply{{}}, allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5)...)},
			want:       append([]string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo}, allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallOriginal)...),
			msgs:       []string{"failed step: enable repository", "rolled back: none succeeded (org may be changed)", "rollback restore patterns failed after 3 attempts"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=selected, actionsMode=selected, repo add refused, patterns restore refused -> not retried, error reports 1 attempt", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}, allowFrogbotWorkflowPutSelected: {{}, allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo, allowFrogbotWorkflowCallOriginal},
			msgs:       []string{"failed step: enable repository", "rolled back: none succeeded (org may be changed)", "rollback restore patterns failed after 1 attempts"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=none, actionsMode=selected, repo add refused, patterns restore fails -> repos mode none is still restored", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}, allowFrogbotWorkflowPutSelected: append([]allowFrogbotWorkflowReply{{}}, allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5)...)},
			want:       append([]string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo}, append(allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallOriginal), allowFrogbotWorkflowCallNone)...),
			msgs:       []string{"failed step: enable repository", "rolled back: repos mode", "rollback restore patterns failed after 3 attempts"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=none, actionsMode=local_only, repo add refused, both restores fail -> error reports both failed restores", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), allowFrogbotWorkflowPermissionsReply("selected", "local_only")}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}, allowFrogbotWorkflowPutPerms: append([]allowFrogbotWorkflowReply{{}, {}}, append(allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5), allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5)...)...)},
			want:       append([]string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSelSel, allowFrogbotWorkflowCallFresh, allowFrogbotWorkflowAddRepo}, append(allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallSelLocal), allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallNone)...)...),
			msgs:       []string{"failed step: enable repository", "rolled back: none succeeded (org may be changed)", "rollback restore actions mode failed after 3 attempts", "rollback restore repos mode failed after 3 attempts"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=selected, actionsMode=selected, repo add refused, patterns restore hits the rollback time limit -> error reports 1 attempt", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}, allowFrogbotWorkflowPutSelected: {{}, allowFrogbotWorkflowHold}},
			attemptTimeout: allowFrogbotWorkflowHoldSafetyLimit, rollbackTimeout: allowFrogbotWorkflowTimeoutCaseLimit,
			want:       []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo, allowFrogbotWorkflowCallOriginal},
			msgs:       []string{"failed step: enable repository", "rolled back: none succeeded (org may be changed)", "rollback restore patterns failed after 1 attempts"},
			wantStatus: http.StatusForbidden},
		{name: "reposMode=selected, actionsMode=selected, repo add refused, patterns restore fails twice then succeeds -> rolled back after 3 attempts", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {selected}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowAddRepo: {allowFrogbotWorkflowRefused}, allowFrogbotWorkflowPutSelected: {{}, allowFrogbotWorkflowErr5, allowFrogbotWorkflowErr5, {}}},
			want:       append([]string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowAddRepo}, allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallOriginal)...),
			msgs:       []string{"failed step: enable repository", "rolled back: patterns"},
			wantStatus: http.StatusForbidden},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertAllowFrogbotWorkflowCase(t, tc) })
	}
}

func TestGitHubClient_AllowFrogbotWorkflow_Retries(t *testing.T) {
	tests := []allowFrogbotWorkflowCase{
		{name: "reposMode=all, actionsMode=all, first read fails with 5xx -> retried and succeeds", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowErr5, allowFrogbotWorkflowPermissionsReply("all", "all")}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetPerms}},
		{name: "reposMode=all, actionsMode=all, first read times out -> retried and succeeds", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowHold, allowFrogbotWorkflowPermissionsReply("all", "all")}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetPerms}, attemptTimeout: allowFrogbotWorkflowTimeoutCaseLimit},
		{name: "first read fails with 5xx on all 3 attempts -> fails after 3 attempts, nothing rolled back", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowErr5)},
			want:       allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowGetPerms),
			msgs:       []string{"failed step: get permissions", "rolled back: nothing"},
			wantStatus: http.StatusInternalServerError},
		{name: "reposMode=all, actionsMode=selected, patterns write gets 409 then succeeds -> retried, no rollback", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowPutSelected: {allowFrogbotWorkflowConflict, {}}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowCallMerged}},
		{name: "reposMode=all, actionsMode=selected, patterns write times out, then gets 409, then succeeds -> retried, no rollback", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowPutSelected: {allowFrogbotWorkflowHold, allowFrogbotWorkflowConflict, {}}},
			want: []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowCallMerged}, attemptTimeout: allowFrogbotWorkflowTimeoutCaseLimit},
		{name: "reposMode=all, actionsMode=selected, patterns write gets 409 on all 3 attempts -> fails after 3 attempts and restores the original patterns", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("all", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowPutSelected: allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowConflict)},
			want:       append([]string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected}, append(allowFrogbotWorkflowRepeat(3, allowFrogbotWorkflowCallMerged), allowFrogbotWorkflowCallOriginal)...),
			msgs:       []string{"attempt 1 failed after", "failed step: update selected actions", "rolled back: patterns"},
			wantStatus: http.StatusConflict},
		{name: "first read refused (403) -> not retried", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowRefused}},
			want:       []string{allowFrogbotWorkflowGetPerms},
			msgs:       []string{"failed step: get permissions", "rolled back: nothing"},
			wantStatus: http.StatusForbidden},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertAllowFrogbotWorkflowCase(t, tc) })
	}
}

func TestGitHubClient_AllowFrogbotWorkflow_PreservesGitHubErrorTypes(t *testing.T) {
	tests := []allowFrogbotWorkflowCase{
		{name: "first read returns 404 -> error is a go-github ErrorResponse with status 404", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {{status: http.StatusNotFound, body: allowFrogbotWorkflowRefusedBody}}},
			want: []string{allowFrogbotWorkflowGetPerms}, wantStatus: http.StatusNotFound},
		{name: "first read hits a rate limit -> error is a go-github RateLimitError and is not retried", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowRateLimit}},
			want: []string{allowFrogbotWorkflowGetPerms}, wantRate: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertAllowFrogbotWorkflowCase(t, tc) })
	}
}

func TestGitHubClient_AllowFrogbotWorkflow_Context(t *testing.T) {
	tests := []allowFrogbotWorkflowCase{
		{name: "reposMode=selected, actionsMode=local_only, context cancelled during the actions mode write -> restores actions mode on a fresh context", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "local_only")}, allowFrogbotWorkflowPutPerms: {{cancel: true, hold: true}}},
			want:   []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSelSel, allowFrogbotWorkflowCallSelLocal},
			msgs:   []string{"failed step: update permissions", "rolled back: actions mode"},
			wantIs: context.Canceled},
		{name: "reposMode=selected, actionsMode=selected, context cancelled during the patterns write -> restores patterns on a fresh context", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowPutSelected: {{cancel: true, hold: true}}},
			want:   []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowCallOriginal},
			msgs:   []string{"failed step: update selected actions", "rolled back: patterns"},
			wantIs: context.Canceled},
		{name: "reposMode=none, actionsMode=local_only, context cancelled during the actions mode write -> restores actions mode, then repos mode none", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("none", ""), allowFrogbotWorkflowPermissionsReply("selected", "local_only")}, allowFrogbotWorkflowPutPerms: {{}, {cancel: true, hold: true}}},
			want:   []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSwitch, allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowCallSelSel, allowFrogbotWorkflowCallSelLocal, allowFrogbotWorkflowCallNone},
			msgs:   []string{"failed step: update permissions", "rolled back: actions mode, repos mode"},
			wantIs: context.Canceled},
		{name: "reposMode=selected, actionsMode=selected, context deadline exceeded during the patterns write -> still restores the patterns", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowPutSelected: {allowFrogbotWorkflowHold}},
			deadline: allowFrogbotWorkflowTimeoutCaseLimit, attemptTimeout: allowFrogbotWorkflowHoldSafetyLimit,
			want:   []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowCallOriginal},
			msgs:   []string{"failed step: update selected actions", "rolled back: patterns"},
			wantIs: context.DeadlineExceeded},
		{name: "reposMode=selected, actionsMode=selected, the flow time limit is hit during the patterns write -> still restores the patterns", replies: allowFrogbotWorkflowReplies{allowFrogbotWorkflowGetPerms: {allowFrogbotWorkflowPermissionsReply("selected", "selected")}, allowFrogbotWorkflowGetSelected: {allowFrogbotWorkflowStored}, allowFrogbotWorkflowPutSelected: {allowFrogbotWorkflowHold, {}}},
			flowTimeout: allowFrogbotWorkflowTimeoutCaseLimit, attemptTimeout: allowFrogbotWorkflowHoldSafetyLimit,
			want:   []string{allowFrogbotWorkflowGetPerms, allowFrogbotWorkflowGetSelected, allowFrogbotWorkflowCallMerged, allowFrogbotWorkflowCallOriginal},
			msgs:   []string{"failed step: update selected actions", "rolled back: patterns"},
			wantIs: context.DeadlineExceeded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertAllowFrogbotWorkflowCase(t, tc) })
	}
}
