package vcsclient

import (
	"context"
	"crypto/rand"
	base64Utils "encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v74/github"
	"github.com/grokify/mogo/encoding/base64"
	"github.com/jfrog/gofrog/datastructures"
	"github.com/mitchellh/mapstructure"
	"golang.org/x/crypto/nacl/box"
	"golang.org/x/oauth2"

	"github.com/jfrog/froggit-go/vcsutils"
)

const (
	maxRetries               = 5
	retriesIntervalMilliSecs = 60000
	// https://github.com/orgs/community/discussions/27190
	githubPrContentSizeLimit = 65536
	// The maximum number of reviewers that can be added to a GitHub environment
	ghMaxEnvReviewers = 6
	regularFileCode   = "100644"

	frogbotCheckoutActionPattern = "actions/checkout@v*"
	frogbotActionPattern         = "jfrog/frogbot@v*"

	actionsModeAll       = "all"
	actionsModeSelected  = "selected"
	actionsModeNone      = "none"
	actionsModeLocalOnly = "local_only"

	allowFrogbotWorkflowStepGetPermissions    = "get permissions"
	allowFrogbotWorkflowStepUpdatePermissions = "update permissions"
	allowFrogbotWorkflowStepGetSelected       = "get selected actions"
	allowFrogbotWorkflowStepUpdateSelected    = "update selected actions"
	allowFrogbotWorkflowStepEnableRepository  = "enable repository"

	allowFrogbotWorkflowRestorePatterns    = "patterns"
	allowFrogbotWorkflowRestoreActionsMode = "actions mode"
	allowFrogbotWorkflowRestoreReposMode   = "repos mode"

	allowFrogbotWorkflowMaxAttempts = 3

	selectedActionsPathFormat = "orgs/%v/actions/permissions/selected-actions"
)

type allowFrogbotWorkflowRun struct {
	owner  string
	repoID int64
	// originalReposMode (as read from GitHub) can be: all, selected or none
	originalReposMode string
	// originalActionsMode (as read from GitHub) can be: all, local_only or selected
	originalActionsMode     string
	originalSelectedActions *github.ActionsAllowed
	reposModeSwitched       bool
	actionsModeSwitched     bool
	actionsPatternsWritten  bool
	repoAddPossiblyApplied  bool
}

// AllowFrogbotWorkflowError is returned by AllowFrogbotWorkflow when the flow fails after its input was validated.
type AllowFrogbotWorkflowError struct {
	Err              error
	FailedStep       string
	RolledBack       []string
	RestoreErrs      []error
	RepoMayBeEnabled bool
}

type allowFrogbotWorkflowRestore struct {
	name string
	call func(ctx context.Context) (*github.Response, error)
}

type selectedActionsRestoreBody struct {
	GithubOwnedAllowed *bool    `json:"github_owned_allowed,omitempty"`
	VerifiedAllowed    *bool    `json:"verified_allowed,omitempty"`
	PatternsAllowed    []string `json:"patterns_allowed"`
}

var rateLimitRetryStatuses = []int{http.StatusForbidden, http.StatusTooManyRequests}

// GitHub user and organization names: letters, digits and hyphens; Enterprise Managed User logins also contain an underscore.
// '/', '?', '#', '.' and '%' are excluded because go-github puts the owner into the request path unescaped.
var githubOwnerPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Overridden only by tests.
var (
	allowFrogbotWorkflowRetryIntervalMilliSecs = 3000
	allowFrogbotWorkflowAttemptTimeout         = 7 * time.Second
	allowFrogbotWorkflowRollbackTimeout        = 35 * time.Second
	allowFrogbotWorkflowFlowTimeout            = 47 * time.Second
)

type GitHubRateLimitExecutionHandler func() (*github.Response, error)

type GitHubRateLimitRetryExecutor struct {
	vcsutils.RetryExecutor
	GitHubRateLimitExecutionHandler
}

func (ghe *GitHubRateLimitRetryExecutor) Execute() error {
	ghe.ExecutionHandler = func() (bool, error) {
		ghResponse, err := ghe.GitHubRateLimitExecutionHandler()
		return shouldRetryIfRateLimitExceeded(ghResponse, err), err
	}
	return ghe.RetryExecutor.Execute()
}

// GitHubClient API version 3
type GitHubClient struct {
	vcsInfo                VcsInfo
	rateLimitRetryExecutor GitHubRateLimitRetryExecutor
	logger                 vcsutils.Log
	ghClient               *github.Client
}

// NewGitHubClient create a new GitHubClient
func NewGitHubClient(vcsInfo VcsInfo, logger vcsutils.Log) (*GitHubClient, error) {
	ghClient, err := buildGithubClient(vcsInfo, logger)
	if err != nil {
		return nil, err
	}
	return &GitHubClient{
			vcsInfo:  vcsInfo,
			logger:   logger,
			ghClient: ghClient,
			rateLimitRetryExecutor: GitHubRateLimitRetryExecutor{RetryExecutor: vcsutils.RetryExecutor{
				Logger:                   logger,
				MaxRetries:               maxRetries,
				RetriesIntervalMilliSecs: retriesIntervalMilliSecs},
			}},
		nil
}

func (client *GitHubClient) runWithRateLimitRetries(handler func() (*github.Response, error)) error {
	if client.vcsInfo.DisableRateLimitRetries {
		_, err := handler()
		return err
	}
	client.rateLimitRetryExecutor.GitHubRateLimitExecutionHandler = handler
	return client.rateLimitRetryExecutor.Execute()
}

// TestConnection on GitHub
func (client *GitHubClient) TestConnection(ctx context.Context) error {
	_, _, err := client.ghClient.Meta.Zen(ctx)
	return err
}

func buildGithubClient(vcsInfo VcsInfo, logger vcsutils.Log) (*github.Client, error) {
	httpClient := vcsInfo.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
		if vcsInfo.Token != "" {
			httpClient = oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: vcsInfo.Token}))
		}
	} else if vcsInfo.Token != "" {
		logger.Warn("GitHub token is ignored because an HTTP client was provided")
	}
	ghClient := github.NewClient(httpClient)
	ghClient.DisableRateLimitCheck = vcsInfo.DisableRateLimitRetries && !vcsInfo.KeepRateLimitPreflight
	if vcsInfo.APIEndpoint != "" {
		baseURL, err := url.Parse(strings.TrimSuffix(vcsInfo.APIEndpoint, "/") + "/")
		if err != nil {
			return nil, err
		}
		logger.Info("Using API endpoint:", baseURL)
		ghClient.BaseURL = baseURL
		ghClient.UploadURL = baseURL
	}
	return ghClient, nil
}

// AddSshKeyToRepository on GitHub
func (client *GitHubClient) AddSshKeyToRepository(ctx context.Context, owner, repository, keyName, publicKey string, permission Permission) error {
	err := validateParametersNotBlank(map[string]string{
		"owner":      owner,
		"repository": repository,
		"key name":   keyName,
		"public key": publicKey,
	})
	if err != nil {
		return err
	}

	readOnly := permission != ReadWrite
	key := github.Key{
		Key:      &publicKey,
		Title:    &keyName,
		ReadOnly: &readOnly,
	}

	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, ghResponse, err := client.ghClient.Repositories.CreateKey(ctx, owner, repository, &key)
		return ghResponse, err
	})
}

// ListRepositories on GitHub
func (client *GitHubClient) ListRepositories(ctx context.Context) (results map[string][]string, err error) {
	results = make(map[string][]string)
	for nextPage := 1; ; nextPage++ {
		var repositoriesInPage []*github.Repository
		var ghResponse *github.Response
		err = client.runWithRateLimitRetries(func() (*github.Response, error) {
			repositoriesInPage, ghResponse, err = client.executeListRepositoriesInPage(ctx, nextPage)
			return ghResponse, err
		})
		if err != nil {
			return
		}

		for _, repo := range repositoriesInPage {
			results[*repo.Owner.Login] = append(results[*repo.Owner.Login], *repo.Name)
		}
		if nextPage+1 > ghResponse.LastPage {
			break
		}
	}
	return
}

func (client *GitHubClient) executeListRepositoriesInPage(ctx context.Context, page int) ([]*github.Repository, *github.Response, error) {
	options := &github.RepositoryListByAuthenticatedUserOptions{ListOptions: github.ListOptions{Page: page}}
	return client.ghClient.Repositories.ListByAuthenticatedUser(ctx, options)
}

// ListRepositoriesByOwner on GitHub returns repositories for the given organization or user.
// It tries listing as an org first. A 404 means the owner is a user, so the call falls
// back to the user listing. Every other error, including a rate limit, is returned as-is.
func (client *GitHubClient) ListRepositoriesByOwner(ctx context.Context, owner string) ([]string, error) {
	var repos []string
	for page := 1; ; page++ {
		var reposPage []*github.Repository
		var ghResponse *github.Response
		err := client.runWithRateLimitRetries(func() (*github.Response, error) {
			var e error
			reposPage, ghResponse, e = client.ghClient.Repositories.ListByOrg(ctx, owner,
				&github.RepositoryListByOrgOptions{ListOptions: github.ListOptions{Page: page}})
			return ghResponse, e
		})
		if err != nil {
			var apiErr *github.ErrorResponse
			// errors.As is false for a nil err. A typed nil *github.ErrorResponse still
			// makes it return true, so apiErr itself has to be checked before Response.
			if errors.As(err, &apiErr) && apiErr != nil && apiErr.Response != nil && apiErr.Response.StatusCode == http.StatusNotFound {
				// owner is a user, not an org — fall back to user repos
				return client.listRepositoriesByUser(ctx, owner)
			}
			return nil, err
		}
		for _, r := range reposPage {
			repos = append(repos, r.GetName())
		}
		if page >= ghResponse.LastPage || ghResponse.LastPage == 0 {
			break
		}
	}
	return repos, nil
}

func (client *GitHubClient) listRepositoriesByUser(ctx context.Context, user string) ([]string, error) {
	var repos []string
	for page := 1; ; page++ {
		var reposPage []*github.Repository
		var ghResponse *github.Response
		err := client.runWithRateLimitRetries(func() (*github.Response, error) {
			var e error
			reposPage, ghResponse, e = client.ghClient.Repositories.ListByUser(ctx, user,
				&github.RepositoryListByUserOptions{ListOptions: github.ListOptions{Page: page}})
			return ghResponse, e
		})
		if err != nil {
			return nil, err
		}
		for _, r := range reposPage {
			repos = append(repos, r.GetName())
		}
		if page >= ghResponse.LastPage || ghResponse.LastPage == 0 {
			break
		}
	}
	return repos, nil
}

// ListBranches on GitHub
func (client *GitHubClient) ListBranches(ctx context.Context, owner, repository string) (branchList []string, err error) {
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		branchList, ghResponse, err = client.executeListBranch(ctx, owner, repository)
		return ghResponse, err
	})
	return
}

func (client *GitHubClient) executeListBranch(ctx context.Context, owner, repository string) ([]string, *github.Response, error) {
	branches, ghResponse, err := client.ghClient.Repositories.ListBranches(ctx, owner, repository, nil)
	if err != nil {
		return []string{}, ghResponse, err
	}

	branchList := make([]string, 0, len(branches))
	for _, branch := range branches {
		branchList = append(branchList, *branch.Name)
	}
	return branchList, ghResponse, nil
}

// CreateWebhook on GitHub
func (client *GitHubClient) CreateWebhook(ctx context.Context, owner, repository, _, payloadURL string,
	webhookEvents ...vcsutils.WebhookEvent) (string, string, error) {
	token := vcsutils.CreateToken()
	hook := createGitHubHook(token, payloadURL, webhookEvents...)
	var ghResponseHook *github.Hook
	var err error
	if err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		ghResponseHook, ghResponse, err = client.ghClient.Repositories.CreateHook(ctx, owner, repository, hook)
		return ghResponse, err
	}); err != nil {
		return "", "", err
	}

	return strconv.FormatInt(*ghResponseHook.ID, 10), token, nil
}

// UpdateWebhook on GitHub
func (client *GitHubClient) UpdateWebhook(ctx context.Context, owner, repository, _, payloadURL, token,
	webhookID string, webhookEvents ...vcsutils.WebhookEvent) error {
	webhookIDInt64, err := strconv.ParseInt(webhookID, 10, 64)
	if err != nil {
		return err
	}

	hook := createGitHubHook(token, payloadURL, webhookEvents...)
	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		_, ghResponse, err = client.ghClient.Repositories.EditHook(ctx, owner, repository, webhookIDInt64, hook)
		return ghResponse, err
	})
}

// DeleteWebhook on GitHub
func (client *GitHubClient) DeleteWebhook(ctx context.Context, owner, repository, webhookID string) error {
	webhookIDInt64, err := strconv.ParseInt(webhookID, 10, 64)
	if err != nil {
		return err
	}

	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		return client.ghClient.Repositories.DeleteHook(ctx, owner, repository, webhookIDInt64)
	})
}

// SetCommitStatus on GitHub
func (client *GitHubClient) SetCommitStatus(ctx context.Context, commitStatus CommitStatus, owner, repository, ref,
	title, description, detailsURL string) error {
	state := getGitHubCommitState(commitStatus)
	status := &github.RepoStatus{
		Context:     &title,
		TargetURL:   &detailsURL,
		State:       &state,
		Description: &description,
	}

	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, ghResponse, err := client.ghClient.Repositories.CreateStatus(ctx, owner, repository, ref, status)
		return ghResponse, err
	})
}

// GetCommitStatuses on GitHub
func (client *GitHubClient) GetCommitStatuses(ctx context.Context, owner, repository, ref string) (statusInfoList []CommitStatusInfo, err error) {
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		statusInfoList, ghResponse, err = client.executeGetCommitStatuses(ctx, owner, repository, ref)
		return ghResponse, err
	})
	return
}

func (client *GitHubClient) executeGetCommitStatuses(ctx context.Context, owner, repository, ref string) (statusInfoList []CommitStatusInfo, ghResponse *github.Response, err error) {
	statuses, ghResponse, err := client.ghClient.Repositories.GetCombinedStatus(ctx, owner, repository, ref, nil)
	if err != nil {
		return
	}

	for _, singleStatus := range statuses.Statuses {
		statusInfoList = append(statusInfoList, CommitStatusInfo{
			State:         commitStatusAsStringToStatus(*singleStatus.State),
			Description:   singleStatus.GetDescription(),
			DetailsUrl:    singleStatus.GetTargetURL(),
			Creator:       singleStatus.GetCreator().GetName(),
			LastUpdatedAt: singleStatus.GetUpdatedAt().Time,
			CreatedAt:     singleStatus.GetCreatedAt().Time,
		})
	}
	return
}

// DownloadRepository on GitHub
func (client *GitHubClient) DownloadRepository(ctx context.Context, owner, repository, branch, localPath string) (err error) {
	// Get the archive download link from GitHub
	var baseURL *url.URL
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		baseURL, ghResponse, err = client.executeGetArchiveLink(ctx, owner, repository, branch)
		return ghResponse, err
	})
	if err != nil {
		return
	}

	// Download the archive. Register the close before the error return: a rate-limit
	// or status error comes back with an open body. Do can also fail with a nil response.
	httpResponse, err := client.executeDownloadArchiveFromLink(ctx, baseURL.String())
	if httpResponse != nil && httpResponse.Body != nil {
		defer func() { err = errors.Join(err, httpResponse.Body.Close()) }()
	}
	if err != nil {
		return
	}
	client.logger.Info(repository, vcsutils.SuccessfulRepoDownload)

	// Untar the archive
	if err = vcsutils.Untar(localPath, httpResponse.Body, true); err != nil {
		return
	}
	client.logger.Info(vcsutils.SuccessfulRepoExtraction)

	repositoryInfo, err := client.GetRepositoryInfo(ctx, owner, repository)
	if err != nil {
		return
	}
	// Create a .git folder in the archive with the remote repository HTTP clone url
	err = vcsutils.CreateDotGitFolderWithRemote(localPath, vcsutils.RemoteName, repositoryInfo.CloneInfo.HTTP)
	return
}

func (client *GitHubClient) executeGetArchiveLink(ctx context.Context, owner, repository, branch string) (baseURL *url.URL, ghResponse *github.Response, err error) {
	client.logger.Debug("Getting GitHub archive link to download")
	return client.ghClient.Repositories.GetArchiveLink(ctx, owner, repository, github.Tarball,
		&github.RepositoryContentGetOptions{Ref: branch}, 5)
}

// executeDownloadArchiveFromLink downloads archive bytes from an absolute URL.
// It is excluded from runWithRateLimitRetries. A rate-limited response is returned
// as *github.RateLimitError or *github.AbuseRateLimitError so the caller can handle
// it. shouldRetryIfRateLimitExceeded does not retry those types, so wrapping this
// call would not retry it either. The archive link request is the retried call.
func (client *GitHubClient) executeDownloadArchiveFromLink(ctx context.Context, baseURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL, nil)
	if err != nil {
		return nil, err
	}
	httpResponse, err := client.ghClient.Client().Do(req)
	if err != nil {
		return httpResponse, err
	}
	if rateLimitedHTTPResponse(httpResponse) {
		// CheckResponse keeps the typed rate-limit error. The generic status
		// helper below would replace it with an untyped string.
		return httpResponse, github.CheckResponse(httpResponse)
	}
	return httpResponse, vcsutils.CheckResponseStatusWithBody(httpResponse, http.StatusOK)
}

func rateLimitedHTTPResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden || resp.Header == nil {
		return false
	}
	return resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""
}

func (client *GitHubClient) GetPullRequestCommentSizeLimit() int {
	return githubPrContentSizeLimit
}

func (client *GitHubClient) GetPullRequestDetailsSizeLimit() int {
	return githubPrContentSizeLimit
}

// CreatePullRequest on GitHub
func (client *GitHubClient) CreatePullRequest(ctx context.Context, owner, repository, sourceBranch, targetBranch, title, description string) error {
	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, githubResponse, err := client.executeCreatePullRequest(ctx, owner, repository, sourceBranch, targetBranch, title, description)
		return githubResponse, err
	})
}

func (client *GitHubClient) CreatePullRequestDetailed(ctx context.Context, owner, repository, sourceBranch, targetBranch, title, description string) (CreatedPullRequestInfo, error) {
	var prInfo CreatedPullRequestInfo

	err := client.runWithRateLimitRetries(func() (*github.Response, error) {
		pr, ghResponse, err := client.executeCreatePullRequest(ctx, owner, repository, sourceBranch, targetBranch, title, description)
		if err != nil {
			return ghResponse, err
		}
		prInfo = mapToPullRequestInfo(pr)
		return ghResponse, nil
	})

	return prInfo, err
}

func (client *GitHubClient) executeCreatePullRequest(ctx context.Context, owner, repository, sourceBranch, targetBranch, title, description string) (*github.PullRequest, *github.Response, error) {
	head := owner + ":" + sourceBranch
	client.logger.Debug(vcsutils.CreatingPullRequest, title)

	pr, ghResponse, err := client.ghClient.PullRequests.Create(ctx, owner, repository, &github.NewPullRequest{
		Title: &title,
		Body:  &description,
		Head:  &head,
		Base:  &targetBranch,
	})
	return pr, ghResponse, err
}

func mapToPullRequestInfo(pr *github.PullRequest) CreatedPullRequestInfo {
	return CreatedPullRequestInfo{
		Number:      pr.GetNumber(),
		URL:         pr.GetHTMLURL(),
		StatusesUrl: pr.GetStatusesURL(),
	}
}

// UpdatePullRequest on GitHub
func (client *GitHubClient) UpdatePullRequest(ctx context.Context, owner, repository, title, body, targetBranchName string, id int, state vcsutils.PullRequestState) error {
	client.logger.Debug(vcsutils.UpdatingPullRequest, id)
	var baseRef *github.PullRequestBranch
	if targetBranchName != "" {
		baseRef = &github.PullRequestBranch{Ref: &targetBranchName}
	}
	pullRequest := &github.PullRequest{
		Body:  &body,
		Title: &title,
		State: vcsutils.MapPullRequestState(&state),
		Base:  baseRef,
	}

	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, ghResponse, err := client.ghClient.PullRequests.Edit(ctx, owner, repository, id, pullRequest)
		return ghResponse, err
	})
}

// ListOpenPullRequestsWithBody on GitHub
func (client *GitHubClient) ListOpenPullRequestsWithBody(ctx context.Context, owner, repository string) ([]PullRequestInfo, error) {
	return client.getOpenPullRequests(ctx, owner, repository, true)
}

// ListOpenPullRequests on GitHub
func (client *GitHubClient) ListOpenPullRequests(ctx context.Context, owner, repository string) ([]PullRequestInfo, error) {
	return client.getOpenPullRequests(ctx, owner, repository, false)
}

func (client *GitHubClient) getOpenPullRequests(ctx context.Context, owner, repository string, withBody bool) ([]PullRequestInfo, error) {
	var pullRequests []*github.PullRequest
	client.logger.Debug(vcsutils.FetchingOpenPullRequests, repository)
	err := client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		var err error
		pullRequests, ghResponse, err = client.ghClient.PullRequests.List(ctx, owner, repository, &github.PullRequestListOptions{State: "open"})
		return ghResponse, err
	})
	if err != nil {
		return []PullRequestInfo{}, err
	}

	return mapGitHubPullRequestToPullRequestInfoList(pullRequests, withBody)
}

func (client *GitHubClient) GetPullRequestByID(ctx context.Context, owner, repository string, pullRequestId int) (PullRequestInfo, error) {
	var pullRequest *github.PullRequest
	var ghResponse *github.Response
	var err error
	client.logger.Debug(vcsutils.FetchingPullRequestById, repository)
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		pullRequest, ghResponse, err = client.ghClient.PullRequests.Get(ctx, owner, repository, pullRequestId)
		return ghResponse, err
	})
	if err != nil {
		return PullRequestInfo{}, err
	}

	if err = vcsutils.CheckResponseStatusWithBody(ghResponse.Response, http.StatusOK); err != nil {
		return PullRequestInfo{}, err
	}

	return mapGitHubPullRequestToPullRequestInfo(pullRequest, false)
}

func mapGitHubPullRequestToPullRequestInfo(ghPullRequest *github.PullRequest, withBody bool) (PullRequestInfo, error) {
	var sourceBranch, targetBranch string
	var err1, err2 error
	if ghPullRequest != nil && ghPullRequest.Head != nil && ghPullRequest.Base != nil {
		sourceBranch, err1 = extractBranchFromLabel(vcsutils.DefaultIfNotNil(ghPullRequest.Head.Label))
		targetBranch, err2 = extractBranchFromLabel(vcsutils.DefaultIfNotNil(ghPullRequest.Base.Label))
		err := errors.Join(err1, err2)
		if err != nil {
			return PullRequestInfo{}, err
		}
	}

	var sourceRepoName, sourceRepoOwner string
	if ghPullRequest.Head.Repo == nil {
		return PullRequestInfo{}, errors.New("the source repository information is missing when fetching the pull request details")
	}
	if ghPullRequest.Head.Repo.Owner == nil {
		return PullRequestInfo{}, errors.New("the source repository owner name is missing when fetching the pull request details")
	}
	sourceRepoName = vcsutils.DefaultIfNotNil(ghPullRequest.Head.Repo.Name)
	sourceRepoOwner = vcsutils.DefaultIfNotNil(ghPullRequest.Head.Repo.Owner.Login)

	var targetRepoName, targetRepoOwner string
	if ghPullRequest.Base.Repo == nil {
		return PullRequestInfo{}, errors.New("the target repository information is missing when fetching the pull request details")
	}
	if ghPullRequest.Base.Repo.Owner == nil {
		return PullRequestInfo{}, errors.New("the target repository owner name is missing when fetching the pull request details")
	}
	targetRepoName = vcsutils.DefaultIfNotNil(ghPullRequest.Base.Repo.Name)
	targetRepoOwner = vcsutils.DefaultIfNotNil(ghPullRequest.Base.Repo.Owner.Login)

	var body string
	if withBody {
		body = vcsutils.DefaultIfNotNil(ghPullRequest.Body)
	}

	return PullRequestInfo{
		ID:     int64(vcsutils.DefaultIfNotNil(ghPullRequest.Number)),
		Title:  vcsutils.DefaultIfNotNil(ghPullRequest.Title),
		URL:    vcsutils.DefaultIfNotNil(ghPullRequest.HTMLURL),
		Body:   body,
		Author: vcsutils.DefaultIfNotNil(ghPullRequest.User.Login),
		Source: BranchInfo{
			Name:       sourceBranch,
			Repository: sourceRepoName,
			Owner:      sourceRepoOwner,
		},
		Target: BranchInfo{
			Name:       targetBranch,
			Repository: targetRepoName,
			Owner:      targetRepoOwner,
		},
		Status: vcsutils.DefaultIfNotNil(ghPullRequest.State),
	}, nil
}

// Extracts branch name from the following expected label format repo:branch
func extractBranchFromLabel(label string) (string, error) {
	split := strings.Split(label, ":")
	if len(split) <= 1 {
		return "", fmt.Errorf("bad label format %s", label)
	}
	return split[1], nil
}

// AddPullRequestComment on GitHub
func (client *GitHubClient) AddPullRequestComment(ctx context.Context, owner, repository, content string, pullRequestID int) error {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository, "content": content})
	if err != nil {
		return err
	}

	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		// We use the Issues API to add a regular comment. The PullRequests API adds a code review comment.
		_, ghResponse, err = client.ghClient.Issues.CreateComment(ctx, owner, repository, pullRequestID, &github.IssueComment{Body: &content})
		return ghResponse, err
	})
}

// AddPullRequestReviewComments on GitHub
func (client *GitHubClient) AddPullRequestReviewComments(ctx context.Context, owner, repository string, pullRequestID int, comments ...PullRequestComment) error {
	prID := strconv.Itoa(pullRequestID)
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository, "pullRequestID": prID})
	if err != nil {
		return err
	}
	if len(comments) == 0 {
		return errors.New(vcsutils.ErrNoCommentsProvided)
	}

	var commits []*github.RepositoryCommit
	var ghResponse *github.Response
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		commits, ghResponse, err = client.ghClient.PullRequests.ListCommits(ctx, owner, repository, pullRequestID, nil)
		return ghResponse, err
	})
	if err != nil {
		return err
	}
	if len(commits) == 0 {
		return errors.New("could not fetch the commits list for pull request " + prID)
	}

	latestCommitSHA := commits[len(commits)-1].GetSHA()

	for _, comment := range comments {
		err = client.runWithRateLimitRetries(func() (*github.Response, error) {
			ghResponse, err = client.executeCreatePullRequestReviewComment(ctx, owner, repository, latestCommitSHA, pullRequestID, comment)
			return ghResponse, err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (client *GitHubClient) executeCreatePullRequestReviewComment(ctx context.Context, owner, repository, latestCommitSHA string, pullRequestID int, comment PullRequestComment) (*github.Response, error) {
	filePath := filepath.Clean(comment.NewFilePath)
	startLine := &comment.NewStartLine
	// GitHub API won't accept 'start_line' if it equals the end line
	if *startLine == comment.NewEndLine {
		startLine = nil
	}
	_, ghResponse, err := client.ghClient.PullRequests.CreateComment(ctx, owner, repository, pullRequestID, &github.PullRequestComment{
		CommitID:  &latestCommitSHA,
		Body:      &comment.Content,
		StartLine: startLine,
		Line:      &comment.NewEndLine,
		Path:      &filePath,
	})
	if err != nil {
		err = fmt.Errorf("could not create a code review comment for <%s/%s> in pull request %d. error received: %w",
			owner, repository, pullRequestID, err)
	}
	return ghResponse, err
}

// ListPullRequestReviewComments on GitHub
func (client *GitHubClient) ListPullRequestReviewComments(ctx context.Context, owner, repository string, pullRequestID int) ([]CommentInfo, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository})
	if err != nil {
		return nil, err
	}

	commentsInfoList := []CommentInfo{}
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		commentsInfoList, ghResponse, err = client.executeListPullRequestReviewComments(ctx, owner, repository, pullRequestID)
		return ghResponse, err
	})
	return commentsInfoList, err
}

// ListPullRequestReviews on GitHub
func (client *GitHubClient) ListPullRequestReviews(ctx context.Context, owner, repository string, pullRequestID int) ([]PullRequestReviewDetails, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository})
	if err != nil {
		return nil, err
	}

	var reviews []*github.PullRequestReview
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		reviews, ghResponse, err = client.ghClient.PullRequests.ListReviews(ctx, owner, repository, pullRequestID, nil)
		return ghResponse, err
	})
	if err != nil {
		return nil, err
	}

	var reviewInfos []PullRequestReviewDetails
	for _, review := range reviews {
		reviewInfos = append(reviewInfos, PullRequestReviewDetails{
			ID:          review.GetID(),
			Reviewer:    review.GetUser().GetLogin(),
			Body:        review.GetBody(),
			State:       review.GetState(),
			SubmittedAt: review.GetSubmittedAt().String(),
			CommitID:    review.GetCommitID(),
		})
	}

	return reviewInfos, nil
}

func (client *GitHubClient) executeListPullRequestReviewComments(ctx context.Context, owner, repository string, pullRequestID int) ([]CommentInfo, *github.Response, error) {
	commentsList, ghResponse, err := client.ghClient.PullRequests.ListComments(ctx, owner, repository, pullRequestID, nil)
	if err != nil {
		return []CommentInfo{}, ghResponse, err
	}
	commentsInfoList := []CommentInfo{}
	for _, comment := range commentsList {
		commentsInfoList = append(commentsInfoList, CommentInfo{
			ID:      comment.GetID(),
			Content: comment.GetBody(),
			Created: comment.GetCreatedAt().Time,
		})
	}
	return commentsInfoList, ghResponse, nil
}

// ListPullRequestComments on GitHub
func (client *GitHubClient) ListPullRequestComments(ctx context.Context, owner, repository string, pullRequestID int) ([]CommentInfo, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository})
	if err != nil {
		return []CommentInfo{}, err
	}

	var commentsList []*github.IssueComment
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		commentsList, ghResponse, err = client.ghClient.Issues.ListComments(ctx, owner, repository, pullRequestID, &github.IssueListCommentsOptions{})
		return ghResponse, err
	})

	if err != nil {
		return []CommentInfo{}, err
	}

	return mapGitHubIssuesCommentToCommentInfoList(commentsList)
}

// DeletePullRequestReviewComments on GitHub
func (client *GitHubClient) DeletePullRequestReviewComments(ctx context.Context, owner, repository string, _ int, comments ...CommentInfo) error {
	for _, comment := range comments {
		commentID := comment.ID
		err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository, "commentID": strconv.FormatInt(commentID, 10)})
		if err != nil {
			return err
		}

		err = client.runWithRateLimitRetries(func() (*github.Response, error) {
			return client.executeDeletePullRequestReviewComment(ctx, owner, repository, commentID)
		})
		if err != nil {
			return err
		}

	}
	return nil
}

func (client *GitHubClient) executeDeletePullRequestReviewComment(ctx context.Context, owner, repository string, commentID int64) (*github.Response, error) {
	ghResponse, err := client.ghClient.PullRequests.DeleteComment(ctx, owner, repository, commentID)
	if err != nil {
		err = fmt.Errorf("could not delete pull request review comment: %w", err)
	}
	return ghResponse, err
}

// DeletePullRequestComment on GitHub
func (client *GitHubClient) DeletePullRequestComment(ctx context.Context, owner, repository string, _, commentID int) error {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository})
	if err != nil {
		return err
	}
	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		return client.executeDeletePullRequestComment(ctx, owner, repository, commentID)
	})
}

func (client *GitHubClient) executeDeletePullRequestComment(ctx context.Context, owner, repository string, commentID int) (*github.Response, error) {
	ghResponse, err := client.ghClient.Issues.DeleteComment(ctx, owner, repository, int64(commentID))
	if err != nil {
		return ghResponse, err
	}

	var statusCode int
	if ghResponse.Response != nil {
		statusCode = ghResponse.StatusCode
	}
	if statusCode != http.StatusNoContent && statusCode != http.StatusOK {
		return ghResponse, fmt.Errorf("expected %d status code while received %d status code", http.StatusNoContent, ghResponse.StatusCode)
	}

	return ghResponse, nil
}

// GetLatestCommit on GitHub
func (client *GitHubClient) GetLatestCommit(ctx context.Context, owner, repository, branch string) (CommitInfo, error) {
	commits, err := client.GetCommits(ctx, owner, repository, branch)
	if err != nil {
		return CommitInfo{}, err
	}
	latestCommit := CommitInfo{}
	if len(commits) > 0 {
		latestCommit = commits[0]
	}
	return latestCommit, nil
}

// GetCommits on GitHub
func (client *GitHubClient) GetCommits(ctx context.Context, owner, repository, branch string) ([]CommitInfo, error) {
	err := validateParametersNotBlank(map[string]string{
		"owner":      owner,
		"repository": repository,
		"branch":     branch,
	})
	if err != nil {
		return nil, err
	}

	var commitsInfo []CommitInfo
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		listOptions := &github.CommitsListOptions{
			SHA: branch,
			ListOptions: github.ListOptions{
				Page:    1,
				PerPage: vcsutils.NumberOfCommitsToFetch,
			},
		}
		commitsInfo, ghResponse, err = client.executeGetCommits(ctx, owner, repository, listOptions)
		return ghResponse, err
	})
	return commitsInfo, err
}

// GetCommitsWithQueryOptions on GitHub
func (client *GitHubClient) GetCommitsWithQueryOptions(ctx context.Context, owner, repository string, listOptions GitCommitsQueryOptions) ([]CommitInfo, error) {
	err := validateParametersNotBlank(map[string]string{
		"owner":      owner,
		"repository": repository,
	})
	if err != nil {
		return nil, err
	}
	var commitsInfo []CommitInfo
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		commitsInfo, ghResponse, err = client.executeGetCommits(ctx, owner, repository, convertToGitHubCommitsListOptions(listOptions))
		return ghResponse, err
	})
	return commitsInfo, err
}

func convertToGitHubCommitsListOptions(listOptions GitCommitsQueryOptions) *github.CommitsListOptions {
	return &github.CommitsListOptions{
		Since: listOptions.Since,
		Until: time.Now(),
		ListOptions: github.ListOptions{
			Page:    listOptions.Page,
			PerPage: listOptions.PerPage,
		},
	}
}

func (client *GitHubClient) executeGetCommits(ctx context.Context, owner, repository string, listOptions *github.CommitsListOptions) ([]CommitInfo, *github.Response, error) {
	commits, ghResponse, err := client.ghClient.Repositories.ListCommits(ctx, owner, repository, listOptions)
	if err != nil {
		return nil, ghResponse, err
	}

	var commitsInfo []CommitInfo
	for _, commit := range commits {
		commitInfo := mapGitHubCommitToCommitInfo(commit)
		commitsInfo = append(commitsInfo, commitInfo)
	}
	return commitsInfo, ghResponse, nil
}

// GetRepositoryInfo on GitHub
func (client *GitHubClient) GetRepositoryInfo(ctx context.Context, owner, repository string) (RepositoryInfo, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository})
	if err != nil {
		return RepositoryInfo{}, err
	}

	var repo *github.Repository
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		repo, ghResponse, err = client.ghClient.Repositories.Get(ctx, owner, repository)
		return ghResponse, err
	})
	if err != nil {
		return RepositoryInfo{}, err
	}

	return RepositoryInfo{RepositoryVisibility: getGitHubRepositoryVisibility(repo), CloneInfo: CloneInfo{HTTP: repo.GetCloneURL(), SSH: repo.GetSSHURL()}}, nil
}

// GetCommitBySha on GitHub
func (client *GitHubClient) GetCommitBySha(ctx context.Context, owner, repository, sha string) (CommitInfo, error) {
	err := validateParametersNotBlank(map[string]string{
		"owner":      owner,
		"repository": repository,
		"sha":        sha,
	})
	if err != nil {
		return CommitInfo{}, err
	}

	var commit *github.RepositoryCommit
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		commit, ghResponse, err = client.ghClient.Repositories.GetCommit(ctx, owner, repository, sha, nil)
		return ghResponse, err
	})
	if err != nil {
		return CommitInfo{}, err
	}

	return mapGitHubCommitToCommitInfo(commit), nil
}

// CreateLabel on GitHub
func (client *GitHubClient) CreateLabel(ctx context.Context, owner, repository string, labelInfo LabelInfo) error {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository, "LabelInfo.name": labelInfo.Name})
	if err != nil {
		return err
	}

	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		_, ghResponse, err = client.ghClient.Issues.CreateLabel(ctx, owner, repository, &github.Label{
			Name:        &labelInfo.Name,
			Description: &labelInfo.Description,
			Color:       &labelInfo.Color,
		})
		return ghResponse, err
	})
}

// GetLabel on GitHub
func (client *GitHubClient) GetLabel(ctx context.Context, owner, repository, name string) (*LabelInfo, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository, "name": name})
	if err != nil {
		return nil, err
	}

	var labelInfo *LabelInfo
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		labelInfo, ghResponse, err = client.executeGetLabel(ctx, owner, repository, name)
		return ghResponse, err
	})
	return labelInfo, err
}

func (client *GitHubClient) executeGetLabel(ctx context.Context, owner, repository, name string) (*LabelInfo, *github.Response, error) {
	label, ghResponse, err := client.ghClient.Issues.GetLabel(ctx, owner, repository, name)
	if err != nil {
		if ghResponse != nil && ghResponse.Response != nil && ghResponse.StatusCode == http.StatusNotFound {
			return nil, ghResponse, nil
		}
		return nil, ghResponse, err
	}

	labelInfo := &LabelInfo{
		Name:        *label.Name,
		Description: *label.Description,
		Color:       *label.Color,
	}
	return labelInfo, ghResponse, nil
}

// ListPullRequestLabels on GitHub
func (client *GitHubClient) ListPullRequestLabels(ctx context.Context, owner, repository string, pullRequestID int) ([]string, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository})
	if err != nil {
		return nil, err
	}

	results := []string{}
	for nextPage := 0; ; nextPage++ {
		options := &github.ListOptions{Page: nextPage}
		var labels []*github.Label
		var ghResponse *github.Response
		err = client.runWithRateLimitRetries(func() (*github.Response, error) {
			labels, ghResponse, err = client.ghClient.Issues.ListLabelsByIssue(ctx, owner, repository, pullRequestID, options)
			return ghResponse, err
		})
		if err != nil {
			return nil, err
		}
		for _, label := range labels {
			results = append(results, *label.Name)
		}
		if nextPage+1 >= ghResponse.LastPage {
			break
		}
	}
	return results, nil
}

func (client *GitHubClient) ListPullRequestsAssociatedWithCommit(ctx context.Context, owner, repository string, commitSHA string) ([]PullRequestInfo, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository})
	if err != nil {
		return nil, err
	}

	var pulls []*github.PullRequest
	if err = client.runWithRateLimitRetries(func() (ghResponse *github.Response, err error) {
		pulls, ghResponse, err = client.ghClient.PullRequests.ListPullRequestsWithCommit(ctx, owner, repository, commitSHA, nil)
		return ghResponse, err
	}); err != nil {
		return nil, err
	}
	return mapGitHubPullRequestToPullRequestInfoList(pulls, false)
}

// UnlabelPullRequest on GitHub
func (client *GitHubClient) UnlabelPullRequest(ctx context.Context, owner, repository, name string, pullRequestID int) error {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository})
	if err != nil {
		return err
	}

	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		return client.ghClient.Issues.RemoveLabelForIssue(ctx, owner, repository, pullRequestID, name)
	})
}

// UploadCodeScanning to GitHub Security tab
func (client *GitHubClient) UploadCodeScanning(ctx context.Context, owner, repository, branch, sarifContent string) (id string, err error) {
	commit, err := client.GetLatestCommit(ctx, owner, repository, branch)
	if err != nil {
		return
	}

	commitSHA := commit.Hash
	branch = vcsutils.AddBranchPrefix(branch)
	client.logger.Debug(vcsutils.UploadingCodeScanning, repository, "/", branch)

	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		id, ghResponse, err = client.executeUploadCodeScanning(ctx, owner, repository, branch, commitSHA, sarifContent)
		return ghResponse, err
	})
	return
}

func (client *GitHubClient) UploadCodeScanningWithRef(ctx context.Context, owner, repository, ref, commitSHA, sarifContent string) (id string, err error) {
	client.logger.Debug(vcsutils.UploadingCodeScanning, repository, "/", ref)

	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		id, ghResponse, err = client.executeUploadCodeScanning(ctx, owner, repository, ref, commitSHA, sarifContent)
		return ghResponse, err
	})
	return
}

func (client *GitHubClient) executeUploadCodeScanning(ctx context.Context, owner, repository, ref, commitSHA, sarifContent string) (id string, ghResponse *github.Response, err error) {
	encodedSarif, err := encodeScanningResult(sarifContent)
	if err != nil {
		return
	}

	sarifID, ghResponse, err := client.ghClient.CodeScanning.UploadSarif(ctx, owner, repository, &github.SarifAnalysis{
		CommitSHA: &commitSHA,
		Ref:       &ref,
		Sarif:     &encodedSarif,
	})

	// According to go-github API - successful ghResponse will return 202 status code
	// The body of the ghResponse will appear in the error, and the Sarif struct will be empty.
	if err != nil && (ghResponse == nil || ghResponse.Response == nil || ghResponse.StatusCode != http.StatusAccepted) {
		return
	}

	id = extractIdFronSarifIDIfExists(sarifID)
	return
}

func extractIdFronSarifIDIfExists(sarifID *github.SarifID) string {
	if sarifID != nil && *sarifID.ID != "" {
		return *sarifID.ID
	}
	return ""
}

// DownloadFileFromRepo on GitHub
func (client *GitHubClient) DownloadFileFromRepo(ctx context.Context, owner, repository, branch, path string) (content []byte, statusCode int, err error) {
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		content, statusCode, ghResponse, err = client.executeDownloadFileFromRepo(ctx, owner, repository, branch, path)
		return ghResponse, err
	})

	return
}

func (client *GitHubClient) executeDownloadFileFromRepo(ctx context.Context, owner, repository, branch, path string) (content []byte, statusCode int, ghResponse *github.Response, err error) {
	fileContent, _, ghResponse, err := client.ghClient.Repositories.GetContents(ctx, owner, repository, path, &github.RepositoryContentGetOptions{Ref: branch})
	if ghResponse == nil || ghResponse.Response == nil {
		return
	}

	statusCode = ghResponse.StatusCode
	if err != nil {
		if statusCode != http.StatusOK {
			err = fmt.Errorf("expected %d status code while received %d status code: %w", http.StatusOK, ghResponse.StatusCode, err)
		}
		return
	}

	if fileContent != nil {
		var contentStr string
		contentStr, err = fileContent.GetContent()
		if err != nil {
			return
		}
		content = []byte(contentStr)
	}
	return
}

// GetRepositoryEnvironmentInfo on GitHub
func (client *GitHubClient) GetRepositoryEnvironmentInfo(ctx context.Context, owner, repository, name string) (RepositoryEnvironmentInfo, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository, "name": name})
	if err != nil {
		return RepositoryEnvironmentInfo{}, err
	}

	var repositoryEnvInfo *RepositoryEnvironmentInfo
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		repositoryEnvInfo, ghResponse, err = client.executeGetRepositoryEnvironmentInfo(ctx, owner, repository, name)
		return ghResponse, err
	})
	return *repositoryEnvInfo, err
}

func (client *GitHubClient) CreateBranch(ctx context.Context, owner, repository, sourceBranch, newBranch string) error {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repository": repository, "sourceBranch": sourceBranch, "newBranch": newBranch})
	if err != nil {
		return err
	}

	var sourceBranchRef *github.Reference
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		sourceBranch = vcsutils.AddBranchPrefix(sourceBranch)
		sourceBranchRef, _, err = client.ghClient.Git.GetRef(ctx, owner, repository, sourceBranch)
		if err != nil {
			return nil, err
		}
		return nil, nil
	})
	if err != nil {
		return err
	}

	if sourceBranchRef == nil {
		return fmt.Errorf("failed to get reference for source branch %s", sourceBranch)
	}
	if sourceBranchRef.Object == nil {
		return fmt.Errorf("source branch %s reference object is nil", sourceBranch)
	}

	latestCommitSHA := sourceBranchRef.Object.SHA
	newBranch = vcsutils.AddBranchPrefix(newBranch)
	ref := &github.Reference{
		Ref:    github.Ptr(newBranch),
		Object: &github.GitObject{SHA: latestCommitSHA},
	}

	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, _, err = client.ghClient.Git.CreateRef(ctx, owner, repository, ref)
		if err != nil {
			return nil, err
		}
		return nil, nil
	})
}

func (client *GitHubClient) AddOrganizationSecret(ctx context.Context, owner, secretName, secretValue string) error {
	err := validateParametersNotBlank(map[string]string{"secretName": secretName, "owner": owner, "secretValue": secretValue})
	if err != nil {
		return err
	}

	publicKey, _, err := client.ghClient.Actions.GetOrgPublicKey(ctx, owner)
	if err != nil {
		return err
	}

	encryptedValue, err := encryptSecret(publicKey, secretValue)
	if err != nil {
		return err
	}

	secret := &github.EncryptedSecret{
		Name:           secretName,
		KeyID:          publicKey.GetKeyID(),
		EncryptedValue: encryptedValue,
		Visibility:     "all",
	}

	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, err = client.ghClient.Actions.CreateOrUpdateOrgSecret(ctx, owner, secret)
		return nil, err
	})
	return err
}

func (client *GitHubClient) CheckIfOrgSecretExists(ctx context.Context, owner, secretName string) (bool, error) {
	err := validateParametersNotBlank(map[string]string{"secretName": secretName, "owner": owner})
	if err != nil {
		return false, err
	}

	var exists bool
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, ghResponse, err := client.ghClient.Actions.GetOrgSecret(ctx, owner, secretName)
		if err != nil {
			if ghResponse != nil && ghResponse.Response != nil && ghResponse.StatusCode == http.StatusNotFound {
				exists = false
				return ghResponse, nil
			}
			return ghResponse, err
		}
		exists = true
		return ghResponse, nil
	})
	return exists, err
}

func (client *GitHubClient) CreateOrgVariable(ctx context.Context, owner, variableName, variableValue string) error {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "variableName": variableName, "variableValue": variableValue})
	if err != nil {
		return err
	}

	variable := &github.ActionsVariable{
		Name:       variableName,
		Value:      variableValue,
		Visibility: github.Ptr("all"),
	}

	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, err = client.ghClient.Actions.CreateOrgVariable(ctx, owner, variable)
		return nil, err
	})
	return err
}

// AllowWorkflows sets both the allowed actions and the enabled repositories of the whole organization to "all",
// overwriting the organization's policy. Legacy flow, kept for callers that cannot provide a repository ID.
// Use AllowFrogbotWorkflow, which never widens the organization policy.
func (client *GitHubClient) AllowWorkflows(ctx context.Context, owner string) error {
	err := validateParametersNotBlank(map[string]string{"owner": owner})
	if err != nil {
		return err
	}

	requestBody := &github.ActionsPermissions{
		AllowedActions:      github.Ptr("all"),
		EnabledRepositories: github.Ptr("all"),
	}

	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, _, err = client.ghClient.Actions.EditActionsPermissions(ctx, owner, *requestBody)
		return nil, err
	})
	return err
}

func (client *GitHubClient) AllowFrogbotWorkflow(ctx context.Context, owner string, repoID int64) error {
	if err := validateParametersNotBlank(map[string]string{"owner": owner}); err != nil {
		return err
	}
	if !githubOwnerPattern.MatchString(owner) {
		return fmt.Errorf("validation failed: parameter 'owner' contains characters that GitHub does not allow in an owner name")
	}
	if repoID <= 0 {
		return fmt.Errorf("validation failed: required parameter 'repoID' must be positive")
	}
	run := &allowFrogbotWorkflowRun{owner: owner, repoID: repoID}
	// The flow and the rollback are each bounded, so a caller that waits longer than their sum always gets the final answer.
	flowCtx, cancelFlow := context.WithTimeout(ctx, allowFrogbotWorkflowFlowTimeout)
	defer cancelFlow()
	failedStep, err := client.applyAllowFrogbotWorkflow(flowCtx, run)
	if err == nil {
		return nil
	}

	allowFrogbotWorkflowErr := &AllowFrogbotWorkflowError{Err: err, FailedStep: failedStep, RepoMayBeEnabled: run.repoAddPossiblyApplied}
	if run.reposModeSwitched || run.actionsModeSwitched || run.actionsPatternsWritten {
		allowFrogbotWorkflowErr.RolledBack, allowFrogbotWorkflowErr.RestoreErrs = client.rollbackAllowFrogbotWorkflow(run)
	}
	return allowFrogbotWorkflowErr
}

func (e *AllowFrogbotWorkflowError) Error() string {
	rolledBack := "nothing"
	switch {
	case len(e.RolledBack) > 0:
		rolledBack = strings.Join(e.RolledBack, ", ")
	case len(e.RestoreErrs) > 0:
		rolledBack = "none succeeded (org may be changed)"
	}
	repoNote := ""
	if e.RepoMayBeEnabled {
		repoNote = "; repository may have been enabled"
	}
	errs := append([]error{fmt.Errorf("%w; failed step: %s; rolled back: %s%s", e.Err, e.FailedStep, rolledBack, repoNote)}, e.RestoreErrs...)
	return strings.ReplaceAll(errors.Join(errs...).Error(), "\n", "; ")
}

func (e *AllowFrogbotWorkflowError) Unwrap() []error {
	return append([]error{e.Err}, e.RestoreErrs...)
}

func (client *GitHubClient) applyAllowFrogbotWorkflow(ctx context.Context, run *allowFrogbotWorkflowRun) (string, error) {
	permissions, err := client.readOrgPermissions(ctx, run)
	if err != nil {
		return allowFrogbotWorkflowStepGetPermissions, err
	}
	run.originalReposMode, run.originalActionsMode = permissions.GetEnabledRepositories(), permissions.GetAllowedActions()
	if err = validateOrgPermissionsModes(run.originalReposMode, run.originalActionsMode); err != nil {
		return allowFrogbotWorkflowStepGetPermissions, err
	}
	if run.originalReposMode == actionsModeAll && run.originalActionsMode == actionsModeAll {
		return "", nil
	}

	currentReposMode := run.originalReposMode
	if run.originalReposMode == actionsModeNone {
		// GitHub omits allowed_actions while repos are none, so the actions rules below use the re-read.
		currentReposMode = actionsModeSelected
		applied, err := client.runAllowFrogbotWorkflowSubCall(ctx, func(ctx context.Context) (*github.Response, error) {
			_, resp, err := client.ghClient.Actions.EditActionsPermissions(ctx, run.owner, github.ActionsPermissions{EnabledRepositories: github.Ptr(actionsModeSelected)})
			return resp, err
		})
		run.reposModeSwitched = applied
		if err != nil {
			return allowFrogbotWorkflowStepUpdatePermissions, err
		}
		permissions, err = client.readOrgPermissions(ctx, run)
		if err != nil {
			return allowFrogbotWorkflowStepGetPermissions, err
		}
		run.originalActionsMode = permissions.GetAllowedActions()
		if err = validateOrgPermissionsModes(currentReposMode, run.originalActionsMode); err != nil {
			return allowFrogbotWorkflowStepGetPermissions, err
		}
	}
	if step, err := client.applyActionsPolicy(ctx, run, currentReposMode); err != nil {
		return step, err
	}

	if currentReposMode == actionsModeSelected {
		// Note: The repo addition is never rolled back even upon failure, as it might or might not apply.
		// Worst case scenario - the repo is added to the list and installation failed, and upon re-install we get a no-op here.
		run.repoAddPossiblyApplied, err = client.runAllowFrogbotWorkflowSubCall(ctx, func(ctx context.Context) (*github.Response, error) {
			return client.ghClient.Actions.AddEnabledReposInOrg(ctx, run.owner, run.repoID)
		})
		if err != nil {
			return allowFrogbotWorkflowStepEnableRepository, err
		}
	}

	return "", nil
}

func (client *GitHubClient) applyActionsPolicy(ctx context.Context, run *allowFrogbotWorkflowRun, currentReposMode string) (string, error) {
	switch run.originalActionsMode {
	case actionsModeAll:
		return "", nil
	case actionsModeSelected:
		return client.mergeFrogbotPatternsAndUpdateActions(ctx, run)
	}

	applied, err := client.runAllowFrogbotWorkflowSubCall(ctx, func(ctx context.Context) (*github.Response, error) {
		_, resp, err := client.ghClient.Actions.EditActionsPermissions(ctx, run.owner, github.ActionsPermissions{
			EnabledRepositories: github.Ptr(currentReposMode),
			AllowedActions:      github.Ptr(actionsModeSelected),
		})
		return resp, err
	})
	run.actionsModeSwitched = applied
	if err != nil {
		return allowFrogbotWorkflowStepUpdatePermissions, err
	}

	// The switch to 'selected' includes GitHub-owned actions be default, so we turn it off explicitly.
	fresh := github.ActionsAllowed{
		GithubOwnedAllowed: github.Ptr(false),
		VerifiedAllowed:    github.Ptr(false),
		PatternsAllowed:    []string{frogbotCheckoutActionPattern, frogbotActionPattern},
	}
	return client.writeSelectedActions(ctx, run, fresh)
}

func (client *GitHubClient) mergeFrogbotPatternsAndUpdateActions(ctx context.Context, run *allowFrogbotWorkflowRun) (string, error) {
	var stored *github.ActionsAllowed
	_, err := client.runAllowFrogbotWorkflowSubCall(ctx, func(ctx context.Context) (*github.Response, error) {
		var resp *github.Response
		var err error
		stored, resp, err = client.ghClient.Actions.GetActionsAllowed(ctx, run.owner)
		return resp, err
	})
	if err != nil {
		return allowFrogbotWorkflowStepGetSelected, err
	}
	run.originalSelectedActions = stored

	merged := slices.Clone(stored.PatternsAllowed)
	var actionsPatternsAdded []string
	for _, pattern := range []string{frogbotCheckoutActionPattern, frogbotActionPattern} {
		if !slices.Contains(merged, pattern) {
			merged = append(merged, pattern)
			actionsPatternsAdded = append(actionsPatternsAdded, pattern)
		}
	}
	if len(actionsPatternsAdded) == 0 {
		return "", nil
	}
	return client.writeSelectedActions(ctx, run, github.ActionsAllowed{
		GithubOwnedAllowed: stored.GithubOwnedAllowed,
		VerifiedAllowed:    stored.VerifiedAllowed,
		PatternsAllowed:    merged,
	})
}

func (client *GitHubClient) writeSelectedActions(ctx context.Context, run *allowFrogbotWorkflowRun, body github.ActionsAllowed) (string, error) {
	applied, err := client.runAllowFrogbotWorkflowSubCall(ctx, func(ctx context.Context) (*github.Response, error) {
		_, resp, err := client.ghClient.Actions.EditActionsAllowed(ctx, run.owner, body)
		return resp, err
	})
	run.actionsPatternsWritten = applied
	if err != nil {
		return allowFrogbotWorkflowStepUpdateSelected, err
	}
	return "", nil
}

func (client *GitHubClient) readOrgPermissions(ctx context.Context, run *allowFrogbotWorkflowRun) (*github.ActionsPermissions, error) {
	var perms *github.ActionsPermissions
	_, err := client.runAllowFrogbotWorkflowSubCall(ctx, func(ctx context.Context) (*github.Response, error) {
		var resp *github.Response
		var err error
		perms, resp, err = client.ghClient.Actions.GetActionsPermissions(ctx, run.owner)
		return resp, err
	})
	return perms, err
}

func validateOrgPermissionsModes(reposMode, actionsMode string) error {
	if reposMode != actionsModeNone && reposMode != actionsModeAll && reposMode != actionsModeSelected {
		return fmt.Errorf("unexpected enabled_repositories value %q", reposMode)
	}
	if reposMode == actionsModeNone {
		// GitHub omits allowed_actions when enabled_repositories is 'none', so it cannot be verified.
		// It is verified later when enabled_repositories is changed to 'selected'.
		return nil
	}
	if actionsMode != actionsModeAll && actionsMode != actionsModeSelected && actionsMode != actionsModeLocalOnly {
		return fmt.Errorf("unexpected allowed_actions value %q", actionsMode)
	}
	return nil
}

// possiblyApplied is sticky: any attempt with an unknown outcome keeps it set, so a later refusal does not clear it.
func (client *GitHubClient) runAllowFrogbotWorkflowSubCall(ctx context.Context, call func(ctx context.Context) (*github.Response, error)) (possiblyApplied bool, err error) {
	// No log lines here: central-integration builds the client with vcsutils.EmptyLogger. Details travel in the returned error only.
	executor := vcsutils.RetryExecutor{
		MaxRetries:               allowFrogbotWorkflowMaxAttempts - 1,
		RetriesIntervalMilliSecs: allowFrogbotWorkflowRetryIntervalMilliSecs,
		Logger:                   vcsutils.EmptyLogger{},
	}
	var failedAttempts []string
	executor.ExecutionHandler = func() (bool, error) {
		attemptCtx, cancel := context.WithTimeout(ctx, allowFrogbotWorkflowAttemptTimeout)
		defer cancel()
		attemptStart := time.Now()
		callErr := client.runWithRateLimitRetries(func() (*github.Response, error) { return call(attemptCtx) })
		if callErr != nil {
			failedAttempts = append(failedAttempts, fmt.Sprintf("attempt %d failed after %s: %v", len(failedAttempts)+1, time.Since(attemptStart).Round(100*time.Millisecond), callErr))
		}
		if callErr == nil {
			possiblyApplied = true
			return false, nil
		}
		// A per-attempt timeout also matches context.DeadlineExceeded, so only the parent's ctx.Err() tells a dead context apart.
		if ctx.Err() != nil {
			possiblyApplied = true
			return false, callErr
		}
		if isGitHubRefusal(callErr) {
			return false, callErr
		}
		possiblyApplied = true
		return true, callErr
	}
	err = executor.Execute()
	if err != nil && len(failedAttempts) > 1 {
		err = fmt.Errorf("%w (%s)", err, strings.Join(failedAttempts, " | "))
	}
	return possiblyApplied, err
}

func isGitHubRefusal(err error) bool {
	var rateLimitErr *github.RateLimitError
	var abuseErr *github.AbuseRateLimitError
	if errors.As(err, &rateLimitErr) || errors.As(err, &abuseErr) {
		return true
	}
	var errResp *github.ErrorResponse
	// A 409 is retried: after a timed-out attempt GitHub may still be processing it and rejects the next attempt until it finishes.
	return errors.As(err, &errResp) && errResp.Response != nil && errResp.Response.StatusCode < http.StatusInternalServerError && errResp.Response.StatusCode != http.StatusConflict
}

// rollbackAllowFrogbotWorkflow runs on a fresh context, so the install's cancellation can't stop it.
func (client *GitHubClient) rollbackAllowFrogbotWorkflow(run *allowFrogbotWorkflowRun) (succeeded []string, restoreErrs []error) {
	ctx, cancel := context.WithTimeout(context.Background(), allowFrogbotWorkflowRollbackTimeout)
	defer cancel()

	// GitHub returns 409 for enabled_repositories=none together with allowed_actions, but keeps allowed_actions value while repos are 'none'.
	// So the allow list is restored first (accepted only while allowed_actions is 'selected'), then allowed_actions, then enabled_repositories alone and last.
	var restores []allowFrogbotWorkflowRestore
	if run.originalActionsMode == actionsModeSelected && run.actionsPatternsWritten && run.originalSelectedActions != nil {
		restores = append(restores, client.patternsRestore(run))
	}

	if run.actionsModeSwitched {
		reposMode := run.originalReposMode
		if reposMode == actionsModeNone {
			// enabled_repositories must be 'selected' in order to change actions mode, or GitHub rejects the call.
			reposMode = actionsModeSelected
		}
		restores = append(restores, allowFrogbotWorkflowRestore{
			name: allowFrogbotWorkflowRestoreActionsMode,
			call: func(ctx context.Context) (*github.Response, error) {
				_, resp, err := client.ghClient.Actions.EditActionsPermissions(ctx, run.owner, github.ActionsPermissions{
					EnabledRepositories: github.Ptr(reposMode),
					AllowedActions:      github.Ptr(run.originalActionsMode),
				})
				return resp, err
			},
		})
	}

	if run.reposModeSwitched {
		restores = append(restores, allowFrogbotWorkflowRestore{
			name: allowFrogbotWorkflowRestoreReposMode,
			call: func(ctx context.Context) (*github.Response, error) {
				_, resp, err := client.ghClient.Actions.EditActionsPermissions(ctx, run.owner, github.ActionsPermissions{EnabledRepositories: github.Ptr(run.originalReposMode)})
				return resp, err
			},
		})
	}

	if len(restores) == 0 {
		return nil, nil
	}

	for _, restore := range restores {
		attempts := 0
		_, err := client.runAllowFrogbotWorkflowSubCall(ctx, func(ctx context.Context) (*github.Response, error) {
			attempts++
			return restore.call(ctx)
		})
		if err != nil {
			restoreErrs = append(restoreErrs, fmt.Errorf("rollback restore %s failed after %d attempts: %w", restore.name, attempts, err))
			continue
		}
		succeeded = append(succeeded, restore.name)
	}

	return succeeded, restoreErrs
}

func (client *GitHubClient) patternsRestore(run *allowFrogbotWorkflowRun) allowFrogbotWorkflowRestore {
	stored := run.originalSelectedActions
	// go-github drops an empty patterns_allowed, and GitHub would then keep our patterns, so the list is sent explicitly.
	patterns := stored.PatternsAllowed
	if patterns == nil {
		patterns = []string{}
	}

	// The restore replaces the whole list, so an admin edit made mid-flow is lost. GitHub offers no conditional write to prevent this.
	body := selectedActionsRestoreBody{GithubOwnedAllowed: stored.GithubOwnedAllowed, VerifiedAllowed: stored.VerifiedAllowed, PatternsAllowed: patterns}
	return allowFrogbotWorkflowRestore{
		name: allowFrogbotWorkflowRestorePatterns,
		call: func(ctx context.Context) (*github.Response, error) {
			req, err := client.ghClient.NewRequest(http.MethodPut, fmt.Sprintf(selectedActionsPathFormat, run.owner), body)
			if err != nil {
				return nil, err
			}
			return client.ghClient.Do(ctx, req, nil)
		},
	}
}

func (client *GitHubClient) TriggerWorkflow(ctx context.Context, owner, repo, eventType string, payload map[string]interface{}) error {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repo": repo, "eventType": eventType})
	if err != nil {
		return err
	}

	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal workflow payload: %w", err)
	}
	raw := json.RawMessage(rawPayload)

	return client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, resp, err := client.ghClient.Repositories.Dispatch(ctx, owner, repo, github.DispatchRequestOptions{
			EventType:     eventType,
			ClientPayload: &raw,
		})
		return resp, err
	})
}

func (client *GitHubClient) GetRepoCollaborators(ctx context.Context, owner, repo, affiliation, permission string) ([]string, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repo": repo, "affiliation": affiliation, "permission": permission})
	if err != nil {
		return nil, err
	}

	var collaborators []*github.User
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		var err error
		collaborators, ghResponse, err = client.ghClient.Repositories.ListCollaborators(ctx, owner, repo, &github.ListCollaboratorsOptions{
			Affiliation: affiliation,
			Permission:  permission,
		})
		return ghResponse, err
	})
	if err != nil {
		return nil, err
	}

	var names []string
	for _, collab := range collaborators {
		names = append(names, collab.GetLogin())
	}
	return names, nil
}

func (client *GitHubClient) GetRepoTeamsByPermissions(ctx context.Context, owner, repo string, permissions []string) ([]int64, error) {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repo": repo, "permissions": strings.Join(permissions, ",")})
	if err != nil {
		return nil, err
	}

	var allTeams []*github.Team
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var resp *github.Response
		var err error
		allTeams, resp, err = client.ghClient.Repositories.ListTeams(ctx, owner, repo, nil)
		return resp, err
	})
	if err != nil {
		return nil, err
	}

	permMap := make(map[string]bool)
	for _, p := range permissions {
		permMap[strings.ToLower(p)] = true
	}

	var matchedTeams []int64
	for _, team := range allTeams {
		if permMap[strings.ToLower(team.GetPermission())] {
			matchedTeams = append(matchedTeams, team.GetID())
		}
	}

	return matchedTeams, nil
}

func (client *GitHubClient) CreateOrUpdateEnvironment(ctx context.Context, owner, repo, envName string, teams []int64, users []string) error {
	err := validateParametersNotBlank(map[string]string{"owner": owner, "repo": repo, "envName": envName})
	if err != nil {
		return err
	}

	var envReviewers []*github.EnvReviewers
	for _, team := range teams {
		envReviewers = append(envReviewers, &github.EnvReviewers{
			Type: github.Ptr("Team"),
			ID:   &team,
		})
	}

	if len(envReviewers) >= ghMaxEnvReviewers {
		envReviewers = envReviewers[:ghMaxEnvReviewers]
		_, _, err := client.ghClient.Repositories.CreateUpdateEnvironment(ctx, owner, repo, envName, &github.CreateUpdateEnvironment{
			Reviewers: envReviewers,
		})
		return err
	}

	for _, userName := range users {
		user, _, err := client.ghClient.Users.Get(ctx, userName)

		if err != nil {
			return err
		}
		userId := user.GetID()
		envReviewers = append(envReviewers, &github.EnvReviewers{
			Type: github.Ptr("User"),
			ID:   github.Ptr(userId),
		})
	}

	if len(envReviewers) >= ghMaxEnvReviewers {
		envReviewers = envReviewers[:ghMaxEnvReviewers]
		_, _, err := client.ghClient.Repositories.CreateUpdateEnvironment(ctx, owner, repo, envName, &github.CreateUpdateEnvironment{
			Reviewers: envReviewers,
		})
		return err
	}

	_, _, err = client.ghClient.Repositories.CreateUpdateEnvironment(ctx, owner, repo, envName, &github.CreateUpdateEnvironment{
		Reviewers: envReviewers,
	})
	return err
}

func (client *GitHubClient) CommitAndPushFiles(
	ctx context.Context,
	owner, repo, sourceBranch, commitMessage, authorName, authorEmail string,
	files []FileToCommit,
) error {
	if len(files) == 0 {
		return errors.New("no files provided to commit")
	}

	if len(files) == 1 {
		client.logger.Debug("Using Contents API for single file commit")
		return client.commitSingleFile(ctx, owner, repo, sourceBranch, files[0], commitMessage, authorName, authorEmail)
	}

	client.logger.Debug("Using Git API for ", len(files), " file commit")
	return client.commitMultipleFiles(ctx, owner, repo, sourceBranch, files, commitMessage, authorName, authorEmail)
}

func (client *GitHubClient) commitSingleFile(
	ctx context.Context,
	owner, repo, branch string,
	file FileToCommit,
	commitMessage, authorName, authorEmail string,
) error {

	fileOptions := &github.RepositoryContentFileOptions{
		Message: &commitMessage,
		Content: []byte(file.Content),
		Branch:  &branch,
		Author: &github.CommitAuthor{
			Name:  &authorName,
			Email: &authorEmail,
		},
		Committer: &github.CommitAuthor{
			Name:  &authorName,
			Email: &authorEmail,
		},
	}

	// Contents API requires the current blob SHA when updating an existing file.
	var existing *github.RepositoryContent
	err := client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		var getErr error
		existing, _, ghResponse, getErr = client.ghClient.Repositories.GetContents(
			ctx, owner, repo, file.Path, &github.RepositoryContentGetOptions{Ref: branch})
		if getErr != nil {
			if ghResponse != nil && ghResponse.StatusCode == http.StatusNotFound {
				return ghResponse, nil
			}
			return ghResponse, getErr
		}
		return ghResponse, nil
	})
	if err != nil {
		return fmt.Errorf("failed to commit single file %s: %w", file.Path, err)
	}
	if existing != nil && existing.SHA != nil {
		fileOptions.SHA = existing.SHA
	}

	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, ghResponse, err := client.ghClient.Repositories.CreateFile(ctx, owner, repo, file.Path, fileOptions)
		return ghResponse, err
	})

	if err != nil {
		return fmt.Errorf("failed to commit single file %s: %w", file.Path, err)
	}
	return nil
}

func (client *GitHubClient) commitMultipleFiles(
	ctx context.Context,
	owner, repo, sourceBranch string,
	files []FileToCommit,
	commitMessage, authorName, authorEmail string,
) error {
	ref, _, err := client.ghClient.Git.GetRef(ctx, owner, repo, "refs/heads/"+sourceBranch)
	if err != nil {
		return fmt.Errorf("failed to get branch ref: %w", err)
	}

	parentCommit, _, err := client.ghClient.Git.GetCommit(ctx, owner, repo, *ref.Object.SHA)
	if err != nil {
		return fmt.Errorf("failed to get parent commit: %w", err)
	}

	treeEntries, err := client.createBlobs(ctx, owner, repo, files)
	if err != nil {
		return err
	}

	tree, _, err := client.ghClient.Git.CreateTree(ctx, owner, repo, *parentCommit.Tree.SHA, treeEntries)
	if err != nil {
		return fmt.Errorf("failed to create tree: %w", err)
	}

	commit := &github.Commit{
		Message: github.Ptr(commitMessage),
		Tree:    tree,
		Parents: []*github.Commit{{SHA: parentCommit.SHA}},
		Author: &github.CommitAuthor{
			Name:  github.Ptr(authorName),
			Email: github.Ptr(authorEmail),
			Date:  &github.Timestamp{Time: time.Now()},
		},
	}

	newCommit, _, err := client.ghClient.Git.CreateCommit(ctx, owner, repo, commit, nil)
	if err != nil {
		return fmt.Errorf("failed to create commit: %w", err)
	}

	ref.Object.SHA = newCommit.SHA
	_, _, err = client.ghClient.Git.UpdateRef(ctx, owner, repo, ref, false)
	if err != nil {
		return fmt.Errorf("failed to update branch ref: %w", err)
	}
	return nil
}

func (client *GitHubClient) createBlobs(ctx context.Context, owner, repo string, files []FileToCommit) ([]*github.TreeEntry, error) {
	var treeEntries []*github.TreeEntry
	for _, file := range files {
		var blob *github.Blob
		err := client.runWithRateLimitRetries(func() (*github.Response, error) {
			var ghResponse *github.Response
			var err error
			blob, ghResponse, err = client.ghClient.Git.CreateBlob(ctx, owner, repo, &github.Blob{
				Content:  github.Ptr(file.Content),
				Encoding: github.Ptr("utf-8"),
			})
			return ghResponse, err
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create blob for %s: %w", file.Path, err)
		}

		treeEntries = append(treeEntries, &github.TreeEntry{
			Path: github.Ptr(file.Path),
			Mode: github.Ptr(regularFileCode),
			Type: github.Ptr("blob"),
			SHA:  blob.SHA,
		})
	}

	return treeEntries, nil
}

func (client *GitHubClient) MergePullRequest(ctx context.Context, owner, repo string, prNumber int, commitMessage string) error {
	err := client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, resp, err := client.ghClient.PullRequests.Merge(ctx, owner, repo, prNumber, commitMessage, nil)
		return resp, err
	})
	return err
}

func (client *GitHubClient) executeGetRepositoryEnvironmentInfo(ctx context.Context, owner, repository, name string) (*RepositoryEnvironmentInfo, *github.Response, error) {
	environment, ghResponse, err := client.ghClient.Repositories.GetEnvironment(ctx, owner, repository, name)
	if err != nil {
		return &RepositoryEnvironmentInfo{}, ghResponse, err
	}

	if err = vcsutils.CheckResponseStatusWithBody(ghResponse.Response, http.StatusOK); err != nil {
		return &RepositoryEnvironmentInfo{}, ghResponse, err
	}

	reviewers, err := extractGitHubEnvironmentReviewers(environment)
	if err != nil {
		return &RepositoryEnvironmentInfo{}, ghResponse, err
	}

	return &RepositoryEnvironmentInfo{
			Name:      environment.GetName(),
			Url:       environment.GetURL(),
			Reviewers: reviewers,
		},
		ghResponse,
		nil
}

func (client *GitHubClient) GetModifiedFiles(ctx context.Context, owner, repository, refBefore, refAfter string) ([]string, error) {
	err := validateParametersNotBlank(map[string]string{
		"owner":      owner,
		"repository": repository,
		"refBefore":  refBefore,
		"refAfter":   refAfter,
	})
	if err != nil {
		return nil, err
	}

	var fileNamesList []string
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		var ghResponse *github.Response
		fileNamesList, ghResponse, err = client.executeGetModifiedFiles(ctx, owner, repository, refBefore, refAfter)
		return ghResponse, err
	})
	return fileNamesList, err
}

func (client *GitHubClient) executeGetModifiedFiles(ctx context.Context, owner, repository, refBefore, refAfter string) ([]string, *github.Response, error) {
	// According to the https://docs.github.com/en/rest/commits/commits?apiVersion=2022-11-28#compare-two-commits
	// the list of changed files is always returned with the first page fully,
	// so we don't need to iterate over other pages to get additional info about the files.
	// And we also do not need info about the change that is why we can limit only to a single entity.
	listOptions := &github.ListOptions{PerPage: 1}

	comparison, ghResponse, err := client.ghClient.Repositories.CompareCommits(ctx, owner, repository, refBefore, refAfter, listOptions)
	if err != nil {
		return nil, ghResponse, err
	}

	if err = vcsutils.CheckResponseStatusWithBody(ghResponse.Response, http.StatusOK); err != nil {
		return nil, ghResponse, err
	}

	fileNamesSet := datastructures.MakeSet[string]()
	for _, file := range comparison.Files {
		fileNamesSet.Add(vcsutils.DefaultIfNotNil(file.Filename))
		fileNamesSet.Add(vcsutils.DefaultIfNotNil(file.PreviousFilename))
	}

	_ = fileNamesSet.Remove("") // Make sure there are no blank filepath.
	fileNamesList := fileNamesSet.ToSlice()
	sort.Strings(fileNamesList)

	return fileNamesList, ghResponse, nil
}

// Extract code reviewers from environment
func extractGitHubEnvironmentReviewers(environment *github.Environment) ([]string, error) {
	var reviewers []string
	protectionRules := environment.ProtectionRules
	if protectionRules == nil {
		return reviewers, nil
	}
	reviewerStruct := repositoryEnvironmentReviewer{}
	for _, rule := range protectionRules {
		for _, reviewer := range rule.Reviewers {
			if err := mapstructure.Decode(reviewer.Reviewer, &reviewerStruct); err != nil {
				return []string{}, err
			}
			reviewers = append(reviewers, reviewerStruct.Login)
		}
	}
	return reviewers, nil
}

func createGitHubHook(token, payloadURL string, webhookEvents ...vcsutils.WebhookEvent) *github.Hook {
	contentType := "json"
	return &github.Hook{
		Events: getGitHubWebhookEvents(webhookEvents...),
		Config: &github.HookConfig{
			ContentType: &contentType,
			URL:         &payloadURL,
			Secret:      &token,
		},
	}
}

// Get varargs of webhook events and return a slice of GitHub webhook events
func getGitHubWebhookEvents(webhookEvents ...vcsutils.WebhookEvent) []string {
	events := datastructures.MakeSet[string]()
	for _, event := range webhookEvents {
		switch event {
		case vcsutils.PrOpened, vcsutils.PrEdited, vcsutils.PrMerged, vcsutils.PrRejected:
			events.Add("pull_request")
		case vcsutils.Push, vcsutils.TagPushed, vcsutils.TagRemoved:
			events.Add("push")
		}
	}
	return events.ToSlice()
}

func getGitHubRepositoryVisibility(repo *github.Repository) RepositoryVisibility {
	switch *repo.Visibility {
	case "public":
		return Public
	case "internal":
		return Internal
	default:
		return Private
	}
}

func getGitHubCommitState(commitState CommitStatus) string {
	switch commitState {
	case Pass:
		return "success"
	case Fail:
		return "failure"
	case Error:
		return "error"
	case InProgress:
		return "pending"
	}
	return ""
}

func mapGitHubCommitToCommitInfo(commit *github.RepositoryCommit) CommitInfo {
	parents := make([]string, len(commit.Parents))
	for i, c := range commit.Parents {
		parents[i] = c.GetSHA()
	}
	details := commit.GetCommit()
	return CommitInfo{
		Hash:          commit.GetSHA(),
		AuthorName:    details.GetAuthor().GetName(),
		CommitterName: details.GetCommitter().GetName(),
		Url:           commit.GetURL(),
		Timestamp:     details.GetCommitter().GetDate().UTC().Unix(),
		Message:       details.GetMessage(),
		ParentHashes:  parents,
		AuthorEmail:   details.GetAuthor().GetEmail(),
	}
}

func mapGitHubIssuesCommentToCommentInfoList(commentsList []*github.IssueComment) (res []CommentInfo, err error) {
	for _, comment := range commentsList {
		res = append(res, CommentInfo{
			ID:      comment.GetID(),
			Content: comment.GetBody(),
			Created: comment.GetCreatedAt().Time,
		})
	}
	return
}

func mapGitHubPullRequestToPullRequestInfoList(pullRequestList []*github.PullRequest, withBody bool) (res []PullRequestInfo, err error) {
	var mappedPullRequest PullRequestInfo
	for _, pullRequest := range pullRequestList {
		mappedPullRequest, err = mapGitHubPullRequestToPullRequestInfo(pullRequest, withBody)
		if err != nil {
			return
		}
		res = append(res, mappedPullRequest)
	}
	return
}

func encodeScanningResult(data string) (string, error) {
	compressedScan, err := base64.EncodeGzip([]byte(data), 6)
	if err != nil {
		return "", err
	}

	return compressedScan, err
}

type repositoryEnvironmentReviewer struct {
	Login string `mapstructure:"login"`
}

func shouldRetryIfRateLimitExceeded(ghResponse *github.Response, requestError error) bool {
	if ghResponse == nil || ghResponse.Response == nil {
		return false
	}

	if !slices.Contains(rateLimitRetryStatuses, ghResponse.StatusCode) {
		return false
	}

	// In case of encountering a rate limit abuse, it's advisable to observe a considerate delay before attempting a retry.
	// This prevents immediate retries within the current sequence, allowing a respectful interval before reattempting the request.
	if requestError != nil && isRateLimitAbuseError(requestError) {
		return false
	}

	body, err := io.ReadAll(ghResponse.Body)
	if err != nil {
		return false
	}
	return strings.Contains(string(body), "rate limit")
}

func isRateLimitAbuseError(requestError error) bool {
	var abuseRateLimitError *github.AbuseRateLimitError
	var rateLimitError *github.RateLimitError
	return errors.As(requestError, &abuseRateLimitError) || errors.As(requestError, &rateLimitError)
}

func encryptSecret(publicKey *github.PublicKey, secretValue string) (string, error) {
	publicKeyBytes, err := base64Utils.StdEncoding.DecodeString(publicKey.GetKey())
	if err != nil {
		return "", err
	}

	var publicKeyDecoded [32]byte
	copy(publicKeyDecoded[:], publicKeyBytes)

	encrypted, err := box.SealAnonymous(nil, []byte(secretValue), &publicKeyDecoded, rand.Reader)
	if err != nil {
		return "", err
	}

	encryptedBase64 := base64Utils.StdEncoding.EncodeToString(encrypted)
	return encryptedBase64, nil
}

func (client *GitHubClient) ListAppRepositories(ctx context.Context) ([]AppRepositoryInfo, error) {
	var results []AppRepositoryInfo

	var allRepositories []*github.Repository
	for nextPage := 1; ; nextPage++ {
		var repositoriesInPage *github.ListRepositories
		var ghResponse *github.Response
		var err error
		err = client.runWithRateLimitRetries(func() (*github.Response, error) {
			repositoriesInPage, ghResponse, err = client.ghClient.Apps.ListRepos(ctx, &github.ListOptions{Page: nextPage})
			return ghResponse, err
		})
		if err != nil {
			return nil, err
		}
		allRepositories = append(allRepositories, repositoriesInPage.Repositories...)
		if nextPage+1 > ghResponse.LastPage {
			break
		}
	}

	for _, repo := range allRepositories {
		if repo == nil || repo.Owner == nil || repo.Owner.Login == nil || repo.Name == nil {
			continue
		}
		repoInfo := AppRepositoryInfo{
			ID:            repo.GetID(),
			Name:          vcsutils.DefaultIfNotNil(repo.Name),
			FullName:      vcsutils.DefaultIfNotNil(repo.FullName),
			Owner:         vcsutils.DefaultIfNotNil(repo.Owner.Login),
			Private:       repo.GetPrivate(),
			Description:   vcsutils.DefaultIfNotNil(repo.Description),
			URL:           vcsutils.DefaultIfNotNil(repo.HTMLURL),
			CloneURL:      vcsutils.DefaultIfNotNil(repo.CloneURL),
			SSHURL:        vcsutils.DefaultIfNotNil(repo.SSHURL),
			DefaultBranch: vcsutils.DefaultIfNotNil(repo.DefaultBranch),
		}
		results = append(results, repoInfo)
	}

	return results, nil
}
func (client *GitHubClient) UploadSnapshotToDependencyGraph(ctx context.Context, owner, repo string, snapshot *SbomSnapshot) error {
	if snapshot == nil {
		return fmt.Errorf("provided snapshot is nil")
	}

	ghSnapshot, err := convertToGitHubSnapshot(snapshot)
	if err != nil {
		return fmt.Errorf("failed to convert snapshot to GitHub format: %w", err)
	}

	var ghResponse *github.Response
	err = client.runWithRateLimitRetries(func() (*github.Response, error) {
		_, ghResponse, err = client.ghClient.DependencyGraph.CreateSnapshot(ctx, owner, repo, ghSnapshot)
		return ghResponse, err
	})

	if err != nil {
		return fmt.Errorf("failed to upload snapshot to dependency graph: %w", err)
	}

	if ghResponse == nil || ghResponse.Response == nil || ghResponse.StatusCode != http.StatusCreated {
		return fmt.Errorf("dependency submission call finished with unexpected status code: %d", ghResponse.StatusCode)
	}

	client.logger.Info(vcsutils.SuccessfulSnapshotUpload, ghResponse.StatusCode)
	return nil
}

func convertToGitHubSnapshot(snapshot *SbomSnapshot) (*github.DependencyGraphSnapshot, error) {
	ghSnapshot := &github.DependencyGraphSnapshot{
		Version: snapshot.Version,
		Sha:     &snapshot.Sha,
		Ref:     &snapshot.Ref,
		Scanned: &github.Timestamp{Time: snapshot.Scanned}, // Use current time if not provided
	}

	if snapshot.Job == nil {
		return nil, fmt.Errorf("job information is required in the snapshot")
	}
	ghSnapshot.Job = &github.DependencyGraphSnapshotJob{
		Correlator: &snapshot.Job.Correlator,
		ID:         &snapshot.Job.ID,
	}

	if snapshot.Detector == nil {
		return nil, fmt.Errorf("detector information is required in the snapshot")
	}
	ghSnapshot.Detector = &github.DependencyGraphSnapshotDetector{
		Name:    &snapshot.Detector.Name,
		Version: &snapshot.Detector.Version,
		URL:     &snapshot.Detector.Url,
	}

	if len(snapshot.Manifests) == 0 {
		return nil, fmt.Errorf("at least one manifest is required in the snapshot")
	}
	ghSnapshot.Manifests = make(map[string]*github.DependencyGraphSnapshotManifest)
	for manifestName, manifest := range snapshot.Manifests {
		ghManifest := &github.DependencyGraphSnapshotManifest{
			Name: &manifest.Name,
		}

		if manifest.File == nil {
			return nil, fmt.Errorf("manifest '%s' is missing file information", manifestName)
		}
		ghManifest.File = &github.DependencyGraphSnapshotManifestFile{SourceLocation: &manifest.File.SourceLocation}

		if len(manifest.Resolved) == 0 {
			return nil, fmt.Errorf("manifest '%s' must have at least one resolved dependency", manifestName)
		}
		ghManifest.Resolved = make(map[string]*github.DependencyGraphSnapshotResolvedDependency)
		for depName, dep := range manifest.Resolved {
			ghDep := &github.DependencyGraphSnapshotResolvedDependency{
				PackageURL:   &dep.PackageURL,
				Dependencies: dep.Dependencies,
				Relationship: &dep.Relationship,
			}
			ghManifest.Resolved[depName] = ghDep
		}

		ghSnapshot.Manifests[manifestName] = ghManifest
	}
	return ghSnapshot, nil
}
