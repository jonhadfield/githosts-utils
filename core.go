package githosts

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	"gitlab.com/tozd/go/errors"
)

const (
	envVarGitBackupDir              = "GIT_BACKUP_DIR"
	envVarGitHostsLog               = "GITHOSTS_LOG"
	refsMethod                      = "refs"
	cloneMethod                     = "clone"
	defaultRemoteMethod             = cloneMethod
	logEntryPrefix                  = "githosts-utils: "
	statusOk                        = "ok"
	statusFailed                    = "failed"
	msgUsingDiffRemoteMethod        = "using diff remote method"
	msgUsingDefaultDiffRemoteMethod = "using default diff remote method"
	msgBackupSkippedNoDir           = "backup skipped as backup directory not specified"
	msgBackupDirNotSpecified        = "backup directory not specified"
	defaultRetryWait                = 60
	defaultRetryMax                 = 2
)

type repository struct {
	Name              string
	Owner             string
	PathWithNameSpace string
	Domain            string
	HTTPSUrl          string
	SSHUrl            string
	URLWithToken      string
	URLWithBasicAuth  string
	Auth              BasicAuth
	IsFork            bool
	IsArchived        bool
	IsEmpty           bool
	IsPrivate         bool
	SizeKB            int64
}

type describeReposOutput struct {
	Repos []repository
}

type RepoBackupResults struct {
	Repo   string   `json:"repo,omitempty"`
	Status string   `json:"status,omitempty"` // ok, failed
	Error  errors.E `json:"error,omitempty"`
}

type ProviderBackupResult struct {
	BackupResults []RepoBackupResults
	Error         errors.E
}

func repoBackupResult(repo repository, err errors.E) RepoBackupResults {
	result := RepoBackupResults{Repo: repo.PathWithNameSpace, Status: statusOk}
	if err != nil {
		result.Status = statusFailed
		result.Error = err
	}

	return result
}

type BasicAuth struct {
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}

type gitProvider interface {
	getAPIURL() string
	describeRepos() (describeReposOutput, errors.E)
	Backup() ProviderBackupResult
	diffRemoteMethod() string
}

// gitRefs is a mapping of references to SHAs.
type gitRefs map[string]string

func remoteRefsMatchLocalRefs(ctx context.Context, remote gitRemote, backupPath, encryptionPassphrase string) bool {
	// if there's no backup path then return false
	if _, err := os.Stat(backupPath); os.IsNotExist(err) {
		return false
	}

	// if there are no backups
	if !dirHasBundles(backupPath) {
		return false
	}

	var rHeads, lHeads gitRefs

	var err error

	lHeads, err = getLatestBundleRefs(ctx, backupPath, encryptionPassphrase)
	if err != nil {
		logger.Printf("failed to get latest bundle refs for %s: %s", backupPath, err)

		return false
	}

	// If no valid bundles exist (lHeads is nil), we should proceed with backup
	if lHeads == nil {
		logger.Printf("no valid bundles for comparison, proceeding with backup")

		return false
	}

	rHeads, err = getRemoteRefs(ctx, remote)
	if err != nil {
		logger.Printf("failed to get remote refs")

		return false
	}

	if reflect.DeepEqual(lHeads, rHeads) {
		return true
	}

	return false
}

func cutBySpaceAndTrimOutput(in string) (before, after string, found bool) {
	// remove leading and trailing space
	in = strings.TrimSpace(in)
	// try cutting by tab
	b, a, f := strings.Cut(in, "\t")
	if f {
		b = strings.TrimSpace(b)
		a = strings.TrimSpace(a)

		if len(a) > 0 && len(b) > 0 {
			return b, a, true
		}
	}

	// try cutting by tab
	b, a, f = strings.Cut(in, " ")
	if f {
		b = strings.TrimSpace(b)
		a = strings.TrimSpace(a)

		if len(a) > 0 && len(b) > 0 {
			return b, a, true
		}
	}

	return
}

func generateMapFromRefsCmdOutput(in []byte) (refs gitRefs) {
	refs = make(map[string]string)
	lines := strings.Split(string(in), "\n")

	for x := range lines {
		// if empty (final line perhaps) then skip
		if len(strings.TrimSpace(lines[x])) == 0 {
			continue
		}

		// try cutting ref by both space and tab as its possible for both to be used
		sha, ref, found := cutBySpaceAndTrimOutput(lines[x])

		// expect only a sha and a ref
		if !found {
			logger.Printf("skipping invalid ref: %s", strings.TrimSpace(lines[x]))

			continue
		}

		// git bundle list-heads returns pseudo-refs but not peeled tags
		// this is required for comparison with remote references
		if slices.Contains([]string{"HEAD", "FETCH_HEAD", "ORIG_HEAD", "MERGE_HEAD", "CHERRY_PICK_HEAD"}, ref) {
			continue
		}

		refs[ref] = sha
	}

	return
}

func getRemoteRefs(ctx context.Context, remote gitRemote) (gitRefs, error) {
	cmd := exec.CommandContext(ctx, "git", "ls-remote", "--refs", "--", remote.address) //nolint:gosec // G204: fixed git subcommand and option terminator before the remote
	remote.configure(cmd)

	out, err := cmd.Output()
	if err != nil {
		return nil, errors.Wrap(err, "failed to retrieve remote heads")
	}

	return generateMapFromRefsCmdOutput(out), nil
}

type processBackupInput struct {
	LogLevel             int
	Repo                 repository
	BackupDIR            string
	BackupsToKeep        int
	DiffRemoteMethod     string
	BackupLFS            bool
	Secrets              []string
	EncryptionPassphrase string        // Optional passphrase for age encryption
	Timeout              time.Duration // Optional timeout for git operations, defaults to 10 minutes
}

const defaultCommandTimeout = 10 * time.Minute

func processBackup(in processBackupInput) (result errors.E) {
	if in.EncryptionPassphrase == "" {
		in.EncryptionPassphrase = os.Getenv("BUNDLE_PASSPHRASE")
	}
	// Create context with timeout
	timeout := in.Timeout
	if timeout == 0 {
		timeout = defaultCommandTimeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	workingPath, backupPath, err := setupBackupPaths(in.Repo, in.BackupDIR)
	if err != nil {
		return err
	}

	defer func() {
		if cleanupErr := os.RemoveAll(workingPath); cleanupErr != nil {
			result = errors.Join(result, errors.Wrap(cleanupErr, "remove temporary mirror"))
		}
	}()

	previous, timestamp, err := nextSnapshot(backupPath)
	if err != nil {
		return err
	}

	remote, err := backupRemote(in.Repo)
	if err != nil {
		return err
	}

	if in.DiffRemoteMethod == refsMethod && remoteRefsMatchLocalRefs(ctx, remote, backupPath, in.EncryptionPassphrase) {
		logger.Printf("skipping clone of %s as verified refs match", in.Repo.PathWithNameSpace)

		return pruneBackups(backupPath, in.BackupsToKeep)
	}

	logger.Printf("cloning %s", in.Repo.PathWithNameSpace)
	cmd := buildCloneCommand(ctx, remote.address, workingPath, in.BackupDIR)
	remote.configure(cmd)

	if out, cloneErr := cmd.CombinedOutput(); cloneErr != nil {
		return remote.failure("cloning "+in.Repo.PathWithNameSpace, cloneErr, out, in.Secrets)
	}

	if err = createBundleAt(ctx, in.LogLevel, workingPath, in.Repo, timestamp, in.EncryptionPassphrase); err != nil {
		if strings.HasSuffix(err.Error(), "is empty") {
			logger.Printf("skipping empty %s repository %s", in.Repo.Domain, in.Repo.PathWithNameSpace)

			return nil
		}

		return err
	}

	bundle := stagedBundle(workingPath, in.Repo.Name, timestamp, in.EncryptionPassphrase)

	duplicate, replace, checkErr := checkBundleIsDuplicate(bundle, previous, in.EncryptionPassphrase)
	if checkErr != nil {
		return errors.Wrap(checkErr, "compare bundles")
	}

	publishBundle := !duplicate || replace
	if !publishBundle {
		// A duplicate may still need its missing LFS archive.
		timestamp = strings.TrimPrefix(filepath.Base(snapshotBase(previous)), in.Repo.Name+".")
		bundle = filepath.Join(workingPath, filepath.Base(previous))
	}

	var withLFS bool
	if replace {
		withLFS, err = migrateLFS(previous, bundle, timestamp, in.EncryptionPassphrase)
		if err != nil {
			return err
		}
	}

	if in.BackupLFS && !withLFS {
		withLFS, err = stageLFS(ctx, in, remote, workingPath, backupPath, timestamp, publishBundle)
		if err != nil {
			return err
		}
	}

	if ctx.Err() != nil {
		return errors.Wrap(ctx.Err(), "backup cancelled before publication")
	}

	if err := publishSnapshot(bundle, backupPath, publishBundle, withLFS); err != nil {
		return err
	}

	if replace {
		if err := removeBundleSet(previous); err != nil {
			return errors.Wrap(err, "remove replaced plaintext backup")
		}
	}

	return pruneBackups(backupPath, in.BackupsToKeep)
}

func setupBackupPaths(repo repository, backupDIR string) (workingPath, backupPath string, err errors.E) {
	if err := validateProviderPath(repo.Domain); err != nil {
		return "", "", err
	}

	if err := validateProviderPath(repo.PathWithNameSpace); err != nil {
		return "", "", err
	}

	absBackupDIR, absErr := filepath.Abs(filepath.Clean(backupDIR))
	if absErr != nil {
		return "", "", errors.Errorf("failed to resolve backup directory: %s: %s", backupDIR, absErr)
	}

	if repo.Name != "" && (!filepath.IsLocal(repo.Name) || filepath.Base(repo.Name) != repo.Name || repo.Name == ".") {
		return "", "", errors.New("invalid repository filename")
	}

	if filepath.Base(repo.Domain) != repo.Domain || repo.Domain == workingDIRName {
		return "", "", errors.New("invalid provider domain")
	}

	relative := filepath.Join(repo.Domain, repo.PathWithNameSpace)

	backupPath = filepath.Join(absBackupDIR, relative)
	if !pathInsideDir(absBackupDIR, backupPath) {
		return "", "", errors.Errorf("repository path escapes backup directory: %q", repo.PathWithNameSpace)
	}

	if mkErr := os.MkdirAll(absBackupDIR, backupDirMode); mkErr != nil {
		return "", "", errors.Wrap(mkErr, "create backup root")
	}

	root, openErr := os.OpenRoot(absBackupDIR)
	if openErr != nil {
		return "", "", errors.Wrap(openErr, "open backup root")
	}
	defer root.Close()

	// Retire mirrors left by earlier versions, including on a refs skip.
	if delErr := removeLegacyMirror(root, relative); delErr != nil {
		return "", "", errors.Wrap(delErr, "remove legacy working directory")
	}

	if mkErr := root.MkdirAll(relative, backupDirMode); mkErr != nil {
		return "", "", errors.Wrap(mkErr, "create backup directory")
	}
	// Staging beside the destination keeps publication on one filesystem.
	workingPath, mkErr := os.MkdirTemp(backupPath, ".working-")
	if mkErr != nil {
		return "", "", errors.Wrap(mkErr, "create private working directory")
	}

	return workingPath, backupPath, nil
}

func removeLegacyMirror(root *os.Root, relative string) error {
	info, err := root.Lstat(workingDIRName)
	if os.IsNotExist(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("inspect old working root: %w", err)
	}

	if !info.IsDir() {
		return errors.New("invalid working root")
	}

	old, err := root.OpenRoot(workingDIRName)
	if err != nil {
		return fmt.Errorf("open old working root: %w", err)
	}
	defer old.Close()

	if err := old.RemoveAll(relative); err != nil {
		return fmt.Errorf("remove mirror: %w", err)
	}

	return nil
}

// validateProviderPath rejects absolute paths and ".." segments in provider-supplied
// path components before they are joined under the backup directory.
func validateProviderPath(p string) errors.E {
	if p == "" {
		return errors.New("empty provider path")
	}

	if filepath.IsAbs(p) {
		return errors.Errorf("absolute provider path refused: %q", p)
	}

	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if part == "" || part == "." {
			return errors.New("invalid provider path segment")
		}

		if part == ".." {
			return errors.Errorf("provider path contains .. segment: %q", p)
		}
	}

	return nil
}

// pathInsideDir reports whether candidate resolves to a path strictly inside
// baseDir (or equal to a nested path under it). Both paths are cleaned and made absolute.
func pathInsideDir(baseDir, candidate string) bool {
	absBase, err := filepath.Abs(filepath.Clean(baseDir))
	if err != nil {
		return false
	}

	absCandidate, err := filepath.Abs(filepath.Clean(candidate))
	if err != nil {
		return false
	}

	if absCandidate == absBase {
		return false
	}

	rel, err := filepath.Rel(absBase, absCandidate)
	if err != nil {
		return false
	}

	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func buildCloneCommand(ctx context.Context, cloneURL, workingPath, backupDIR string) *exec.Cmd {
	// The "--" separator ensures a provider-supplied cloneURL that begins with "-"
	// cannot be interpreted as a git option (e.g. --upload-pack=...).
	var cloneCmd *exec.Cmd
	if strings.Contains(cloneURL, "git.sr.ht") {
		cloneCmd = exec.CommandContext(ctx, "git",
			"-c", "http.followRedirects=false",
			"-c", "http.postBuffer=524288000",
			"-c", "http.maxRequestBuffer=100M",
			"-c", "url.https://git.sr.ht/.insteadOf=https://git.sr.ht/",
			"-c", "http.extraHeader=User-Agent: git/2.39.0",
			"clone", "-v", "--mirror", "--", cloneURL, workingPath)
	} else {
		cloneCmd = exec.CommandContext(ctx, "git", "clone", "-v", "--mirror", "--", cloneURL, workingPath)
	}

	cloneCmd.Dir = backupDIR

	return cloneCmd
}

func stageLFS(ctx context.Context, in processBackupInput, remote gitRemote, workingPath, backupPath, timestamp string, updated bool) (bool, errors.E) {
	if !updated {
		exists, err := lfsArchiveExistsForLatestBundle(backupPath, in.Repo.Name)
		if err != nil {
			return false, errors.Wrap(err, "check existing LFS archive")
		}

		if exists {
			return false, nil
		}
	}

	list := exec.CommandContext(ctx, "git", "lfs", "ls-files", "--all")
	list.Dir = workingPath

	out, err := list.Output()
	if err != nil {
		return false, errors.Wrap(err, "git lfs ls-files")
	}

	if len(strings.TrimSpace(string(out))) == 0 {
		return false, nil
	}

	fetch := exec.CommandContext(ctx, "git", "lfs", "fetch", "--all")
	fetch.Dir = workingPath
	remote.configure(fetch)

	if output, err := fetch.CombinedOutput(); err != nil {
		return false, remote.failure("git lfs fetch", err, output, in.Secrets)
	}

	return true, writeLFSArchive(ctx, in.LogLevel, workingPath, workingPath, in.Repo, timestamp, in.EncryptionPassphrase)
}

func getHTTPClient() *retryablehttp.Client {
	tr := &http.Transport{
		DisableKeepAlives:  false,
		DisableCompression: true,
		MaxIdleConns:       maxIdleConns,
		IdleConnTimeout:    idleConnTimeout,
		ForceAttemptHTTP2:  false,
	}

	rc := retryablehttp.NewClient()
	rc.HTTPClient = &http.Client{
		Transport: tr,
		Timeout:   backupTimeout,
	}

	rc.Logger = nil
	rc.RetryWaitMax = backupTimeout
	rc.RetryWaitMin = defaultRetryWait * time.Second
	rc.RetryMax = defaultRetryMax

	return rc
}

func validDiffRemoteMethod(method string) error {
	if !slices.Contains([]string{cloneMethod, refsMethod}, method) {
		return fmt.Errorf("invalid diff remote method: %s", method)
	}

	return nil
}

// SetLogOutput sets where the library writes its log messages, which go to
// standard output by default. A program embedding the library can route them
// into its own logging, or pass io.Discard to silence them.
func SetLogOutput(w io.Writer) {
	logger.SetOutput(w)
}

func setLoggerPrefix(prefix string) {
	if prefix != "" {
		logger.SetPrefix(fmt.Sprintf("%s: ", prefix))
	}
}

func allTrue(in ...bool) bool {
	for _, v := range in {
		if !v {
			return false
		}
	}

	return true
}

func ToPtr[T any](v T) *T {
	return &v
}

func TrimInPlace(s *string) {
	*s = strings.TrimSpace(*s)
}
