package githosts

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildCloneCommandSeparatesOptionsFromURL(t *testing.T) {
	cmd := buildCloneCommand(context.Background(), "https://example.com/o/r.git", "/tmp/dest", "/tmp")
	require.True(t, slices.Contains(cmd.Args, "--"), "clone argv must include -- before URL/path: %v", cmd.Args)

	dashIdx := slices.Index(cmd.Args, "--")
	mirrorIdx := slices.Index(cmd.Args, "--mirror")
	require.Greater(t, dashIdx, mirrorIdx)
	require.Equal(t, "https://example.com/o/r.git", cmd.Args[dashIdx+1])
	require.Equal(t, "/tmp/dest", cmd.Args[dashIdx+2])
}

func TestBuildCloneCommandSourceHutSeparatesOptionsFromURL(t *testing.T) {
	cmd := buildCloneCommand(context.Background(), "https://git.sr.ht/~user/repo", "/tmp/dest", "/tmp")
	require.True(t, slices.Contains(cmd.Args, "--"), "sr.ht clone argv must include --: %v", cmd.Args)
}

func TestLeadingDashCloneURLIsNotTreatedAsGitOption(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tempDir := t.TempDir()
	canary := filepath.Join(tempDir, "pwned-inject.txt")
	maliciousURL := "--upload-pack=touch " + canary
	dest := filepath.Join(tempDir, "dest")

	cmd := buildCloneCommand(context.Background(), maliciousURL, dest, tempDir)
	_ = cmd.Run() // expected to fail; the point is that touch must not run

	_, err := os.Stat(canary)
	require.True(t, os.IsNotExist(err), "leading-dash clone URL must not execute as a git option")
}

func TestSetupBackupPathsRejectsNamespaceTraversal(t *testing.T) {
	backupDIR := t.TempDir()
	victim := filepath.Join(filepath.Dir(backupDIR), "victim-outside")
	require.NoError(t, os.MkdirAll(victim, 0o700))
	canary := filepath.Join(victim, "keep-me")
	require.NoError(t, os.WriteFile(canary, []byte("safe"), 0o600))

	// Escape past .working/<domain>/ into the sibling of backupDIR.
	relEscape := filepath.Join("..", "..", "..", filepath.Base(victim))
	_, _, err := setupBackupPaths(repository{
		Domain:            "github.com",
		PathWithNameSpace: relEscape,
	}, backupDIR)
	require.Error(t, err)
	assert.Contains(t, err.Error(), ".. segment")

	_, statErr := os.Stat(canary)
	require.NoError(t, statErr, "RemoveAll must not run on escaped path")
}

func TestSetupBackupPathsRejectsAbsoluteNamespace(t *testing.T) {
	backupDIR := t.TempDir()
	outside := t.TempDir()

	_, _, err := setupBackupPaths(repository{
		Domain:            "github.com",
		PathWithNameSpace: outside,
	}, backupDIR)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "absolute provider path refused")
}

func TestSetupBackupPathsRejectsDotDotSegment(t *testing.T) {
	backupDIR := t.TempDir()

	_, _, err := setupBackupPaths(repository{
		Domain:            "github.com",
		PathWithNameSpace: "owner/../etc",
	}, backupDIR)
	require.Error(t, err)
	assert.Contains(t, err.Error(), ".. segment")
}

func TestSetupBackupPathsAllowsNestedNamespace(t *testing.T) {
	backupDIR := t.TempDir()

	working, backup, err := setupBackupPaths(repository{
		Domain:            "gitlab.com",
		PathWithNameSpace: "group/subgroup/repo",
	}, backupDIR)
	require.NoError(t, err)

	absBackupDIR, absErr := filepath.Abs(backupDIR)
	require.NoError(t, absErr)
	assert.True(t, pathInsideDir(absBackupDIR, working))
	assert.True(t, pathInsideDir(absBackupDIR, backup))
	assert.Contains(t, working, filepath.Join("group", "subgroup", "repo"))
}

func TestPathInsideDir(t *testing.T) {
	base := t.TempDir()
	inside := filepath.Join(base, "a", "b")
	require.True(t, pathInsideDir(base, inside))
	require.False(t, pathInsideDir(base, base))
	require.False(t, pathInsideDir(base, filepath.Join(base, "..")))
	require.False(t, pathInsideDir(base, t.TempDir()))
}

func TestLFSArchiveEncryptedWhenPassphraseSet(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar not available")
	}

	tempDir := t.TempDir()
	workingPath := filepath.Join(tempDir, "working")
	backupPath := filepath.Join(tempDir, "backup")
	lfsDir := filepath.Join(workingPath, "lfs")
	require.NoError(t, os.MkdirAll(lfsDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(lfsDir, "marker.bin"), []byte("secret-lfs-object"), 0o600))
	require.NoError(t, os.MkdirAll(backupPath, 0o700))

	passphrase := "test-lfs-passphrase-123"
	repo := repository{Name: "demo", Domain: "example.com", PathWithNameSpace: "owner/demo"}

	require.NoError(t, writeLFSArchive(context.Background(), 0, workingPath, backupPath, repo, "20240101120000", passphrase))

	entries, readErr := os.ReadDir(backupPath)
	require.NoError(t, readErr)

	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	assert.Contains(t, names, "demo.20240101120000.lfs.tar.gz.age")
	assert.Contains(t, names, "demo.20240101120000.lfs.manifest.age")
	assert.NotContains(t, names, "demo.20240101120000.lfs.tar.gz")
	assert.NotContains(t, names, "demo.20240101120000.lfs.manifest")
	assert.NotContains(t, names, "demo.20240101120000.manifest")
	assert.NotContains(t, names, "demo.20240101120000.manifest.age")
}

func TestLFSArchiveExistsRecognisesEncryptedArchive(t *testing.T) {
	backupPath := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(backupPath, "demo.20240101120000.bundle"), []byte("bundle"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(backupPath, "demo.20240101120000.lfs.tar.gz.age"), []byte("age"), 0o600))

	exists, err := lfsArchiveExistsForLatestBundle(backupPath, "demo")
	require.NoError(t, err)
	assert.True(t, exists)
}

func TestLFSManifestDoesNotOverwriteBundleManifest(t *testing.T) {
	backupPath := t.TempDir()
	timestamp := "20240101120000"
	archivePath := filepath.Join(backupPath, "demo."+timestamp+lfsArchiveExtension)
	bundleManifest := filepath.Join(backupPath, "demo."+timestamp+manifestExtension)

	require.NoError(t, os.WriteFile(archivePath, []byte("lfs-archive"), 0o600))
	require.NoError(t, os.WriteFile(bundleManifest, []byte(`{"bundle":true}`), 0o600))

	require.NoError(t, createLFSManifest(archivePath, timestamp))

	bundleData, err := os.ReadFile(bundleManifest)
	require.NoError(t, err)
	assert.Equal(t, `{"bundle":true}`, string(bundleData), "bundle manifest must remain untouched")

	_, err = os.Stat(filepath.Join(backupPath, "demo."+timestamp+lfsManifestExtension))
	require.NoError(t, err)
}
