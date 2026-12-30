package githosts

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/hashicorp/go-retryablehttp"
	"github.com/stretchr/testify/require"
)

type responseTransport struct {
	status int
	body   io.Reader
	closed bool
}

func (r *responseTransport) Read(p []byte) (int, error) { return r.body.Read(p) }

func (r *responseTransport) Close() error {
	r.closed = true
	return nil
}

func (r *responseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}

	return &http.Response{Request: req, StatusCode: r.status, Header: make(http.Header), Body: r}, nil
}

func (r *responseTransport) client() *retryablehttp.Client {
	client := testHTTPClient()
	client.HTTPClient.Transport = r
	return client
}

func TestGitLabBackupRejectsInvalidUser(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   io.Reader
		want   string
	}{
		{"unauthorized", 401, strings.NewReader(`{"message":"rejected token"}`), "HTTP 401"},
		{"forbidden", 403, strings.NewReader("forbidden"), "HTTP 403"},
		{"missing identity", 200, strings.NewReader(`{}`), "authentication failed"},
		{"read failure", 200, iotest.ErrReader(io.ErrUnexpectedEOF), "unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &responseTransport{status: tc.status, body: tc.body}
			host, err := NewGitLabHost(NewGitLabHostInput{
				Token: "test-token", BackupDir: t.TempDir(), HTTPClient: resp.client(),
			})
			require.NoError(t, err)
			result := host.Backup()
			require.True(t, resp.closed)
			require.ErrorContains(t, result.Error, tc.want)
			require.Empty(t, result.BackupResults)
		})
	}
}

func TestGitHubViewerResponse(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"partial data", `{"errors":[{"type":"FORBIDDEN","message":"denied"}],"data":{"viewer":{"repositories":{"edges":[]}}}}`, "FORBIDDEN"},
		{"untyped error", `{"errors":[{"message":"denied"}],"data":null}`, "query failed"},
		{"missing viewer", `{"data":{"viewer":null}}`, "GitHub"},
		{"empty list", `{"data":{"viewer":{"repositories":{"edges":[]}}}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &responseTransport{status: http.StatusOK, body: strings.NewReader(tc.body)}
			host, err := NewGitHubHost(NewGitHubHostInput{
				Token: "test-token", BackupDir: t.TempDir(), HTTPClient: resp.client(),
			})
			require.NoError(t, err)
			repos, err := host.ListOwnRepos(t.Context())
			require.Empty(t, repos)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGiteaUserRepoAccessDenied(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		resp := &responseTransport{status: status, body: strings.NewReader(`{"message":"denied"}`)}
		host, err := NewGiteaHost(NewGiteaHostInput{
			APIURL: "https://example.invalid", Token: "test-token", HTTPClient: resp.client(),
		})
		require.NoError(t, err)
		_, err = host.getAllUserRepos("user")
		require.ErrorContains(t, err, "HTTP")
	}
}

func TestAzureRepositoryResponse(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{203, "<html>sign in</html>", "HTTP 203"},
		{401, `{"message":"denied"}`, "HTTP 401"},
		{403, "denied", "HTTP 403"},
		{200, `{"message":"denied"}`, "value"},
		{200, `{"value":[]}`, ""},
	} {
		resp := &responseTransport{status: tc.status, body: strings.NewReader(tc.body)}
		repos, err := ListAllRepositories(resp.client(), "test-token", "project", "org")
		require.Empty(t, repos)
		if tc.want != "" {
			require.ErrorContains(t, err, tc.want)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestBitbucketBackupDrainsResultsAfterFailure(t *testing.T) {
	// A single worker fills the result buffer if the caller returns on the first failure.
	t.Setenv(bitbucketEnvVarMaxConcurrent, "1")
	t.Setenv(bitbucketEnvVarWorkerDelay, "0")
	t.Setenv("BUNDLE_PASSPHRASE", "")
	t.Setenv("BUNDLE_PASSPHRASE_FILE", "")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	root := t.TempDir()
	source := filepath.Join(root, "org", "good.git")
	require.NoError(t, os.MkdirAll(source, 0o700))
	setupTestRepo(t, source)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+root+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://bitbucket.org/")

	resp := &responseTransport{status: http.StatusOK, body: strings.NewReader(`{"values":[
		{"scm":"git","name":"missing","full_name":"org/missing"},
		{"scm":"git","name":"another","full_name":"org/another"},
		{"scm":"git","name":"good","full_name":"org/good"}
	]}`)}
	host, err := NewBitBucketHost(NewBitBucketHostInput{
		AuthType: AuthTypeBitbucketAPIToken, Email: "test@example.com", APIToken: "test-token",
		HTTPClient: resp.client(), BackupDir: t.TempDir(), Workspaces: []string{"org"},
	})
	require.NoError(t, err)
	result := host.Backup()
	require.Error(t, result.Error)
	require.Len(t, result.BackupResults, 3)
	for i, name := range []string{"org/missing", "org/another", "org/good"} {
		repo := result.BackupResults[i]
		require.Equal(t, name, repo.Repo)
		if name == "org/good" {
			require.NoError(t, repo.Error)
			require.Equal(t, statusOk, repo.Status)
		} else {
			require.Error(t, repo.Error)
			require.Equal(t, statusFailed, repo.Status)
		}
	}
	require.ErrorIs(t, result.Error, result.BackupResults[0].Error)
}

// synctest fails if any worker is still blocked on a result send after Backup returns.
func TestBitbucketBackupDrainsMissingCredentials(t *testing.T) {
	t.Setenv(bitbucketEnvVarMaxConcurrent, "2")
	backupDir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		resp := &responseTransport{status: http.StatusOK, body: strings.NewReader(`{"values":[
			{"scm":"git","full_name":"org/a"}, {"scm":"git","full_name":"org/b"},
			{"scm":"git","full_name":"org/c"}, {"scm":"git","full_name":"org/d"}
		]}`)}
		host, err := NewBitBucketHost(NewBitBucketHostInput{
			AuthType: AuthTypeBitbucketAPIToken, HTTPClient: resp.client(),
			BackupDir: backupDir, Workspaces: []string{"org"},
		})
		require.NoError(t, err)
		result := host.Backup()
		require.ErrorContains(t, result.Error, "no authentication")
		require.Len(t, result.BackupResults, 4)
		for _, repo := range result.BackupResults {
			require.ErrorContains(t, repo.Error, "no authentication")
			require.Equal(t, statusFailed, repo.Status)
		}
	})
}
