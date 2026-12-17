package githosts

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func gitSupportsSHA256ObjectFormat(t *testing.T) bool {
	t.Helper()

	tmp := t.TempDir()
	cmd := exec.CommandContext(context.Background(), "git", "init", "--object-format=sha256", "--bare", filepath.Join(tmp, "probe.git"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("git SHA-256 object format unavailable: %v (%s)", err, out)

		return false
	}

	return true
}

func setupSHA256TestRepo(t *testing.T, repoDir string) {
	t.Helper()

	ctx := context.Background()

	cmd := exec.CommandContext(ctx, "git", "init", "--object-format=sha256", "--bare", repoDir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "init sha256 bare repo: %s", out)

	tempWorkDir := repoDir + "_work"
	require.NoError(t, os.MkdirAll(tempWorkDir, 0o755))
	t.Cleanup(func() { _ = os.RemoveAll(tempWorkDir) })

	cmd = exec.CommandContext(ctx, "git", "clone", repoDir, tempWorkDir)
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "clone empty bare: %s", out)

	testFile := filepath.Join(tempWorkDir, "sha256.txt")
	require.NoError(t, os.WriteFile(testFile, []byte("sha256 object-format content"), 0o600))

	cmd = exec.CommandContext(ctx, "git", "add", ".")
	cmd.Dir = tempWorkDir
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "git add: %s", out)

	cmd = exec.CommandContext(ctx, "git",
		"-c", "user.name=githosts-utils test",
		"-c", "user.email=test@example.com",
		"commit", "-m", "Initial SHA-256 commit")
	cmd.Dir = tempWorkDir
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "commit: %s", out)

	cmd = exec.CommandContext(ctx, "git", "push", "origin", "HEAD:main")
	cmd.Dir = tempWorkDir
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "push: %s", out)

	// Ensure the bare remote advertises a default branch; some git versions
	// leave HEAD unset after the first push to an empty SHA-256 repo.
	cmd = exec.CommandContext(ctx, "git", "-C", repoDir, "symbolic-ref", "HEAD", "refs/heads/main")
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "set bare HEAD: %s", out)

	cmd = exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
	cmd.Dir = tempWorkDir
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "rev-parse: %s", out)
	oid := strings.TrimSpace(string(out))
	require.Len(t, oid, 64, "expected 64-char SHA-256 object id, got %q", oid)
}

func TestBackupSHA256ObjectFormatRepository(t *testing.T) {
	if !gitSupportsSHA256ObjectFormat(t) {
		t.Skip("git does not support --object-format=sha256")
	}

	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "sha256-repo.git")
	setupSHA256TestRepo(t, repoDir)

	backupDir := filepath.Join(tempDir, "backup")
	require.NoError(t, os.MkdirAll(backupDir, 0o755))

	repo := repository{
		Name:              "sha256-repo",
		Owner:             "test-owner",
		PathWithNameSpace: "test-owner/sha256-repo",
		Domain:            "test.com",
		HTTPSUrl:          "file://" + repoDir,
	}

	require.NoError(t, processBackup(processBackupInput{
		LogLevel:             1,
		Repo:                 repo,
		BackupDIR:            backupDir,
		BackupsToKeep:        5,
		DiffRemoteMethod:     "clone",
		BackupLFS:            false,
		Secrets:              []string{},
		EncryptionPassphrase: "",
	}))

	backupRepoDir := filepath.Join(backupDir, repo.Domain, repo.PathWithNameSpace)
	bundleFiles, globErr := filepath.Glob(filepath.Join(backupRepoDir, "*.bundle"))
	require.NoError(t, globErr)
	require.Len(t, bundleFiles, 1, "expected one unencrypted bundle")

	verify := exec.CommandContext(context.Background(), "git", "bundle", "verify", bundleFiles[0])
	out, verifyErr := verify.CombinedOutput()
	require.NoError(t, verifyErr, "bundle verify: %s", out)
	require.Contains(t, string(out), "hash algorithm: sha256")

	cloneDir := filepath.Join(tempDir, "from-bundle")
	clone := exec.CommandContext(context.Background(), "git", "clone", bundleFiles[0], cloneDir)
	out, cloneErr := clone.CombinedOutput()
	require.NoError(t, cloneErr, "clone from sha256 bundle: %s", out)

	// Prefer the concrete branch ref: after cloning a SHA-256 bundle, some git
	// versions leave HEAD unborn even though refs/heads/main is present.
	rev := exec.CommandContext(context.Background(), "git", "-C", cloneDir, "rev-parse", "--verify", "refs/heads/main")
	out, revErr := rev.CombinedOutput()
	require.NoError(t, revErr, "rev-parse refs/heads/main from cloned bundle: %s", out)
	require.Len(t, strings.TrimSpace(string(out)), 64)
}

func TestBackupSHA256ObjectFormatWithRefsSkip(t *testing.T) {
	if !gitSupportsSHA256ObjectFormat(t) {
		t.Skip("git does not support --object-format=sha256")
	}

	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "sha256-repo.git")
	setupSHA256TestRepo(t, repoDir)

	backupDir := filepath.Join(tempDir, "backup")
	require.NoError(t, os.MkdirAll(backupDir, 0o755))

	repo := repository{
		Name:              "sha256-repo",
		Owner:             "test-owner",
		PathWithNameSpace: "test-owner/sha256-repo",
		Domain:            "test.com",
		HTTPSUrl:          "file://" + repoDir,
	}

	in := processBackupInput{
		LogLevel:             1,
		Repo:                 repo,
		BackupDIR:            backupDir,
		BackupsToKeep:        5,
		DiffRemoteMethod:     refsMethod,
		BackupLFS:            false,
		Secrets:              []string{},
		EncryptionPassphrase: "",
	}

	require.NoError(t, processBackup(in))

	backupRepoDir := filepath.Join(backupDir, repo.Domain, repo.PathWithNameSpace)
	firstBundles, globErr := filepath.Glob(filepath.Join(backupRepoDir, "*.bundle"))
	require.NoError(t, globErr)
	require.Len(t, firstBundles, 1)

	require.NoError(t, processBackup(in))

	secondBundles, globErr := filepath.Glob(filepath.Join(backupRepoDir, "*.bundle"))
	require.NoError(t, globErr)
	require.Len(t, secondBundles, 1, "matching SHA-256 refs should skip creating another bundle")
	require.Equal(t, firstBundles[0], secondBundles[0])
}
