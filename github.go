package githosts

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	"gitlab.com/tozd/go/errors"
)

const (
	gitHubCallSize             = 100
	githubEnvVarCallSize       = "GITHUB_CALL_SIZE"
	githubEnvVarWorkerDelay    = "GITHUB_WORKER_DELAY"
	githubEnvVarRequestTimeout = "GITHUB_REQUEST_TIMEOUT"
	gitHubDomain               = "github.com"
	gitHubProviderName         = "GitHub"
	githubDefaultWorkerDelay   = 500
	// defaultGitHubRequestTimeout bounds a whole GraphQL operation, including
	// retries. It must exceed the per-attempt HTTP timeout (backupTimeout, the
	// retryablehttp client's http.Client.Timeout) plus the retry backoff,
	// otherwise the context deadline cuts the operation short before
	// retryablehttp can honour GitHub's secondary-rate-limit Retry-After values
	// (commonly 60s). It is therefore derived as one full-length attempt plus
	// defaultRetryMax backoff waits of defaultRetryWait seconds each. Override
	// with GITHUB_REQUEST_TIMEOUT (seconds).
	defaultGitHubRequestTimeout = backupTimeout + (defaultRetryWait*defaultRetryMax)*time.Second

	githubEnvVarRateLimitMaxWait = "GITHUB_RATE_LIMIT_MAX_WAIT"
	// defaultGitHubRateLimitMaxWait caps how long a run will pause for GitHub's
	// *primary* (hourly quota) rate limit to reset before giving up. Unlike the
	// secondary limit this is not solved by retry/backoff — the quota only
	// refills at the time reported by X-RateLimit-Reset. GitHub's primary limit
	// resets on a rolling hour, so an hour covers the worst case. Override with
	// GITHUB_RATE_LIMIT_MAX_WAIT (seconds); 0 disables waiting (fail fast).
	defaultGitHubRateLimitMaxWait = time.Hour
	// rateLimitResetBuffer is added to the computed wait so the run resumes just
	// after the quota refills rather than racing the reset boundary.
	rateLimitResetBuffer = 2 * time.Second
	// rateLimitFallbackWait is used when a primary rate limit is detected but no
	// reset time is advertised in the response headers.
	rateLimitFallbackWait = 60 * time.Second
	// githubRateLimitMaxRetries bounds the primary-rate-limit wait/retry cycles.
	githubRateLimitMaxRetries = 2

	// githubEnvVarLogAPIUsage enables logging of GitHub GraphQL API usage:
	// the rate-limit headers returned by each call, and a per-run summary of
	// how many requests each discovery pass issued and how many items it
	// returned. Purely diagnostic - it changes no behaviour. Accepts any value
	// strconv.ParseBool understands; when unset, GITHOSTS_LOG=debug also
	// enables it.
	githubEnvVarLogAPIUsage = "GITHUB_LOG_API_USAGE"

	// githubEnvVarMaxConcurrent overrides how many repositories are backed up
	// at once. Each worker holds a clone and its bundle in flight, so this is
	// the primary lever on peak memory - the default of
	// defaultMaxConcurrentGitHub suits a machine with memory to spare, not a
	// small or contended container. Override with GITHUB_MAX_CONCURRENT.
	githubEnvVarMaxConcurrent = "GITHUB_MAX_CONCURRENT"
)

type NewGitHubHostInput struct {
	HTTPClient           *retryablehttp.Client
	Caller               string
	APIURL               string
	DiffRemoteMethod     string
	BackupDir            string
	Token                string
	LimitUserOwned       bool
	SkipUserRepos        bool
	Orgs                 []string
	BackupsToRetain      int
	LogLevel             int
	BackupLFS            bool
	EncryptionPassphrase string
}

func (gh *GitHubHost) getAPIURL() string {
	return gh.APIURL
}

func NewGitHubHost(input NewGitHubHostInput) (*GitHubHost, error) { //nolint:dupl // similar pattern across providers is intentional
	setLoggerPrefix(input.Caller)

	apiURL := githubAPIURL
	if input.APIURL != "" {
		apiURL = input.APIURL
	}

	diffRemoteMethod, err := getDiffRemoteMethod(input.DiffRemoteMethod)
	if err != nil {
		return nil, err
	}

	if diffRemoteMethod == "" {
		logger.Print(msgUsingDefaultDiffRemoteMethod + ": " + defaultRemoteMethod)
		diffRemoteMethod = defaultRemoteMethod
	} else {
		logger.Print(msgUsingDiffRemoteMethod + ": " + diffRemoteMethod)
	}

	httpClient := input.HTTPClient
	if httpClient == nil {
		httpClient = getHTTPClient()
	}

	return &GitHubHost{
		Caller:               input.Caller,
		HttpClient:           httpClient,
		Provider:             gitHubProviderName,
		APIURL:               apiURL,
		DiffRemoteMethod:     diffRemoteMethod,
		BackupDir:            input.BackupDir,
		SkipUserRepos:        input.SkipUserRepos,
		LimitUserOwned:       input.LimitUserOwned,
		BackupsToRetain:      input.BackupsToRetain,
		Token:                input.Token,
		Orgs:                 input.Orgs,
		LogLevel:             input.LogLevel,
		BackupLFS:            input.BackupLFS,
		EncryptionPassphrase: input.EncryptionPassphrase,
	}, nil
}

type GitHubHost struct {
	Caller               string
	HttpClient           *retryablehttp.Client
	Provider             string
	APIURL               string
	DiffRemoteMethod     string
	BackupDir            string
	SkipUserRepos        bool
	LimitUserOwned       bool
	BackupsToRetain      int
	Token                string
	Orgs                 []string
	LogLevel             int
	BackupLFS            bool
	EncryptionPassphrase string
	// apiStats accumulates GraphQL usage for the current discovery run. It is
	// (re)created at the start of each describeRepos call and is nil until
	// then; every method on it tolerates a nil receiver.
	apiStats *githubAPIStats
}

// githubRepoNodeFields is the selection set requested for every repository
// node, and must stay in step with edge.
const githubRepoNodeFields = "name nameWithOwner url sshUrl isFork isArchived isEmpty isPrivate diskUsage owner { login }"

type edge struct {
	Node struct {
		Name          string
		NameWithOwner string
		URL           string `json:"Url"`
		SSHURL        string `json:"sshUrl"`
		IsFork        bool   `json:"isFork"`
		IsArchived    bool   `json:"isArchived"`
		IsEmpty       bool   `json:"isEmpty"`
		IsPrivate     bool   `json:"isPrivate"`
		// DiskUsage is in kilobytes, and null when GitHub does not know it.
		DiskUsage int64 `json:"diskUsage"`
		Owner     struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	Cursor string
}

// githubRepoOwner is a repository owner - a user or an organization - and one
// page of its repositories.
type githubRepoOwner struct {
	Repositories struct {
		Edges    []edge
		PageInfo struct {
			EndCursor   string
			HasNextPage bool
		}
	}
}

type githubQueryNamesResponse struct {
	Data struct {
		Viewer struct {
			Repositories struct {
				Edges    []edge
				PageInfo struct {
					EndCursor   string
					HasNextPage bool
				}
			}
		}
	} `json:"data"`
	Errors []struct {
		Type string
	} `json:"errors"`
}

type githubQueryOrgsResponse struct {
	Data struct {
		Viewer struct {
			Organizations struct {
				Edges    []orgsEdge
				PageInfo struct {
					EndCursor   string
					HasNextPage bool
				}
			}
		}
	}
	Errors []struct {
		Type    string
		Path    []string
		Message string
	}
}
type orgsEdge struct {
	Node struct {
		Login string
	}
	Cursor string
}

// githubQueryOrgResponse is the response to a repositories query against a
// named owner. Only the field matching the owner kind queried is populated.
type githubQueryOrgResponse struct {
	Data struct {
		Organization githubRepoOwner
		User         githubRepoOwner
	}
	Errors []struct {
		Type    string
		Path    []string
		Message string
	}
}

type graphQLRequest struct {
	Query     string `json:"query"`
	Variables string `json:"variables"`
}

// githubRequestTimeout returns the per-request timeout for GitHub GraphQL
// calls, honouring the GITHUB_REQUEST_TIMEOUT env var (in seconds) and
// falling back to defaultGitHubRequestTimeout. Non-positive or unparsable
// values are ignored so a misconfiguration cannot disable the timeout.
func githubRequestTimeout() time.Duration {
	if v := os.Getenv(githubEnvVarRequestTimeout); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}

	return defaultGitHubRequestTimeout
}

// makeGithubRequest performs a GraphQL request, transparently handling GitHub's
// *primary* (hourly quota) rate limit. That limit is returned as a GraphQL error
// in an otherwise-successful HTTP 200 response, so retryablehttp's backoff never
// sees it; the quota only refills at X-RateLimit-Reset. When hit, the run pauses
// until the reset (bounded by GITHUB_RATE_LIMIT_MAX_WAIT) and retries, otherwise
// it returns a clear, actionable error.
func (gh *GitHubHost) makeGithubRequest(ctx context.Context, payload string) (string, errors.E) {
	for attempt := 0; ; attempt++ {
		bodyStr, header, err := gh.doGithubRequest(ctx, payload)
		if err != nil {
			return "", err
		}

		if !isGitHubPrimaryRateLimited(bodyStr) {
			return bodyStr, nil
		}

		wait, resetAt := gitHubRateLimitWait(header)
		maxWait := gitHubRateLimitMaxWait()

		if attempt >= githubRateLimitMaxRetries || maxWait <= 0 || wait > maxWait {
			return "", errors.Errorf(
				"GitHub primary rate limit exceeded; quota resets at %s (in %s). "+
					"Set %s (seconds, >= wait) to pause and retry, or reduce API usage.",
				resetAt.UTC().Format(time.RFC3339), wait.Round(time.Second), githubEnvVarRateLimitMaxWait)
		}

		if wait < 0 {
			wait = 0
		}

		logger.Printf("GitHub primary rate limit hit; sleeping %s until quota resets at %s",
			wait.Round(time.Second), resetAt.UTC().Format(time.RFC3339))

		select {
		case <-ctx.Done():
			return "", errors.WithStack(ctx.Err())
		case <-time.After(wait + rateLimitResetBuffer):
		}
	}
}

func (gh *GitHubHost) doGithubRequest(parent context.Context, payload string) (string, http.Header, errors.E) {
	contentReader := bytes.NewReader([]byte(payload))

	ctx, cancel := context.WithTimeout(parent, githubRequestTimeout())
	defer cancel()

	req, newReqErr := retryablehttp.NewRequestWithContext(ctx, http.MethodPost, gh.APIURL, contentReader)
	if newReqErr != nil {
		logger.Println(newReqErr)

		return "", nil, errors.Wrap(newReqErr, "failed to create request")
	}

	req.Header.Set(HeaderAuthorization, AuthPrefixBearer+gh.Token)
	req.Header.Set(HeaderContentType, contentTypeApplicationJSON)
	req.Header.Set(HeaderAccept, contentTypeApplicationJSON)

	resp, reqErr := gh.HttpClient.Do(req)
	if reqErr != nil {
		logger.Print(reqErr)

		return "", nil, errors.Wrap(reqErr, "failed to make request")
	}

	defer resp.Body.Close()

	bodyB, err := io.ReadAll(resp.Body)
	if err != nil {
		logger.Print(err)

		return "", nil, errors.Wrap(err, "failed to read response body")
	}

	gh.apiStats.recordRequest()
	logGitHubRateLimitHeaders(resp)

	bodyStr := string(bytes.ReplaceAll(bodyB, []byte("\r"), []byte("\r\n")))

	// check response for errors
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		if strings.Contains(bodyStr, "Personal access tokens with fine grained access do not support the GraphQL API") {
			logger.Println("GitHub authorisation with fine grained PAT (Personal Access OAuthToken) failed as their GraphQL endpoint currently only supports classic PATs: https://github.blog/2022-10-18-introducing-fine-grained-personal-access-tokens-for-github/#coming-next")

			return "", nil, errors.New("GitHub authorisation with fine grained PAT (Personal Access OAuthToken) failed as their GraphQL endpoint currently only supports classic PATs: https://github.blog/2022-10-18-introducing-fine-grained-personal-access-tokens-for-github/#coming-next")
		}

		return "", nil, errors.New("GitHub authorisation failed (HTTP 401)")
	case http.StatusOK:
		// authorisation successful
	default:
		return "", nil, errors.Errorf("GitHub request failed (HTTP %d)", resp.StatusCode)
	}

	return bodyStr, resp.Header.Clone(), nil
}

// isGitHubPrimaryRateLimited reports whether a GraphQL response body carries a
// primary rate-limit error (returned with HTTP 200). GitHub uses the error type
// RATE_LIMITED; older/edge responses use RATE_LIMIT, so match the prefix and
// fall back to the message text.
func isGitHubPrimaryRateLimited(body string) bool {
	var parsed struct {
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}

	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		return false
	}

	for _, e := range parsed.Errors {
		if strings.HasPrefix(strings.ToUpper(e.Type), "RATE_LIMIT") ||
			strings.Contains(strings.ToLower(e.Message), "rate limit") {
			return true
		}
	}

	return false
}

// gitHubRateLimitWait returns how long to wait for the primary quota to reset,
// preferring X-Ratelimit-Reset (unix seconds) then Retry-After (seconds), and
// the reset time. When neither header is present it falls back to a short wait.
func gitHubRateLimitWait(header http.Header) (time.Duration, time.Time) {
	if header == nil {
		return rateLimitFallbackWait, time.Now().Add(rateLimitFallbackWait)
	}

	if v := header.Get("X-Ratelimit-Reset"); v != "" {
		if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
			resetAt := time.Unix(secs, 0)

			return time.Until(resetAt), resetAt
		}
	}

	if v := header.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil {
			return time.Duration(secs) * time.Second, time.Now().Add(time.Duration(secs) * time.Second)
		}
	}

	return rateLimitFallbackWait, time.Now().Add(rateLimitFallbackWait)
}

// gitHubRateLimitMaxWait is the configurable ceiling on primary-rate-limit
// waiting. GITHUB_RATE_LIMIT_MAX_WAIT is in seconds; 0 disables waiting.
func gitHubRateLimitMaxWait() time.Duration {
	if v := os.Getenv(githubEnvVarRateLimitMaxWait); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second
		}
	}

	return defaultGitHubRateLimitMaxWait
}

// githubMaxConcurrent returns how many repositories to back up concurrently,
// honouring GITHUB_MAX_CONCURRENT and falling back to
// defaultMaxConcurrentGitHub. Non-positive or unparsable values are ignored so
// a misconfiguration cannot stall the backup with zero workers.
func githubMaxConcurrent() int {
	return maxConcurrentFromEnv(githubEnvVarMaxConcurrent, defaultMaxConcurrentGitHub)
}

// userReposQuery builds the GraphQL query for the authenticated user's owned
// repositories. A non-empty after requests the page following that cursor, and
// owner affiliations are applied when LimitUserOwned is set. The raw query is
// wrapped into a JSON request body by createGithubRequestPayload.
func (gh *GitHubHost) userReposQuery(first int, after string) string {
	args := "first:" + strconv.Itoa(first)
	if after != "" {
		args += " after:\"" + after + "\""
	}

	if gh.LimitUserOwned {
		args += " affiliations: OWNER ownerAffiliations: OWNER"
	}

	return "query { viewer { repositories(" + args + ") { edges { node { " + githubRepoNodeFields + " } cursor } pageInfo { endCursor hasNextPage } } } }"
}

// describeGithubUserRepos returns a list of repositories owned by authenticated user.
func (gh *GitHubHost) describeGithubUserRepos(ctx context.Context) ([]repository, errors.E) {
	logger.Println("listing GitHub user's owned repositories")

	gh.apiStats.startPass("user repos", "repos")

	gcs := gitHubCallSize

	envCallSize := os.Getenv(githubEnvVarCallSize)
	if envCallSize != "" {
		if callSize, err := strconv.Atoi(envCallSize); err == nil {
			gcs = callSize
		}
	}

	var repos []repository

	endCursor := ""

	for {
		payload, pErr := createGithubRequestPayload(gh.userReposQuery(gcs, endCursor))
		if pErr != nil {
			return nil, errors.Wrap(pErr, "failed to create request payload")
		}

		bodyStr, err := gh.makeGithubRequest(ctx, payload)
		if err != nil {
			return nil, errors.WithMessage(err, "failed to list GitHub user repositories")
		}

		var respObj githubQueryNamesResponse
		if uErr := json.Unmarshal([]byte(bodyStr), &respObj); uErr != nil {
			logger.Print(uErr)

			return nil, errors.Wrap(uErr, "failed to unmarshal response")
		}

		if len(respObj.Errors) > 0 {
			if kind := respObj.Errors[0].Type; kind != "" {
				return nil, errors.Errorf("GitHub viewer repositories query failed: %s", kind)
			}

			return nil, errors.New("GitHub viewer repositories query failed")
		}

		if respObj.Data.Viewer.Repositories.Edges == nil {
			return nil, errors.New("GitHub response missing viewer repositories")
		}

		repos = append(repos, githubEdgesToRepos(respObj.Data.Viewer.Repositories.Edges)...)

		gh.apiStats.recordItems(len(respObj.Data.Viewer.Repositories.Edges))

		if !respObj.Data.Viewer.Repositories.PageInfo.HasNextPage {
			break
		}

		endCursor = respObj.Data.Viewer.Repositories.PageInfo.EndCursor
	}

	return repos, nil
}

func (gh *GitHubHost) describeGithubUserOrganizations(ctx context.Context) ([]githubOrganization, errors.E) {
	logger.Println("listing GitHub user's organizations")
	gh.apiStats.startPass("orgs list", "orgs")

	var orgs []githubOrganization

	after := ""
	seen := make(map[string]bool)

	for {
		args := "first:" + strconv.Itoa(gitHubCallSize)
		if after != "" {
			args += " after: " + strconv.Quote(after)
		}

		payload, pErr := createGithubRequestPayload("{ viewer { organizations(" + args +
			") { edges { node { login } } pageInfo { endCursor hasNextPage } } } }")
		if pErr != nil {
			return nil, errors.Wrap(pErr, "failed to create request payload")
		}

		body, err := gh.makeGithubRequest(ctx, payload)
		if err != nil {
			return nil, errors.WithMessage(err, "failed to list GitHub organizations")
		}

		var resp githubQueryOrgsResponse
		if uErr := json.Unmarshal([]byte(body), &resp); uErr != nil {
			return nil, errors.Wrap(uErr, "failed to decode GitHub organizations")
		}

		if len(resp.Errors) > 0 {
			return nil, errors.New("failed to retrieve GitHub organizations")
		}

		page := resp.Data.Viewer.Organizations
		if page.Edges == nil {
			return nil, errors.New("GitHub response missing viewer organizations")
		}

		for _, edge := range page.Edges {
			orgs = append(orgs, githubOrganization{Login: edge.Node.Login})
		}

		gh.apiStats.recordItems(len(page.Edges))

		if !page.PageInfo.HasNextPage {
			return orgs, nil
		}

		after = page.PageInfo.EndCursor
		if after == "" || seen[after] {
			return nil, errors.New("GitHub organizations page has a missing or repeated cursor")
		}

		seen[after] = true
	}
}

// githubOrganization identifies an organization by its login - the immutable
// handle in its URL - which is what organization(login:) resolves. The display
// name is deliberately not carried here: it is not a valid lookup key.
type githubOrganization struct {
	Login string `json:"login"`
}

func createGithubRequestPayload(body string) (string, errors.E) {
	gqlMarshalled, err := json.Marshal(graphQLRequest{Query: body})
	if err != nil {
		logger.Print(err)

		return "", errors.Wrap(err, "failed to marshal request")
	}

	return string(gqlMarshalled), nil
}

// githubEdgesToRepos converts a page of GraphQL repository edges.
func githubEdgesToRepos(edges []edge) []repository {
	repos := make([]repository, 0, len(edges))

	for _, repo := range edges {
		repos = append(repos, repository{
			Name:              repo.Node.Name,
			Owner:             repo.Node.Owner.Login,
			SSHUrl:            repo.Node.SSHURL,
			HTTPSUrl:          repo.Node.URL,
			PathWithNameSpace: repo.Node.NameWithOwner,
			Domain:            gitHubDomain,
			IsFork:            repo.Node.IsFork,
			IsArchived:        repo.Node.IsArchived,
			IsEmpty:           repo.Node.IsEmpty,
			IsPrivate:         repo.Node.IsPrivate,
			SizeKB:            repo.Node.DiskUsage,
		})
	}

	return repos
}

// GitHub GraphQL root fields that resolve a repository owner by login.
const (
	githubOwnerOrganization = "organization"
	githubOwnerUser         = "user"
)

func (gh *GitHubHost) describeGithubOrgRepos(ctx context.Context, orgName string) ([]repository, errors.E) {
	return gh.describeGithubOwnerRepos(ctx, githubOwnerOrganization, orgName)
}

// describeGithubOwnerRepos lists the repositories of the user or organization
// with the given login; kind is githubOwnerUser or githubOwnerOrganization.
// A user's repositories are limited to those it owns, so that repositories it
// merely collaborates on are not attributed to it.
func (gh *GitHubHost) describeGithubOwnerRepos(ctx context.Context, kind, login string) ([]repository, errors.E) {
	logger.Printf("listing GitHub %s %s's repositories", kind, login)

	passLabel := "org "
	if kind == githubOwnerUser {
		passLabel = "user "
	}

	gh.apiStats.startPass(passLabel+login, "repos")

	gcs := gitHubCallSize

	envCallSize := os.Getenv(githubEnvVarCallSize)
	if envCallSize != "" {
		if callSize, err := strconv.Atoi(envCallSize); err == nil {
			gcs = callSize
		}
	}

	baseArgs := "first:" + strconv.Itoa(gcs)
	if kind == githubOwnerUser {
		baseArgs += " ownerAffiliations: OWNER"
	}

	var repos []repository

	after := ""

	for {
		args := baseArgs
		if after != "" {
			args += " after: \"" + after + "\""
		}

		reqBody := "query { " + kind + "(login: \"" + login + "\") { repositories(" + args + ") { edges { node { " +
			githubRepoNodeFields + " } cursor } pageInfo { endCursor hasNextPage }}}}"

		payload, err := createGithubRequestPayload(reqBody)
		if err != nil {
			logger.Print(err)

			return nil, errors.Wrap(err, "failed to create request payload")
		}

		bodyStr, err := gh.makeGithubRequest(ctx, payload)
		if err != nil {
			logger.Print(err)

			return nil, err
		}

		var respObj githubQueryOrgResponse

		if uErr := json.Unmarshal([]byte(bodyStr), &respObj); uErr != nil {
			logger.Print(uErr)

			return nil, errors.Wrap(uErr, "failed to unmarshal response")
		}

		for _, gqlErr := range respObj.Errors {
			if gqlErr.Type == "NOT_FOUND" {
				logger.Printf("%s %s not found", kind, login)

				return nil, errors.Errorf("%s %s not found", kind, login)
			}

			logger.Printf("unexpected error: type: %s message: %s", gqlErr.Type, gqlErr.Message)

			return nil, errors.Errorf("unexpected error: type: %s message: %s", gqlErr.Type, gqlErr.Message)
		}

		owner := respObj.Data.Organization
		if kind == githubOwnerUser {
			owner = respObj.Data.User
		}

		repos = append(repos, githubEdgesToRepos(owner.Repositories.Edges)...)

		gh.apiStats.recordItems(len(owner.Repositories.Edges))

		if !owner.Repositories.PageInfo.HasNextPage {
			break
		}

		after = owner.Repositories.PageInfo.EndCursor
	}

	return repos, nil
}

func (gh *GitHubHost) describeRepos() (describeReposOutput, errors.E) {
	ctx := context.Background()

	gh.apiStats = newGitHubAPIStats()

	var repos []repository

	if !gh.SkipUserRepos {
		// get authenticated user's owned repos
		var err errors.E

		repos, err = gh.describeGithubUserRepos(ctx)
		if err != nil {
			logger.Print("failed to get GitHub user repos")

			return describeReposOutput{}, err
		}
	}

	// Expand the wildcard afresh on each run without modifying the caller's slice.
	orgs := gh.Orgs
	if slices.Contains(orgs, "*") {
		orgs = remove(orgs, "*")

		memberships, err := gh.describeGithubUserOrganizations(ctx)
		if err != nil {
			return describeReposOutput{}, err
		}

		for _, org := range memberships {
			orgs = append(orgs, org.Login)
		}
	}

	for _, org := range uniqueOrganizations(orgs) {
		dRepos, err := gh.describeGithubOrgRepos(ctx, org)
		if err != nil {
			logger.Printf("failed to get GitHub organization %s repos", org)

			return describeReposOutput{}, errors.Wrapf(err, "failed to get GitHub organization %s repos", org)
		}

		repos = append(repos, dRepos...)
	}

	// remove any duplicate repos
	// this can happen if the authenticated user is a member of an org and also has their own repos
	beforeDedupe := len(repos)
	repos = removeDuplicates(repos)

	gh.apiStats.logSummary(beforeDedupe, len(repos))

	return describeReposOutput{
		Repos: repos,
	}, nil
}

func removeDuplicates(repos []repository) []repository {
	var uniqueRepos []repository

	keys := make(map[string]bool)

	for _, repo := range repos {
		if _, value := keys[repo.PathWithNameSpace]; !value {
			keys[repo.PathWithNameSpace] = true

			uniqueRepos = append(uniqueRepos, repo)
		}
	}

	return uniqueRepos
}

func gitHubWorker(config WorkerConfig, jobs <-chan repository, results chan<- RepoBackupResults) {
	genericWorker(config, jobs, results)
}

func (gh *GitHubHost) Backup() ProviderBackupResult {
	if gh.BackupDir == "" {
		logger.Print(msgBackupSkippedNoDir)

		return ProviderBackupResult{
			BackupResults: nil,
			Error:         errors.New(msgBackupDirNotSpecified),
		}
	}

	maxConcurrent := githubMaxConcurrent()

	repoDesc, err := gh.describeRepos()
	if err != nil {
		return ProviderBackupResult{
			BackupResults: nil,
			Error:         err,
		}
	}

	jobs := make(chan repository, len(repoDesc.Repos))
	results := make(chan RepoBackupResults, maxConcurrent)

	for w := 1; w <= maxConcurrent; w++ {
		go gitHubWorker(WorkerConfig{
			LogLevel:         gh.LogLevel,
			BackupDir:        gh.BackupDir,
			DiffRemoteMethod: gh.DiffRemoteMethod,
			BackupsToKeep:    gh.BackupsToRetain,
			BackupLFS:        gh.BackupLFS,
			DefaultDelay:     githubDefaultWorkerDelay,
			DelayEnvVar:      githubEnvVarWorkerDelay,
			Secrets:          []string{gh.Token},
			SetupRepo: func(repo *repository) {
				repo.Auth = gh.cloneAuth()
			},
			EncryptionPassphrase: gh.EncryptionPassphrase,
		}, jobs, results)

		delay := githubDefaultWorkerDelay
		if envDelay, sErr := strconv.Atoi(os.Getenv(githubEnvVarWorkerDelay)); sErr == nil {
			delay = envDelay
		}

		time.Sleep(time.Duration(delay) * time.Millisecond)
	}

	for x := range repoDesc.Repos {
		repo := repoDesc.Repos[x]
		jobs <- repo
	}

	close(jobs)

	var providerBackupResults ProviderBackupResult

	for a := 1; a <= len(repoDesc.Repos); a++ {
		res := <-results
		if res.Error != nil {
			logger.Printf("backup failed: %+v\n", res.Error)
		}

		providerBackupResults.BackupResults = append(providerBackupResults.BackupResults, res)
	}

	return providerBackupResults
}

// return normalised method.
func (gh *GitHubHost) diffRemoteMethod() string {
	if gh.DiffRemoteMethod == "" {
		logger.Printf("diff remote method not specified. defaulting to:%s", cloneMethod)
	}

	return canonicalDiffRemoteMethod(gh.DiffRemoteMethod)
}
