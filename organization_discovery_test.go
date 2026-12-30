package githosts

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/hashicorp/go-retryablehttp"
	"github.com/stretchr/testify/require"
)

// Serve requests locally, including Azure DevOps calls with a fixed API host.
type discoveryTransport struct{ http.Handler }

func (tr discoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}

	rec := httptest.NewRecorder()
	tr.ServeHTTP(rec, req)
	res := rec.Result()
	res.Request = req

	return res, nil
}

func discoveryClient(handler http.Handler) *retryablehttp.Client {
	client := testHTTPClient()
	client.HTTPClient.Transport = discoveryTransport{handler}

	return client
}

func TestGitHubOrgPages(t *testing.T) {
	var queries []string
	client := discoveryClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		queries = append(queries, req.Query)
		var resp githubQueryOrgsResponse
		page := &resp.Data.Viewer.Organizations
		switch len(queries) {
		case 1:
			for i := range 100 {
				var edge orgsEdge
				edge.Node.Login = fmt.Sprintf("org-%d", i)
				page.Edges = append(page.Edges, edge)
			}
			page.PageInfo.HasNextPage = true
			page.PageInfo.EndCursor = "next+/="
		case 2:
			page.Edges = make([]orgsEdge, 1)
			page.Edges[0].Node.Login = "last-org"
		default:
			t.Fatal("unexpected additional page")
		}
		writeJSON(w, resp)
	}))
	host, err := NewGitHubHost(NewGitHubHostInput{HTTPClient: client, Token: ghFixtureAuth})
	require.NoError(t, err)
	host.apiStats = newGitHubAPIStats()
	orgs, err := host.describeGithubUserOrganizations(t.Context())
	require.NoError(t, err)
	require.Len(t, orgs, 101)
	require.Equal(t, "last-org", orgs[100].Login)
	require.Len(t, queries, 2)
	require.Contains(t, queries[0], "pageInfo { endCursor hasNextPage }")
	require.NotContains(t, queries[0], "after:")
	require.Contains(t, queries[1], `after: "next+/="`)
	require.Len(t, host.apiStats.passes, 1)
	require.Equal(t, 101, host.apiStats.passes[0].Items)
	require.Equal(t, 2, host.apiStats.totalRequests())
}

func TestGitHubOrgPagesRejectIncompleteDiscovery(t *testing.T) {
	for _, tc := range []struct{ name, next string }{
		{"error", `{"errors":[{"type":"FORBIDDEN","message":"denied"}]}`},
		{"missing cursor", `{"data":{"viewer":{"organizations":{"edges":[],"pageInfo":{"hasNextPage":true}}}}}`},
		{"repeated cursor", `{"data":{"viewer":{"organizations":{"edges":[],"pageInfo":{"hasNextPage":true,"endCursor":"abc"}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := discoveryClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				require.LessOrEqual(t, calls, 2)
				if calls == 1 {
					writeRaw(w, `{"data":{"viewer":{"organizations":{"edges":[{"node":{"login":"one"}}],"pageInfo":{"hasNextPage":true,"endCursor":"abc"}}}}}`)
					return
				}
				writeRaw(w, tc.next)
			}))
			host, err := NewGitHubHost(NewGitHubHostInput{HTTPClient: client, Token: ghFixtureAuth})
			require.NoError(t, err)
			orgs, err := host.describeGithubUserOrganizations(t.Context())
			require.Error(t, err)
			require.Empty(t, orgs)
			require.Equal(t, 2, calls)
		})
	}
}

func TestGitHubWildcardRefresh(t *testing.T) {
	configured := []string{"*", "explicit"}
	host, err := NewGitHubHost(NewGitHubHostInput{Orgs: configured, Token: ghFixtureAuth, SkipUserRepos: true})
	require.NoError(t, err)
	for _, member := range []string{"former", "current"} {
		var queries []string
		repos := ghMockRepos{"explicit": {"x"}, member: {"y"}}
		host.HttpClient = discoveryClient(ghMockHandler(t, repos, []string{member, "explicit"}, &queries))
		result, err := host.describeRepos()
		require.NoError(t, err)
		require.Equal(t, []string{"*", "explicit"}, configured)
		require.Equal(t, configured, host.Orgs)
		require.Equal(t, []string{"explicit/x", member + "/y"}, repoPaths(result.Repos))
		require.Len(t, queries, 3)
	}
}

func TestAzureDevOpsConfiguredBackups(t *testing.T) {
	t.Setenv(azureDevOpsEnvVarWorkerDelay, "0")
	t.Setenv(azureDevOpsEnvVarMaxConcurrent, "2")
	t.Setenv("BUNDLE_PASSPHRASE", "")
	t.Setenv("BUNDLE_PASSPHRASE_FILE", "")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	root := t.TempDir()
	for _, org := range []string{"one", "two"} {
		source := filepath.Join(root, org, "project", "_git", "demo")
		require.NoError(t, os.MkdirAll(source, 0o700))
		setupTestRepo(t, source)
	}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+root+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://dev.azure.com/")

	var visits []string
	mux := http.NewServeMux()
	mux.HandleFunc("/{org}/_apis/projects", func(w http.ResponseWriter, r *http.Request) {
		org := r.PathValue("org")
		visits = append(visits, org)
		switch org {
		case "empty":
			writeRaw(w, `{"value":[]}`)
		case "denied":
			w.WriteHeader(http.StatusForbidden)
		default:
			writeRaw(w, `{"value":[{"id":"p","name":"project"}]}`)
		}
	})
	mux.HandleFunc("/{org}/p/_apis/git/repositories", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, `{"value":[{"name":"demo","webUrl":"https://dev.azure.com/`+r.PathValue("org")+`/project/_git/demo"}]}`)
	})
	host, err := NewAzureDevOpsHost(NewAzureDevOpsHostInput{
		HTTPClient: discoveryClient(mux), UserName: "test-user", PAT: azureDevOpsTestPAT,
		Orgs: []string{"one", "empty", "two", "ONE"}, BackupDir: t.TempDir(),
	})
	require.NoError(t, err)
	repos, err := host.ListOwnRepos(t.Context())
	require.NoError(t, err)
	require.Len(t, repos, 2)
	require.Equal(t, []string{"one", "empty", "two"}, visits)
	visits = nil
	result := host.Backup()
	require.NoError(t, result.Error)
	require.Equal(t, []string{"one", "empty", "two"}, visits)
	require.Len(t, result.BackupResults, 2)
	var paths []string
	for _, res := range result.BackupResults {
		require.NoError(t, res.Error)
		paths = append(paths, res.Repo)
		bundles, err := filepath.Glob(filepath.Join(host.BackupDir, azureDevOpsDomain, res.Repo, "*.bundle"))
		require.NoError(t, err)
		require.Len(t, bundles, 1)
	}
	require.ElementsMatch(t, []string{"one/project/demo", "two/project/demo"}, paths)

	host.Orgs = []string{"one", "denied"}
	result = host.Backup()
	require.ErrorContains(t, result.Error, "denied")
	require.ErrorContains(t, result.Error, "403")
	require.Empty(t, result.BackupResults)
}
