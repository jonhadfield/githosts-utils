package githosts

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitlab.com/tozd/go/errors"
)

// Keep timestamps increasing even when two runs finish within a second.
func nextSnapshot(dir string) (previous, timestamp string, err errors.E) {
	files, readErr := getBundleFiles(dir)
	if readErr != nil {
		return "", "", errors.Wrap(readErr, "list existing bundles")
	}

	timestamp = getTimestamp()

	if len(files) > 0 {
		last := files[len(files)-1]

		previous = filepath.Join(dir, last.info.Name())
		if timestamp <= last.created.Format(timeStampFormat) {
			timestamp = last.created.Add(time.Second).Format(timeStampFormat)
		}
	}

	return previous, timestamp, nil
}

func snapshotBase(bundle string) string {
	return strings.TrimSuffix(getOriginalBundleName(bundle), bundleExtension)
}

// Publish the bundle last so a failed run never becomes the latest
// snapshot. Serialise writers of the same snapshot during the destination
// checks and renames, including on volumes without hard links.
func publishSnapshot(bundle, destination string, withBundle, withLFS bool) (result errors.E) {
	if !withBundle && !withLFS {
		return nil
	}

	lock := filepath.Join(destination, "."+filepath.Base(snapshotBase(bundle))+".publishing")
	if err := os.Mkdir(lock, backupDirMode); err != nil {
		return errors.Wrap(err, "reserve backup timestamp")
	}

	defer func() {
		if err := os.Remove(lock); err != nil {
			result = errors.Join(result, errors.Wrap(err, "release backup timestamp"))
		}
	}()

	var names []string

	suffix := ""
	if isEncryptedBundle(bundle) {
		suffix = encryptedBundleExtension
	}

	base := snapshotBase(bundle)

	if withLFS {
		if suffix != "" {
			names = append(names, base+lfsManifestExtension+suffix)
		}

		names = append(names, base+lfsArchiveExtension+suffix)
	}

	if withBundle {
		if suffix != "" {
			names = append(names, base+manifestExtension+suffix)
		}

		names = append(names, bundle)
	}

	var published []string

	defer func() {
		if result == nil {
			return
		}

		for _, path := range published {
			if err := os.Remove(path); err != nil {
				result = errors.Join(result, errors.Wrap(err, "roll back publication"))
			}
		}
	}()

	for _, src := range names {
		target := filepath.Join(destination, filepath.Base(src))
		if _, err := os.Lstat(target); err == nil {
			return errors.Errorf("publish backup: destination already exists: %s", target)
		} else if !os.IsNotExist(err) {
			return errors.Wrap(err, "inspect publication destination")
		}

		if err := os.Rename(src, target); err != nil {
			return errors.Wrap(err, "publish backup")
		}

		published = append(published, target)
	}

	return nil
}

// Preserve an existing LFS archive during conversion even if LFS fetching
// is disabled on this run. Never remove its only copy before publication.
func migrateLFS(previous, bundle, timestamp, passphrase string) (bool, errors.E) {
	source := snapshotBase(previous) + lfsArchiveExtension

	info, err := os.Lstat(source)
	if os.IsNotExist(err) {
		return false, nil
	}

	if err != nil {
		return false, errors.Wrap(err, "inspect existing LFS archive")
	}

	if !info.Mode().IsRegular() {
		return false, errors.New("expected a regular LFS archive")
	}

	dest := snapshotBase(bundle) + lfsArchiveExtension

	return true, encryptLFSArchive(source, dest, timestamp, passphrase)
}

func stagedBundle(dir, name, timestamp, passphrase string) string {
	path := filepath.Join(dir, fmt.Sprintf("%s.%s%s", name, timestamp, bundleExtension))
	if passphrase != "" {
		path += encryptedBundleExtension
	}

	return path
}
