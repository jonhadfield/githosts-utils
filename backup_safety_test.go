package githosts

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func localBackup(t *testing.T) (processBackupInput, string) {
	t.Helper()
	src := t.TempDir()
	setupTestRepo(t, src)
	repo := repository{Name: "demo", Domain: "example.com", PathWithNameSpace: "org/demo", HTTPSUrl: "file://" + src}
	in := processBackupInput{Repo: repo, BackupDIR: t.TempDir(), DiffRemoteMethod: refsMethod}
	return in, filepath.Join(in.BackupDIR, repo.Domain, repo.PathWithNameSpace)
}

func TestPruneOnlyExpiredSnapshot(t *testing.T) {
	dir := t.TempDir()
	expired := "z.20240101000000"
	retained := "a.20250101000000"
	preserve := []string{"README.md", "notes.invalid", "unrelated.manifest", retained + ".bundle", retained + ".lfs.tar.gz"}
	remove := []string{expired + ".bundle.age", expired + ".manifest.age", expired + ".lfs.tar.gz.age", expired + ".lfs.manifest.age"}
	for _, name := range append(preserve, remove...) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	require.NoError(t, pruneBackups(dir, 1))
	for _, name := range preserve {
		require.FileExists(t, filepath.Join(dir, name))
	}
	for _, name := range remove {
		require.NoFileExists(t, filepath.Join(dir, name))
	}
}

func TestBackupMirrorCleanup(t *testing.T) {
	t.Setenv("BUNDLE_PASSPHRASE", "")
	in, dir := localBackup(t)
	work, _, err := setupBackupPaths(in.Repo, in.BackupDIR)
	require.NoError(t, err)
	info, statErr := os.Stat(work)
	require.NoError(t, statErr)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	require.NoError(t, os.RemoveAll(work))

	check := func() {
		t.Helper()
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, files, 1)
		require.Equal(t, bundleExtension, filepath.Ext(files[0].Name()))
	}
	require.NoError(t, processBackup(in))
	check()
	legacy := filepath.Join(in.BackupDIR, workingDIRName, in.Repo.Domain, in.Repo.PathWithNameSpace)
	require.NoError(t, os.MkdirAll(legacy, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "config"), []byte("old config"), 0o600))
	require.NoError(t, processBackup(in))
	require.NoDirExists(t, legacy)
	check()
	in.Repo.HTTPSUrl = "file://" + filepath.Join(t.TempDir(), "missing")
	require.Error(t, processBackup(in))
	check()
}

func TestRefsRepairsTruncatedBundle(t *testing.T) {
	t.Setenv("BUNDLE_PASSPHRASE", "")
	in, dir := localBackup(t)
	in.BackupsToKeep = 1
	require.NoError(t, processBackup(in))
	old, err := getLatestBundlePath(dir)
	require.NoError(t, err)
	data, err := os.ReadFile(old)
	require.NoError(t, err)
	end := bytes.Index(data, []byte("\n\n"))
	require.Positive(t, end)
	require.NoError(t, os.Truncate(old, int64(end+2)))
	refs, err := getBundleRefs(t.Context(), old)
	require.NoError(t, err)
	require.NotEmpty(t, refs)
	require.NoError(t, processBackup(in))
	current, err := getLatestBundlePath(dir)
	require.NoError(t, err)
	require.NotEqual(t, old, current)
	require.NoFileExists(t, old)
	restored, err := verifiedBundleRefs(t.Context(), current)
	require.NoError(t, err)
	require.Equal(t, refs, restored)
}

func TestRefsEncryptionTransition(t *testing.T) {
	t.Setenv("BUNDLE_PASSPHRASE", "")
	in, dir := localBackup(t)
	require.NoError(t, processBackup(in))
	old, err := getLatestBundlePath(dir)
	require.NoError(t, err)
	original, err := os.ReadFile(old)
	require.NoError(t, err)
	archive := snapshotBase(old) + lfsArchiveExtension
	require.NoError(t, os.WriteFile(archive, []byte("LFS data"), 0o600))

	t.Setenv("BUNDLE_PASSPHRASE", "fallback")
	in.EncryptionPassphrase = "explicit"
	require.NoError(t, processBackup(in))
	current, err := getLatestBundlePath(dir)
	require.NoError(t, err)
	require.True(t, isEncryptedBundle(current))
	require.NoFileExists(t, old)
	require.NoFileExists(t, archive)
	dest := filepath.Join(t.TempDir(), "restored.bundle")
	require.NoError(t, decryptFile(current, dest, in.EncryptionPassphrase))
	restored, err := os.ReadFile(dest)
	require.NoError(t, err)
	require.Equal(t, original, restored)
	require.NoError(t, decryptFile(snapshotBase(current)+lfsArchiveExtension+encryptedBundleExtension, dest, in.EncryptionPassphrase))
	require.FileExists(t, snapshotBase(current)+lfsManifestExtension+encryptedBundleExtension)
	restored, err = os.ReadFile(dest)
	require.NoError(t, err)
	require.Equal(t, "LFS data", string(restored))
}

func TestFailedPublicationKeepsPreviousBundle(t *testing.T) {
	t.Setenv("BUNDLE_PASSPHRASE", "")
	in, dir := localBackup(t)
	in.BackupsToKeep = 1
	require.NoError(t, processBackup(in))
	old, err := getLatestBundlePath(dir)
	require.NoError(t, err)
	previous := filepath.Join(dir, "demo.20990101000000.bundle")
	require.NoError(t, os.Rename(old, previous))
	// A directory occupying the final filename forces failure after publishing the manifest.
	conflict := filepath.Join(dir, "demo.20990101000001.bundle.age")
	require.NoError(t, os.Mkdir(conflict, 0o700))
	in.EncryptionPassphrase = "replacement"
	require.ErrorContains(t, processBackup(in), "publish backup")
	require.DirExists(t, conflict)
	require.NoFileExists(t, snapshotBase(conflict)+manifestExtension+encryptedBundleExtension)
	_, err = verifiedBundleRefs(t.Context(), previous)
	require.NoError(t, err)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 2)
}

func TestIntactManifestDoesNotHideCorruptBundle(t *testing.T) {
	in, dir := localBackup(t)
	in.EncryptionPassphrase = "repair"
	in.BackupsToKeep = 1
	require.NoError(t, processBackup(in))
	path, err := getLatestBundlePath(dir)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(path, 12))
	require.NoError(t, processBackup(in))
	current, err := getLatestBundlePath(dir)
	require.NoError(t, err)
	require.NotEqual(t, path, current)
	require.NoFileExists(t, path)
	require.NoFileExists(t, snapshotBase(path)+manifestExtension+encryptedBundleExtension)
	restored := filepath.Join(t.TempDir(), "restored.bundle")
	require.NoError(t, decryptFile(current, restored, in.EncryptionPassphrase))
	_, err = verifiedBundleRefs(t.Context(), restored)
	require.NoError(t, err)
}

func TestLegacyEncryptedManifest(t *testing.T) {
	in, dir := localBackup(t)
	in.EncryptionPassphrase = "legacy"
	require.NoError(t, processBackup(in))
	current, err := getLatestBundlePath(dir)
	require.NoError(t, err)
	manifest, err := readBundleManifestWithPassphrase(current, in.EncryptionPassphrase)
	require.NoError(t, err)
	require.NotNil(t, manifest)
	// Simulate a pre-upgrade manifest. It has a plaintext hash but no
	// digest of the encrypted file, so the bundle must be restored.
	manifest.EncryptedHash = ""
	data, err := json.Marshal(manifest)
	require.NoError(t, err)
	temp := filepath.Join(t.TempDir(), "legacy.manifest")
	require.NoError(t, os.WriteFile(temp, data, 0o600))
	require.NoError(t, encryptFile(temp, snapshotBase(current)+manifestExtension+encryptedBundleExtension, in.EncryptionPassphrase))
	refs, err := getLatestBundleRefs(t.Context(), dir, in.EncryptionPassphrase)
	require.NoError(t, err)
	require.Equal(t, gitRefs(manifest.GitRefs), refs)
	require.NoError(t, os.Truncate(current, 20))
	_, err = getLatestBundleRefs(t.Context(), dir, in.EncryptionPassphrase)
	require.Error(t, err)
}

func TestLFSArchiveSharesBundleTimestamp(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs not installed")
	}
	t.Setenv("BUNDLE_PASSPHRASE", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	src := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = src
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%v: %s", args, out)
	}
	git("init", "-q")
	git("lfs", "install", "--local")
	git("lfs", "track", "*.bin")
	require.NoError(t, os.WriteFile(filepath.Join(src, "test.bin"), []byte("large file"), 0o600))
	git("add", ".")
	git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qm", "LFS")
	git("rm", "test.bin")
	git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qm", "remove LFS from tip")
	repo := repository{Name: "demo", Domain: "test.invalid", PathWithNameSpace: "owner/demo", HTTPSUrl: "file://" + src}
	in := processBackupInput{Repo: repo, BackupDIR: t.TempDir(), BackupLFS: true}
	require.NoError(t, processBackup(in))
	path, err := getLatestBundlePath(filepath.Join(in.BackupDIR, repo.Domain, repo.PathWithNameSpace))
	require.NoError(t, err)
	require.FileExists(t, snapshotBase(path)+lfsArchiveExtension)
}

func TestConcurrentPublicationKeepsOneCompleteSnapshot(t *testing.T) {
	dir := t.TempDir()
	const name = "demo.20250101000000.bundle.age"
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, marker := range []string{"first", "second"} {
		work, err := os.MkdirTemp(dir, "stage-")
		require.NoError(t, err)
		bundle := filepath.Join(work, name)
		manifest := snapshotBase(bundle) + manifestExtension + encryptedBundleExtension
		for _, path := range []string{manifest, bundle} {
			require.NoError(t, os.WriteFile(path, []byte(marker), 0o600))
		}
		go func() {
			<-start
			results <- publishSnapshot(bundle, dir, true, false)
		}()
	}
	close(start)
	a, b := <-results, <-results
	require.NotEqual(t, a == nil, b == nil, "exactly one writer should publish")
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	manifest, err := os.ReadFile(snapshotBase(path) + manifestExtension + encryptedBundleExtension)
	require.NoError(t, err)
	require.Equal(t, data, manifest)
}
