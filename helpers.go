package githosts

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	"gitlab.com/tozd/go/errors"
)

const (
	backupDirMode = 0o700
	lenSecretMask = 5
	// Error message limits
	maxErrorLines = 5
	// Git count-objects parsing
	minFieldsForCountObjects  = 2
	expectedCountObjectFields = 2
)

func createDirIfAbsent(path string) error {
	if err := os.MkdirAll(path, backupDirMode); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", path, err)
	}

	return nil
}

func getTimestamp() string {
	t := time.Now()

	return t.Format(timeStampFormat)
}

func timeStampToTime(s string) (time.Time, errors.E) {
	if len(s) != bundleTimestampChars {
		return time.Time{}, errors.New("invalid timestamp")
	}

	ptime, err := time.Parse(timeStampFormat, s)
	if err != nil {
		return time.Time{}, errors.Wrap(err, "failed to parse timestamp")
	}

	return ptime, nil
}

//nolint:unparam // toStrip parameter kept for flexibility
func stripTrailing(input string, toStrip string) string {
	if strings.HasSuffix(input, toStrip) {
		return input[:len(input)-len(toStrip)]
	}

	return input
}

func urlWithToken(httpsURL, token string) string {
	pos := strings.Index(httpsURL, "//")
	if pos == -1 {
		return httpsURL
	}

	return fmt.Sprintf("%s%s@%s", httpsURL[:pos+2], stripTrailing(token, "\n"), httpsURL[pos+2:])
}

func urlWithBasicAuthURL(httpsURL, user, password string) string {
	parts := strings.SplitN(httpsURL, "//", urlProtocolParts)
	if len(parts) != urlProtocolParts {
		return httpsURL
	}

	return fmt.Sprintf("%s//%s:%s@%s", parts[0], user, password, parts[1])
}

// parseGitError returns any lines from git output that contain error information.
// It looks for lines starting with "fatal:", "error:", or containing common error patterns.
// If none are found, it returns the full trimmed output.
func parseGitError(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")

	var errs []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		// Check for common Git error prefixes and patterns
		if strings.HasPrefix(trimmed, "fatal:") ||
			strings.HasPrefix(trimmed, "error:") ||
			strings.HasPrefix(trimmed, "ERROR:") ||
			strings.Contains(strings.ToLower(trimmed), "permission denied") ||
			strings.Contains(strings.ToLower(trimmed), "authentication failed") ||
			strings.Contains(strings.ToLower(trimmed), "repository not found") ||
			strings.Contains(strings.ToLower(trimmed), "could not resolve host") ||
			strings.Contains(strings.ToLower(trimmed), "connection refused") ||
			strings.Contains(strings.ToLower(trimmed), "timeout") {
			errs = append(errs, trimmed)
		}
	}

	if len(errs) > 0 {
		return strings.Join(errs, "; ")
	}

	// If no specific errors found, return the full output (limit to first few lines to avoid huge messages)
	if len(lines) > maxErrorLines {
		return strings.Join(lines[:maxErrorLines], "; ") + "... (truncated)"
	}

	return strings.Join(lines, "; ")
}

func isEmpty(ctx context.Context, clonedRepoPath string) (bool, errors.E) {
	remoteHeadsCmd := exec.CommandContext(ctx, "git", "count-objects", "-v")
	remoteHeadsCmd.Dir = clonedRepoPath

	out, err := remoteHeadsCmd.CombinedOutput()
	if err != nil {
		gitErr := parseGitError(out)
		if gitErr != "" {
			return true, errors.Wrapf(err, "failed to count objects in %s: %s", clonedRepoPath, gitErr)
		}

		return true, errors.Wrapf(err, "failed to count objects in %s", clonedRepoPath)
	}

	loose, packed, parseErr := parseCountObjectsOutput(string(out))
	if parseErr != nil {
		return false, errors.Wrapf(parseErr, "failed to get object counts from %s", clonedRepoPath)
	}

	if !loose && !packed {
		return true, nil
	}

	return false, nil
}

func parseCountObjectsOutput(out string) (looseObjects, inPackObjects bool, err errors.E) {
	lines := strings.Split(out, "\n")

	var found int

	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= minFieldsForCountObjects {
			switch fields[0] {
			case "count:":
				found++
				looseObjects = fields[1] != "0"
			case "in-pack:":
				found++
				inPackObjects = fields[1] != "0"
			}
		}
	}

	if found != expectedCountObjectFields {
		return false, false, errors.New("failed to get object counts")
	}

	return looseObjects, inPackObjects, nil
}

func getResponseBody(resp *http.Response) ([]byte, error) {
	var output io.ReadCloser

	var err error

	if resp.Header.Get("Content-Encoding") == "gzip" {
		output, err = gzip.NewReader(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to get response body: %w", err)
		}
	} else {
		output = resp.Body
	}

	buf := new(bytes.Buffer)
	if _, err = buf.ReadFrom(output); err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	return buf.Bytes(), nil
}

func maskSecrets(content string, secret []string) string {
	for _, s := range secret {
		// Skip empty secrets. ReplaceAll with an empty target inserts the mask
		// between every character, which both mangles the output and splits any
		// real secret so later passes no longer match it - leaking the very
		// value this function exists to hide. Providers pass fixed-size slices
		// (e.g. Bitbucket's OAuth and API tokens) where the unused auth mode's
		// entry is empty, so this is reached in normal operation.
		if s == "" {
			continue
		}

		content = strings.ReplaceAll(content, s, strings.Repeat("*", lenSecretMask))
	}

	return content
}

// maskGitCommand masks sensitive information in git command arguments
func maskGitCommand(args []string) string {
	maskedArgs := make([]string, len(args))
	for i, arg := range args {
		maskedArgs[i] = maskURLCredentials(arg)
	}

	return strings.Join(maskedArgs, " ")
}

// maskURLCredentials masks credentials in URLs (https://user:pass@domain or https://token@domain)
func maskURLCredentials(str string) string {
	// Check if this looks like a URL with credentials
	if strings.HasPrefix(str, "http://") || strings.HasPrefix(str, "https://") {
		// Find the protocol end
		protocolEnd := strings.Index(str, "://")
		if protocolEnd == -1 {
			return str
		}

		protocol := str[:protocolEnd+3]
		remainder := str[protocolEnd+3:]

		// Check if there's an @ sign indicating credentials
		atIndex := strings.Index(remainder, "@")
		if atIndex == -1 {
			return str // No credentials in URL
		}

		// Everything before @ contains credentials, everything after is the domain/path
		domainPath := remainder[atIndex+1:]

		// Return protocol + masked credentials + @ + domain/path
		return protocol + "********@" + domainPath
	}

	return str
}

type httpRequestInput struct {
	client            *retryablehttp.Client
	url               string
	method            string
	headers           http.Header
	reqBody           []byte
	secrets           []string
	basicAuthUser     string
	basicAuthPassword string
	timeout           time.Duration
}

func httpRequest(in httpRequestInput) ([]byte, http.Header, int, error) {
	if in.method == "" {
		return nil, nil, 0, fmt.Errorf("HTTP method not specified")
	}

	req, err := retryablehttp.NewRequest(in.method, in.url, in.reqBody)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("failed to request %s: %w", maskSecrets(in.url, in.secrets), err)
	}

	req.Header = in.headers
	if in.basicAuthUser != "" {
		if req.Header == nil {
			req.Header = make(http.Header)
		}

		req.SetBasicAuth(in.basicAuthUser, in.basicAuthPassword)
	}

	var resp *http.Response

	resp, err = in.client.Do(req) //nolint:bodyclose // response body is closed with defer
	if err != nil {
		return nil, nil, 0, fmt.Errorf("request failed: %w", err)
	}

	defer func(Body io.ReadCloser) {
		if closeErr := Body.Close(); closeErr != nil {
			fmt.Printf("failed to close response body: %s\n", closeErr.Error())
		}
	}(resp.Body)

	body, err := getResponseBody(resp)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("%w", err)
	}

	return body, resp.Header, resp.StatusCode, err
}

func getDiffRemoteMethod(input string) (string, error) {
	if input == "" {
		return input, nil
	}

	if err := validDiffRemoteMethod(input); err != nil {
		return input, err
	}

	return input, nil
}

// remove always returns a new slice so callers can safely append to it.
func remove(s []string, r string) []string {
	out := make([]string, 0, len(s))
	for _, v := range s {
		if v != r {
			out = append(out, v)
		}
	}

	return out
}

// GitHub and Azure DevOps organization names are case-insensitive. Preserve
// the first spelling and order so repeated entries cannot queue duplicate backups.
func uniqueOrganizations(names []string) []string {
	seen := make(map[string]bool, len(names))
	orgs := make([]string, 0, len(names))

	for _, name := range names {
		key := strings.ToLower(name)
		if !seen[key] {
			seen[key] = true

			orgs = append(orgs, name)
		}
	}

	return orgs
}

func canonicalDiffRemoteMethod(method string) string {
	if strings.EqualFold(method, refsMethod) {
		return refsMethod
	}

	return cloneMethod
}
