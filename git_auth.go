package githosts

import (
	"fmt"
	"net/url"
	"os/exec"
	"strings"

	"gitlab.com/tozd/go/errors"
)

type gitRemote struct {
	address string
	auth    BasicAuth
}

// Keep credentials out of the remote URL, including userinfo returned by
// providers such as Azure DevOps. Local repositories need no HTTP auth.
func backupRemote(repo repository) (gitRemote, errors.E) {
	address := repo.HTTPSUrl
	if address == "" {
		address = repo.SSHUrl
	}

	u, err := url.Parse(address)
	if err != nil {
		return gitRemote{}, errors.New("invalid repository URL")
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return gitRemote{address: address}, nil
	}

	if u.Host == "" || strings.ContainsAny(repo.Auth.User+repo.Auth.Password, "\r\n\x00") {
		return gitRemote{}, errors.New("invalid repository host or credentials")
	}

	u.User = nil

	return gitRemote{address: u.String(), auth: repo.Auth}, nil
}

// Use a command-scoped helper. Git invokes it with get, store or erase.
// Only answer get, never persist credentials or interpolate them into code.
// A URL-scoped helper also applies to Git LFS on the same origin.
//
//nolint:gosec // G101: static helper script reads credentials from the child environment.
const gitCredentialHelper = `!f() { if test "$1" = get; then printf 'username=%s\npassword=%s\n' "$GITHOSTS_GIT_USER" "$GITHOSTS_GIT_PASSWORD"; fi; }; f`

func (r gitRemote) configure(cmd *exec.Cmd) {
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")

	if r.auth == (BasicAuth{}) {
		return
	}

	scheme, rest, _ := strings.Cut(r.address, "://")
	host, _, _ := strings.Cut(rest, "/")
	scope := scheme + "://" + host
	cmd.Args = append([]string{cmd.Args[0], "-c", "credential.helper=", "-c", "credential." + scope + ".helper=" + gitCredentialHelper}, cmd.Args[1:]...)
	cmd.Env = append(cmd.Env, "GITHOSTS_GIT_USER="+r.auth.User, "GITHOSTS_GIT_PASSWORD="+r.auth.Password)
}

func (r gitRemote) failure(operation string, err error, output []byte, secrets []string) errors.E {
	// Redact before parsing, logging or returning any subprocess output.
	safe := maskSecrets(string(output), []string{generateBasicAuth(r.auth.User, r.auth.Password), url.QueryEscape(r.auth.Password), url.PathEscape(r.auth.Password), r.auth.Password, r.auth.User})

	detail := parseGitError([]byte(maskSecrets(safe, secrets)))
	if detail == "" {
		return errors.Wrap(err, operation)
	}

	return errors.Wrap(err, fmt.Sprintf("%s: %s", operation, detail))
}
