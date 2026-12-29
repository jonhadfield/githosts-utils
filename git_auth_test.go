package githosts

import (
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScopedGitCredentials(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_ASKPASS", "false")
	t.Setenv("GITHOSTS_LOG", "debug")
	auth := BasicAuth{User: "example-user", Password: "dummy-@'$!value"}
	remote, err := backupRemote(repository{HTTPSUrl: "https://embedded@example.invalid/repo", Auth: auth})
	require.NoError(t, err)
	require.Equal(t, "https://example.invalid/repo", remote.address)
	for _, host := range []string{"example.invalid", "other.invalid"} {
		cmd := exec.CommandContext(t.Context(), "git", "credential", "fill")
		cmd.Dir = t.TempDir()
		remote.configure(cmd)
		require.NotContains(t, strings.Join(cmd.Args, " "), auth.Password)
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		out, fillErr := cmd.CombinedOutput()
		if host == "example.invalid" {
			require.NoError(t, fillErr, string(out))
			require.Contains(t, string(out), "password="+auth.Password)
			require.Contains(t, string(out), "username="+auth.User)
		} else {
			require.Error(t, fillErr)
			require.NotContains(t, string(out), auth.Password)
		}
	}
	encoded := generateBasicAuth(auth.User, auth.Password)
	failure := remote.failure("clone", errors.New("exit"), []byte("fatal: "+auth.Password+" "+encoded+" other-secret"), []string{"other-secret"})
	for _, secret := range []string{auth.Password, encoded, "other-secret"} {
		require.NotContains(t, failure.Error(), secret)
	}
}

func TestCloneLeavesNoCredentialsInConfig(t *testing.T) {
	in, _ := localBackup(t)
	address := "https://example.invalid/demo"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+in.Repo.HTTPSUrl+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", address)
	remote := gitRemote{address: address, auth: BasicAuth{User: "fixture-user", Password: "fixture-secret"}}
	dest := t.TempDir()
	cmd := buildCloneCommand(t.Context(), address, dest, in.BackupDIR)
	remote.configure(cmd)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	config, err := os.ReadFile(filepath.Join(dest, "config"))
	require.NoError(t, err)
	require.Contains(t, string(config), address)
	require.NotContains(t, string(config), remote.auth.Password)
	require.NotContains(t, string(config), remote.auth.User)
	require.NotContains(t, string(config), "GITHOSTS_GIT_")
}

type oauthTransport struct{ t *testing.T }

func (transport oauthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	require.Nil(transport.t, req.URL.User)
	user, pass, ok := req.BasicAuth()
	require.True(transport.t, ok)
	require.Equal(transport.t, "fixture-key", user)
	require.Equal(transport.t, "fixture-secret", pass)
	return &http.Response{Request: req, StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"fixture-token"}`))}, nil
}

func TestBitbucketOAuthUsesAuthorizationHeader(t *testing.T) {
	client := getHTTPClient()
	client.HTTPClient.Transport = oauthTransport{t}
	token, err := auth(client, "fixture-key", "fixture-secret")
	require.NoError(t, err)
	require.Equal(t, "fixture-token", token)
}
