//nolint:wsl_v5 // extensive whitespace linting would require significant refactoring
package githosts

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // G505: git pack checksums use SHA-1
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitlab.com/tozd/go/errors"
)

const (
	bundleExtension         = ".bundle"
	lfsArchiveExtension     = ".lfs.tar.gz"
	manifestExtension       = ".manifest"
	lfsManifestExtension    = ".lfs.manifest"
	bundleTimestampChars    = 14
	minBundleFileNameTokens = 3
	packHeaderSize          = 12
	packMagicSize           = 4
	packObjectCountOffset   = 8
	bundleHeaderSepSize     = 2
	bundleReadBufferSize    = 4096
)

func getLatestBundlePath(backupPath string) (string, error) {
	bFiles, err := getBundleFiles(backupPath)
	if err != nil {
		return "", fmt.Errorf("failed to get bundle files: %w", err)
	}

	if len(bFiles) == 0 {
		// No valid bundle files found - this could be because all bundles have invalid timestamps
		// Return a specific error that callers can handle appropriately
		return "", errors.New("no valid bundle files found in path")
	}

	return filepath.Join(backupPath, bFiles[len(bFiles)-1].info.Name()), nil
}

func getBundleRefs(ctx context.Context, bundlePath string) (gitRefs, error) {
	bundleRefsCmd := exec.CommandContext(ctx, "git", "bundle", "list-heads", bundlePath)

	out, bundleRefsCmdErr := bundleRefsCmd.CombinedOutput()
	if bundleRefsCmdErr != nil {
		gitErr := parseGitError(out)
		if gitErr != "" {
			return nil, errors.Errorf("git bundle list-heads failed: %s", gitErr)
		}

		return nil, errors.Wrap(bundleRefsCmdErr, "git bundle list-heads failed")
	}

	refs := generateMapFromRefsCmdOutput(out)

	return refs, nil
}

func dirHasBundles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}

	for _, entry := range entries {
		name := entry.Name()
		// Check for both regular and encrypted bundles
		if strings.HasSuffix(name, bundleExtension) ||
			strings.HasSuffix(name, bundleExtension+encryptedBundleExtension) {
			return true
		}
	}

	return false
}

// lfsArchiveExistsForLatestBundle checks if an LFS archive exists for the latest bundle
func lfsArchiveExistsForLatestBundle(backupPath, repoName string) (bool, error) {
	// Get the latest bundle path to extract its timestamp
	latestBundlePath, err := getLatestBundlePath(backupPath)
	if err != nil {
		return false, fmt.Errorf("failed to get latest bundle path: %w", err)
	}

	// Extract timestamp from bundle filename
	bundleBasename := filepath.Base(latestBundlePath)

	timestamp, err := getTimeStampPartFromFileName(bundleBasename)
	if err != nil {
		return false, fmt.Errorf("failed to extract timestamp from bundle name: %w", err)
	}

	// Construct expected LFS archive filename (plain or age-encrypted)
	timestampStr := fmt.Sprintf("%014d", timestamp)
	expectedLFSArchive := repoName + "." + timestampStr + lfsArchiveExtension
	expectedLFSPath := filepath.Join(backupPath, expectedLFSArchive)
	expectedEncryptedLFSPath := expectedLFSPath + encryptedBundleExtension

	if _, err = os.Stat(expectedLFSPath); err == nil {
		return true, nil
	}
	if !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to check LFS archive existence: %w", err)
	}

	if _, err = os.Stat(expectedEncryptedLFSPath); err == nil {
		return true, nil
	}
	if !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to check encrypted LFS archive existence: %w", err)
	}

	return false, nil
}

func getLatestBundleRefs(ctx context.Context, backupPath, passphrase string) (gitRefs, error) {
	files, err := getBundleFiles(backupPath)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	path := filepath.Join(backupPath, files[len(files)-1].info.Name())
	if !isEncryptedBundle(path) {
		// An encryption transition must not be skipped.
		if passphrase != "" {
			return nil, nil
		}

		return verifiedBundleRefs(ctx, path)
	}
	if passphrase == "" {
		return nil, errors.New("encrypted bundle found but no passphrase provided")
	}
	manifest, err := readBundleManifestWithPassphrase(path, passphrase)
	if err == nil && manifest != nil && manifest.EncryptedHash != "" && len(manifest.GitRefs) > 0 {
		if err := checkEncryptedHash(path, manifest); err != nil {
			return nil, err
		}

		return manifest.GitRefs, nil
	}

	// Legacy manifests have no ciphertext digest. Missing or unreadable
	// manifests can also be recovered by checking the bundle itself.
	dir, err := os.MkdirTemp("", "bundle-decrypt-*")
	if err != nil {
		return nil, fmt.Errorf("create decryption directory: %w", err)
	}
	defer os.RemoveAll(dir)
	plain := filepath.Join(dir, "backup.bundle")
	if err := decryptFile(path, plain, passphrase); err != nil {
		return nil, fmt.Errorf("failed to decrypt bundle: %w", err)
	}

	return verifiedBundleRefs(ctx, plain)
}

func checkEncryptedHash(path string, manifest *BundleManifest) error {
	digest, err := getSHA2Hash(path)
	if err != nil {
		return err
	}
	if manifest.EncryptedHash != hex.EncodeToString(digest) {
		return errors.New("encrypted bundle checksum mismatch")
	}

	return nil
}

// list-heads only reads the header. Check the pack payload as well so a
// truncated or corrupt bundle cannot be reused just because its refs still parse.
func verifiedBundleRefs(ctx context.Context, path string) (gitRefs, error) {
	refs, err := getBundleRefs(ctx, path)
	if err != nil {
		return nil, err
	}
	if err := verifyBundlePack(ctx, path); err != nil {
		return nil, fmt.Errorf("verify bundle: %w", err)
	}

	return refs, nil
}

func verifyBundlePack(ctx context.Context, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open bundle: %w", err)
	}
	defer file.Close()

	header, packOffset, err := readBundleHeader(file)
	if err != nil {
		return err
	}

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat bundle: %w", err)
	}

	hashSize := sha1.Size
	if bytes.Contains(header, []byte("@object-format=sha256")) {
		hashSize = sha256.Size
	}

	packLen := info.Size() - packOffset
	if packLen < int64(packHeaderSize+hashSize) {
		return errors.New("bundle pack is missing or truncated")
	}

	if _, err := file.Seek(packOffset, io.SeekStart); err != nil {
		return fmt.Errorf("seek bundle pack: %w", err)
	}

	packHeader := make([]byte, packHeaderSize)
	if _, err := io.ReadFull(file, packHeader); err != nil {
		return errors.New("bundle pack is missing or truncated")
	}
	if string(packHeader[:packMagicSize]) != "PACK" {
		return errors.New("bundle pack is missing or truncated")
	}
	objectCount := binary.BigEndian.Uint32(packHeader[packObjectCountOffset:packHeaderSize])
	if objectCount == 0 {
		return errors.New("bundle pack is missing or truncated")
	}

	if _, err := file.Seek(packOffset, io.SeekStart); err != nil {
		return fmt.Errorf("seek bundle pack: %w", err)
	}

	var hasher hash.Hash
	if hashSize == sha256.Size {
		hasher = sha256.New()
	} else {
		hasher = sha1.New() //nolint:gosec // G401: git pack checksums use SHA-1
	}
	if err := hashBundlePack(ctx, hasher, file, packLen-int64(hashSize)); err != nil {
		return err
	}

	trailer := make([]byte, hashSize)
	if _, err := io.ReadFull(file, trailer); err != nil {
		return errors.New("bundle pack is missing or truncated")
	}
	if !bytes.Equal(hasher.Sum(nil), trailer) {
		return errors.New("bundle pack checksum mismatch")
	}

	return nil
}

func hashBundlePack(ctx context.Context, hasher hash.Hash, file *os.File, n int64) error {
	buf := make([]byte, bundleReadBufferSize)
	remaining := n
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("hash bundle pack: %w", err)
		}

		chunk := int64(len(buf))
		if remaining < chunk {
			chunk = remaining
		}

		nr, err := io.ReadFull(file, buf[:chunk])
		if err != nil {
			return errors.New("bundle pack is missing or truncated")
		}
		if _, err := hasher.Write(buf[:nr]); err != nil {
			return fmt.Errorf("hash bundle pack: %w", err)
		}
		remaining -= int64(nr)
	}

	return nil
}

func readBundleHeader(file *os.File) ([]byte, int64, error) {
	var header []byte
	buf := make([]byte, bundleReadBufferSize)
	for {
		n, err := file.Read(buf)
		if n > 0 {
			header = append(header, buf[:n]...)
			if before, _, found := bytes.Cut(header, []byte("\n\n")); found {
				end := len(before) + bundleHeaderSepSize

				return header[:end], int64(end), nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil, 0, errors.New("bundle header is truncated")
		}
		if err != nil {
			return nil, 0, fmt.Errorf("read bundle header: %w", err)
		}
	}
}

func createBundle(ctx context.Context, logLevel int, workingPath string, repo repository, encryptionPassphrase string) errors.E {
	return createBundleAt(ctx, logLevel, workingPath, repo, getTimestamp(), encryptionPassphrase)
}

func createBundleAt(ctx context.Context, logLevel int, workingPath string, repo repository, timestamp, encryptionPassphrase string) errors.E {
	objectsPath := filepath.Join(workingPath, "objects")

	dirs, readErr := os.ReadDir(objectsPath)
	if readErr != nil {
		return errors.Errorf("failed to read objectsPath: %s: %s", objectsPath, readErr)
	}

	emptyClone, err := isEmpty(ctx, workingPath)
	if err != nil {
		return errors.Errorf("failed to check if clone is empty: %s", err)
	}

	if len(dirs) == 2 && emptyClone {
		return errors.Errorf("%s is empty", repo.PathWithNameSpace)
	}

	backupFile := repo.Name + "." + timestamp + bundleExtension
	// Create bundle in working directory first
	workingBundlePath := filepath.Join(workingPath, backupFile)

	logger.Printf("creating bundle for: %s", repo.Name)

	bundleCmd := exec.CommandContext(ctx, "git", "bundle", "create", workingBundlePath, "--all")
	bundleCmd.Dir = workingPath

	var bundleOut bytes.Buffer

	bundleCmd.Stdout = &bundleOut
	bundleCmd.Stderr = &bundleOut

	startBundle := time.Now()

	if bundleErr := bundleCmd.Run(); bundleErr != nil {
		return errors.Errorf("failed to create bundle: %s: %s", repo.Name, bundleErr)
	}

	if logLevel > 0 {
		logger.Printf("git bundle create time for %s %s: %s", repo.Domain, repo.Name, time.Since(startBundle).String())
	}

	if _, err := verifiedBundleRefs(ctx, workingBundlePath); err != nil {
		return errors.Wrap(err, "checking new bundle")
	}
	if encryptionPassphrase == "" {
		return nil
	}
	if err := encryptFile(workingBundlePath, workingBundlePath+encryptedBundleExtension, encryptionPassphrase); err != nil {
		return errors.Wrap(err, "encrypt bundle")
	}
	if err := createBundleManifest(ctx, workingBundlePath, timestamp); err != nil {
		return errors.Wrap(err, "create bundle manifest")
	}
	manifest := strings.TrimSuffix(workingBundlePath, bundleExtension) + manifestExtension
	if err := encryptFile(manifest, manifest+encryptedBundleExtension, encryptionPassphrase); err != nil {
		return errors.Wrap(err, "encrypt bundle manifest")
	}
	if err := os.Remove(manifest); err != nil {
		return errors.Wrap(err, "remove plaintext manifest")
	}
	if err := os.Remove(workingBundlePath); err != nil {
		return errors.Wrap(err, "remove plaintext bundle")
	}

	return nil
}

func writeLFSArchive(ctx context.Context, logLevel int, workingPath, backupPath string, repo repository, timestamp, encryptionPassphrase string) errors.E {
	archiveFile := repo.Name + "." + timestamp + lfsArchiveExtension
	archiveFilePath := filepath.Join(backupPath, archiveFile)

	createErr := createDirIfAbsent(backupPath)
	if createErr != nil {
		return errors.Errorf("failed to create backup path: %s: %s", backupPath, createErr)
	}

	logger.Printf("creating git lfs archive for: %s", repo.Name)

	tarCmd := exec.CommandContext(ctx, "tar", "-czf", archiveFilePath, "lfs")
	tarCmd.Dir = workingPath

	var tarOut bytes.Buffer
	tarCmd.Stdout = &tarOut
	tarCmd.Stderr = &tarOut

	startTar := time.Now()

	if tarErr := tarCmd.Run(); tarErr != nil {
		tarErr = fmt.Errorf("repo name: %s: %s: %w", repo.Name, strings.TrimSpace(tarOut.String()), tarErr)

		return errors.Errorf("failed to create git lfs archive: %s: %s", repo.Name, tarErr)
	}

	if logLevel > 0 {
		logger.Printf("git lfs archive create time for %s %s: %s", repo.Domain, repo.Name, time.Since(startTar).String())
	}

	if encryptionPassphrase == "" {
		return nil
	}

	if err := encryptLFSArchive(archiveFilePath, archiveFilePath, timestamp, encryptionPassphrase); err != nil {
		return err
	}
	if err := os.Remove(archiveFilePath); err != nil {
		return errors.Wrap(err, "remove plaintext LFS archive")
	}

	return nil
}

// During migration source is a retained archive. Write only to staging.
func encryptLFSArchive(source, dest, timestamp, passphrase string) errors.E {
	if err := encryptFile(source, dest+encryptedBundleExtension, passphrase); err != nil {
		return errors.Wrap(err, "encrypt LFS archive")
	}
	if err := writeLFSManifest(source, dest, timestamp); err != nil {
		return errors.Wrap(err, "create LFS manifest")
	}
	manifest := strings.TrimSuffix(dest, lfsArchiveExtension) + lfsManifestExtension
	if err := encryptFile(manifest, manifest+encryptedBundleExtension, passphrase); err != nil {
		return errors.Wrap(err, "encrypt LFS manifest")
	}
	if err := os.Remove(manifest); err != nil {
		return errors.Wrap(err, "remove plaintext LFS manifest")
	}

	return nil
}

// renameBundleAsInvalid renames a bundle file with an invalid timestamp to have .invalid extension
// If the bundle is encrypted and has a manifest, the manifest is also renamed
func renameBundleAsInvalid(backupPath, bundleFileName string) error {
	oldPath := filepath.Join(backupPath, bundleFileName)
	newPath := oldPath + ".invalid"

	// Rename the bundle file
	if err := os.Rename(oldPath, newPath); err != nil {
		return fmt.Errorf("failed to rename bundle file: %w", err)
	}

	// Check if this is an encrypted bundle that might have a manifest
	if strings.HasSuffix(bundleFileName, bundleExtension+encryptedBundleExtension) {
		// Get the manifest filename by replacing .bundle.age with .manifest.age
		manifestName := strings.TrimSuffix(bundleFileName, bundleExtension+encryptedBundleExtension) + manifestExtension + encryptedBundleExtension
		manifestOldPath := filepath.Join(backupPath, manifestName)

		// Check if manifest exists
		if _, err := os.Stat(manifestOldPath); err == nil {
			// Manifest exists, rename it too
			manifestNewPath := manifestOldPath + ".invalid"
			if err := os.Rename(manifestOldPath, manifestNewPath); err != nil {
				logger.Printf("warning: failed to rename manifest file '%s': %s", manifestName, err)
				// Don't return error here as the bundle was already renamed
			}
		}
	}

	return nil
}

// cleanupInvalidBundles scans the backup directory and renames any bundles with invalid timestamps
// This ensures old invalid bundles don't cause issues during backup operations
func cleanupInvalidBundles(backupPath string) {
	// Check if directory exists
	if _, err := os.Stat(backupPath); os.IsNotExist(err) {
		return
	}

	// Read directory
	files, err := os.ReadDir(backupPath)
	if err != nil {
		return
	}

	for _, f := range files {
		if !f.Type().IsRegular() {
			continue
		}
		name := f.Name()

		// Skip already marked invalid files
		if strings.HasSuffix(name, ".invalid") {
			continue
		}

		// Check for both regular and encrypted bundles
		isBundleFile := strings.HasSuffix(name, bundleExtension)
		isEncryptedBundleFile := strings.HasSuffix(name, bundleExtension+encryptedBundleExtension)

		if !isBundleFile && !isEncryptedBundleFile {
			continue
		}

		// For encrypted bundles, we need to get the timestamp from the original bundle name
		bundleName := name
		if isEncryptedBundleFile {
			bundleName = getOriginalBundleName(name)
		}

		// Check if timestamp is valid
		_, err := timeStampFromBundleName(bundleName)
		if err != nil {
			// Bundle has invalid date - rename it
			logger.Printf("cleaning up bundle with invalid timestamp: %s", name)
			if renameErr := renameBundleAsInvalid(backupPath, name); renameErr != nil {
				logger.Printf("failed to rename invalid bundle '%s': %s", name, renameErr)
			}
		}
	}
}

func getBundleFiles(backupPath string) (bundleFiles, error) {
	files, err := os.ReadDir(backupPath)
	if err != nil {
		return nil, errors.Wrap(err, "backup path read failed")
	}

	var bfs bundleFiles

	for _, f := range files {
		if !f.Type().IsRegular() {
			continue
		}
		name := f.Name()
		// Skip already marked invalid files
		if strings.HasSuffix(name, ".invalid") {
			continue
		}

		// Check for both regular and encrypted bundles
		isBundleFile := strings.HasSuffix(name, bundleExtension)
		isEncryptedBundleFile := strings.HasSuffix(name, bundleExtension+encryptedBundleExtension)

		if !isBundleFile && !isEncryptedBundleFile {
			continue
		}

		var ts time.Time

		// For encrypted bundles, we need to get the timestamp from the original bundle name
		bundleName := name
		if isEncryptedBundleFile {
			bundleName = getOriginalBundleName(name)
		}

		ts, err = timeStampFromBundleName(bundleName)
		if err != nil {
			// Bundle has invalid date - rename it
			logger.Printf("bundle '%s' has invalid timestamp, marking as invalid: %s", name, err)
			if renameErr := renameBundleAsInvalid(backupPath, name); renameErr != nil {
				logger.Printf("failed to rename invalid bundle '%s': %s", name, renameErr)
				// Even if rename fails, skip this bundle to avoid blocking the process
			}

			continue
		}

		var info os.FileInfo

		info, err = f.Info()
		if err != nil {
			return nil, fmt.Errorf("failed to get info for file %s: %w", f.Name(), err)
		}

		bfs = append(bfs, bundleFile{
			info:    info,
			created: ts,
		})
	}

	sort.Sort(bfs)

	return bfs, nil
}

func pruneBackups(backupPath string, keep int) errors.E {
	files, err := getBundleFiles(backupPath)
	if err != nil {
		return errors.Wrap(err, "listing backups for retention")
	}
	if keep <= 0 || len(files) <= keep {
		return nil
	}
	for _, file := range files[:len(files)-keep] {
		if err := removeBundleSet(filepath.Join(backupPath, file.info.Name())); err != nil {
			return errors.Wrap(err, "pruning backup")
		}
	}

	return nil
}

// A snapshot is identified by repository, timestamp and encryption mode.
// Never sweep the directory or guess which snapshot an older, differently
// timestamped LFS archive belongs to.
func removeBundleSet(path string) error {
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove bundle: %w", err)
	}
	base := snapshotBase(path)
	suffix := ""
	if isEncryptedBundle(path) {
		suffix = encryptedBundleExtension
	}
	for _, ext := range []string{manifestExtension, lfsArchiveExtension, lfsManifestExtension} {
		companion := base + ext + suffix
		info, err := os.Lstat(companion)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect backup companion: %w", err)
		}
		if info.Mode().IsRegular() {
			if err := os.Remove(companion); err != nil {
				return fmt.Errorf("remove backup companion: %w", err)
			}
		}
	}

	return nil
}

type bundleFile struct {
	info    os.FileInfo
	created time.Time
}

type bundleFiles []bundleFile

func (b bundleFiles) Len() int {
	return len(b)
}

func (b bundleFiles) Less(i, j int) bool {
	if b[i].created.Equal(b[j].created) {
		return b[i].info.Name() < b[j].info.Name()
	}

	return b[i].created.Before(b[j].created)
}

func (b bundleFiles) Swap(i, j int) {
	b[i], b[j] = b[j], b[i]
}

func timeStampFromBundleName(i string) (time.Time, errors.E) {
	tokens := strings.Split(i, ".")
	if len(tokens) < minBundleFileNameTokens {
		return time.Time{}, errors.New("invalid bundle name")
	}

	sTime := tokens[len(tokens)-2]
	if len(sTime) != bundleTimestampChars {
		return time.Time{}, errors.Errorf("bundle '%s' has an invalid timestamp", i)
	}

	return timeStampToTime(sTime)
}

func getTimeStampPartFromFileName(name string) (int, error) {
	// Handle encrypted bundles by removing .age extension first
	originalName := name
	if isEncryptedBundle(name) {
		originalName = getOriginalBundleName(name)
	}

	if strings.Count(originalName, ".") >= minBundleFileNameTokens-1 {
		parts := strings.Split(originalName, ".")

		strTimestamp := parts[len(parts)-2]

		l, err := strconv.Atoi(strTimestamp)
		if err != nil {
			return 0, fmt.Errorf("invalid timestamp '%s': %w", name, err)
		}

		return l, nil
	}

	return 0, fmt.Errorf("filename '%s' does not match bundle format <repo-name>.<timestamp>.bundle",
		name)
}

func filesIdentical(path1, path2 string) bool {
	// First check if file sizes are same
	latestBundleSize := getFileSize(path1)
	previousBundleSize := getFileSize(path2)

	// If sizes are different, files are definitely not identical
	if latestBundleSize != previousBundleSize {
		return false
	}

	// Fall back to computing hashes directly
	latestBundleHash, latestHashErr := getSHA2Hash(path1)
	if latestHashErr != nil {
		logger.Printf("failed to get sha2 hash for: %s", path1)

		return false
	}

	previousBundleHash, previousHashErr := getSHA2Hash(path2)
	if previousHashErr != nil {
		logger.Printf("failed to get sha2 hash for: %s", path2)

		return false
	}

	return reflect.DeepEqual(latestBundleHash, previousBundleHash)
}

// Compare only against the exact snapshot selected before starting this
// backup. A stale manifest must never cause a fresh bundle to be discarded.
func checkBundleIsDuplicate(current, previous, passphrase string) (duplicate, replace bool, err error) {
	if previous == "" {
		return false, false, nil
	}
	if !isEncryptedBundle(current) {
		return !isEncryptedBundle(previous) && filesIdentical(current, previous), false, nil
	}
	if !isEncryptedBundle(previous) {
		same, err := compareEncryptedWithPlain(current, previous, passphrase)

		return same, same, err
	}
	old, err := readBundleManifestWithPassphrase(previous, passphrase)
	if err != nil {
		logger.Printf("previous manifest unavailable, keeping new backup: %s", err)

		return false, false, nil
	}
	if old == nil || old.BundleHash == "" || old.EncryptedHash == "" {
		return false, false, nil
	}
	if hashErr := checkEncryptedHash(previous, old); hashErr != nil {
		logger.Printf("previous encrypted bundle failed integrity check, keeping new backup: %s", hashErr)

		return false, false, nil
	}
	fresh, err := readBundleManifestWithPassphrase(current, passphrase)
	if err != nil {
		return false, false, err
	}

	return fresh != nil && fresh.BundleHash == old.BundleHash, false, nil
}

func getSHA2Hash(filePath string) ([]byte, error) {
	var result []byte

	file, err := os.Open(filePath)
	if err != nil {
		return result, errors.Wrap(err, "failed to open file")
	}

	defer func() {
		if err = file.Close(); err != nil {
			logger.Printf("warn: failed to close: %s", filePath)
		}
	}()

	hash := sha256.New()
	if _, err = io.Copy(hash, file); err != nil {
		return result, errors.Wrap(err, "failed to get hash")
	}

	return hash.Sum(result), nil
}

func getFileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		logger.Println(err)

		return 0
	}

	return fi.Size()
}

// BundleManifest represents the metadata for a bundle
type BundleManifest struct {
	CreationTime  string            `json:"creation_time"`
	BundleHash    string            `json:"bundle_hash"`
	EncryptedHash string            `json:"encrypted_hash,omitempty"`
	BundleFile    string            `json:"bundle_file"`
	GitRefs       map[string]string `json:"git_refs"`
}

// readBundleManifestWithPassphrase reads a bundle manifest file, decrypting if necessary
func readBundleManifestWithPassphrase(bundlePath, passphrase string) (*BundleManifest, error) {
	var manifestPath string

	// Handle encrypted bundles
	if isEncryptedBundle(bundlePath) {
		// For encrypted bundles, the manifest is also encrypted
		originalBundlePath := getOriginalBundleName(bundlePath)
		manifestPath = strings.TrimSuffix(originalBundlePath, bundleExtension) + manifestExtension + encryptedBundleExtension
	} else {
		// For regular bundles
		manifestPath = strings.TrimSuffix(bundlePath, bundleExtension) + manifestExtension
	}

	// Check if manifest file exists
	if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
		return nil, nil // No manifest file exists
	}

	var manifestData []byte
	var err error

	// If it's an encrypted manifest, decrypt it first
	//nolint:nestif // decrypt-vs-plain branches share one unmarshal path below
	if strings.HasSuffix(manifestPath, encryptedBundleExtension) {
		if passphrase == "" {
			return nil, nil // Can't decrypt without passphrase
		}

		// Create temporary file for decrypted manifest
		tempFile, err := os.CreateTemp("", "decrypted-manifest-*.json")
		if err != nil {
			return nil, fmt.Errorf("failed to create temp file: %w", err)
		}
		tempPath := tempFile.Name()
		tempFile.Close()
		defer os.Remove(tempPath)

		// Decrypt the manifest
		if err := decryptFile(manifestPath, tempPath, passphrase); err != nil {
			return nil, fmt.Errorf("failed to decrypt manifest: %w", err)
		}

		// Read the decrypted manifest
		manifestData, err = os.ReadFile(tempPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read decrypted manifest: %w", err)
		}
	} else {
		// Read the manifest file directly
		manifestData, err = os.ReadFile(manifestPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read manifest file: %w", err)
		}
	}

	// Unmarshal the JSON
	var manifest BundleManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return nil, fmt.Errorf("failed to unmarshal manifest: %w", err)
	}

	return &manifest, nil
}

// createBundleManifest creates a manifest file for the bundle with metadata
func createBundleManifest(ctx context.Context, bundlePath, timestamp string) error {
	// Get the hash of the bundle file
	hashBytes, err := getSHA2Hash(bundlePath)
	if err != nil {
		return fmt.Errorf("failed to get bundle hash: %w", err)
	}
	hashStr := hex.EncodeToString(hashBytes)

	// Get git refs from the bundle
	refs, err := getBundleRefs(ctx, bundlePath)
	if err != nil {
		return fmt.Errorf("failed to get bundle refs: %w", err)
	}

	// Parse timestamp to get creation time
	creationTime, err := timeStampToTime(timestamp)
	if err != nil {
		return fmt.Errorf("failed to parse timestamp: %w", err)
	}

	// Create manifest struct
	manifest := BundleManifest{
		CreationTime: creationTime.Format(time.RFC3339),
		BundleHash:   hashStr,
		BundleFile:   filepath.Base(bundlePath),
		GitRefs:      refs,
	}

	// Bind the cached refs to the exact bytes stored on disk.
	if digest, hashErr := getSHA2Hash(bundlePath + encryptedBundleExtension); hashErr == nil {
		manifest.EncryptedHash = hex.EncodeToString(digest)
	} else if !errors.Is(hashErr, os.ErrNotExist) {
		return fmt.Errorf("hash encrypted bundle: %w", hashErr)
	}
	// Marshal to JSON
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}

	// Write manifest file
	manifestPath := strings.TrimSuffix(bundlePath, bundleExtension) + ".manifest"
	if err := os.WriteFile(manifestPath, manifestJSON, 0o600); err != nil { //nolint:mnd // 0o600 is secure file permission
		return fmt.Errorf("failed to write manifest file: %w", err)
	}

	logger.Printf("created manifest: %s", filepath.Base(manifestPath))

	return nil
}

// LFSManifest represents the metadata for an LFS archive
type LFSManifest struct {
	CreationTime string `json:"creation_time"`
	ArchiveHash  string `json:"archive_hash"`
	ArchiveFile  string `json:"archive_file"`
}

// createLFSManifest creates a manifest file for the LFS archive with metadata
func createLFSManifest(archivePath, timestamp string) error {
	return writeLFSManifest(archivePath, archivePath, timestamp)
}

func writeLFSManifest(source, archivePath, timestamp string) error {
	// Get the hash of the archive file
	hashBytes, err := getSHA2Hash(source)
	if err != nil {
		return fmt.Errorf("failed to get archive hash: %w", err)
	}
	hashStr := hex.EncodeToString(hashBytes)

	// Parse timestamp to get creation time
	creationTime, err := timeStampToTime(timestamp)
	if err != nil {
		return fmt.Errorf("failed to parse timestamp: %w", err)
	}

	// Create manifest struct
	manifest := LFSManifest{
		CreationTime: creationTime.Format(time.RFC3339),
		ArchiveHash:  hashStr,
		ArchiveFile:  filepath.Base(archivePath),
	}

	// Marshal to JSON
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}

	// Distinct from bundle manifests (.manifest) so encrypting an LFS archive that
	// reuses a bundle timestamp cannot overwrite the bundle manifest.
	manifestPath := strings.TrimSuffix(archivePath, lfsArchiveExtension) + lfsManifestExtension
	if err := os.WriteFile(manifestPath, manifestJSON, 0o600); err != nil { //nolint:mnd // 0o600 is secure file permission
		return fmt.Errorf("failed to write manifest file: %w", err)
	}

	logger.Printf("created LFS manifest: %s", filepath.Base(manifestPath))

	return nil
}
