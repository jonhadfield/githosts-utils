package githosts

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVerifiedBundleRefsDoesNotRequireTempDir(t *testing.T) {
	t.Setenv("BUNDLE_PASSPHRASE", "")
	in, dir := localBackup(t)
	require.NoError(t, processBackup(in))
	path, err := getLatestBundlePath(dir)
	require.NoError(t, err)

	blocked := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocked, []byte("x"), 0o600))
	t.Setenv("TMPDIR", blocked)

	refs, err := verifiedBundleRefs(t.Context(), path)
	require.NoError(t, err)
	require.NotEmpty(t, refs)
}

func TestVerifiedBundleRefsRejectsTruncatedPack(t *testing.T) {
	t.Setenv("BUNDLE_PASSPHRASE", "")
	in, dir := localBackup(t)
	require.NoError(t, processBackup(in))
	path, err := getLatestBundlePath(dir)
	require.NoError(t, err)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	end := bytes.Index(data, []byte("\n\n"))
	require.Positive(t, end)
	require.NoError(t, os.Truncate(path, int64(end+2)))

	refs, err := getBundleRefs(t.Context(), path)
	require.NoError(t, err)
	require.NotEmpty(t, refs)

	_, err = verifiedBundleRefs(t.Context(), path)
	require.Error(t, err)
	require.ErrorContains(t, err, "verify bundle")
}

func TestVerifiedBundleRefsRejectsCorruptPack(t *testing.T) {
	t.Setenv("BUNDLE_PASSPHRASE", "")
	in, dir := localBackup(t)
	require.NoError(t, processBackup(in))
	path, err := getLatestBundlePath(dir)
	require.NoError(t, err)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	end := bytes.Index(data, []byte("\n\n"))
	require.Positive(t, end)
	require.Greater(t, len(data), end+40)
	data[end+20] ^= 0xFF
	require.NoError(t, os.WriteFile(path, data, 0o600))

	_, err = verifiedBundleRefs(t.Context(), path)
	require.Error(t, err)
	require.ErrorContains(t, err, "verify bundle")
}

func TestVerifiedBundleRefsSHA256(t *testing.T) {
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
		Repo:             repo,
		BackupDIR:        backupDir,
		BackupsToKeep:    1,
		DiffRemoteMethod: refsMethod,
	}))

	bundleFiles, err := filepath.Glob(filepath.Join(backupDir, repo.Domain, repo.PathWithNameSpace, "*.bundle"))
	require.NoError(t, err)
	require.Len(t, bundleFiles, 1)

	refs, err := verifiedBundleRefs(t.Context(), bundleFiles[0])
	require.NoError(t, err)
	require.NotEmpty(t, refs)
}
