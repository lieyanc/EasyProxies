package config

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
)

const DefaultFilePerm os.FileMode = 0o600

var (
	fileWriteLocks sync.Map
	renameFileFn   = os.Rename
	syncDirFn      = syncDir
)

func getPathMutex(path string) *sync.Mutex {
	key := filepath.Clean(path)
	mu, _ := fileWriteLocks.LoadOrStore(key, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// resolveTargetPath resolves symlinks so atomic replacement updates the target
// file instead of replacing the symlink itself with a regular file.
func resolveTargetPath(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return path, nil
		}
		return "", fmt.Errorf("lstat %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return path, nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	// Dangling symlink: resolve relative link target so we can create it cleanly.
	linkTarget, readErr := os.Readlink(path)
	if readErr != nil {
		return "", fmt.Errorf("readlink %s: %w", path, readErr)
	}
	if !filepath.IsAbs(linkTarget) {
		linkTarget = filepath.Join(filepath.Dir(path), linkTarget)
	}
	return filepath.Clean(linkTarget), nil
}

// WriteFileAtomic writes data to path using exclusive locking (in-process mutex
// + OS flock) and atomic same-directory CreateTemp -> Chmod(perm) -> Write ->
// Sync -> Close -> Rename -> SyncDir.
//
// When path is a symlink, the resolved target is updated while keeping the
// symlink intact. When atomic rename fails due to a single-file bind mount
// (e.g. Docker `-v ./config.yaml:/app/config.yaml` yielding EBUSY/EXDEV, or an
// unwritable parent directory with a writable mounted file), it logs a warning
// and falls back safely to a locked in-place write.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = DefaultFilePerm
	}
	targetPath, err := resolveTargetPath(path)
	if err != nil {
		return err
	}

	mu := getPathMutex(targetPath)
	mu.Lock()
	defer mu.Unlock()

	dir := filepath.Dir(targetPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			// If parent directory cannot be created/modified because of a mounted
			// file inside a read-only dir, check whether target itself exists.
			if !(isDirUnwritable(err) && regularFileExists(targetPath)) {
				return fmt.Errorf("create directory: %w", err)
			}
		}
	}

	// Acquire cross-process flock on a sidecar lock file in the same directory
	// so mutual exclusion holds across atomic os.Rename inode swaps.
	lockPath := filepath.Join(dir, "."+filepath.Base(targetPath)+".lock")
	lockF, lockErr := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if lockErr != nil {
		if isDirUnwritable(lockErr) && regularFileExists(targetPath) {
			log.Printf("config: warning: parent directory for %s is not writable (%v); falling back to locked in-place write", targetPath, lockErr)
			return writeInPlaceLockedFallback(targetPath, data, perm)
		}
		return fmt.Errorf("open lock file: %w", lockErr)
	}
	defer lockF.Close()
	if err := lockFile(lockF); err != nil {
		return fmt.Errorf("lock file: %w", err)
	}
	defer unlockFile(lockF)

	tmpFile, err := os.CreateTemp(dir, "."+filepath.Base(targetPath)+".tmp-*")
	if err != nil {
		if isDirUnwritable(err) && regularFileExists(targetPath) {
			log.Printf("config: warning: cannot create temp file in %s (%v); falling back to locked in-place write", dir, err)
			return writeInPlaceLockedFallback(targetPath, data, perm)
		}
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	n, err := tmpFile.Write(data)
	if err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if n != len(data) {
		_ = tmpFile.Close()
		return io.ErrShortWrite
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := renameFileFn(tmpPath, targetPath); err != nil {
		if isMountBusyOrCrossDevice(err) && regularFileExists(targetPath) {
			_ = os.Remove(tmpPath)
			log.Printf("config: warning: atomic rename failed for %s (%v); falling back to locked in-place write (likely a bind-mounted file)", targetPath, err)
			return writeInPlaceLockedFallback(targetPath, data, perm)
		}
		return fmt.Errorf("rename temp file: %w", err)
	}
	renamed = true

	if err := syncDirFn(dir); err != nil {
		log.Printf("config: warning: file committed to %s but directory sync failed: %v", targetPath, err)
	}
	return nil
}

// writeInPlaceLockedFallback is used ONLY when atomic same-directory rename is
// impossible (such as Docker single-file bind mounts returning EBUSY/EXDEV).
func writeInPlaceLockedFallback(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_RDWR, perm)
	if err != nil {
		return fmt.Errorf("open mounted file for fallback write: %w", err)
	}
	defer f.Close()

	if err := lockFile(f); err != nil {
		return fmt.Errorf("lock mounted file: %w", err)
	}
	defer unlockFile(f)

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek mounted file: %w", err)
	}
	n, err := f.Write(data)
	if err != nil {
		return fmt.Errorf("write mounted file: %w", err)
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	if err := f.Truncate(int64(len(data))); err != nil {
		return fmt.Errorf("resize mounted file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync mounted file: %w", err)
	}
	if err := f.Chmod(perm); err != nil {
		log.Printf("config: warning: could not set mode %#o on %s: %v", perm, path, err)
	}
	return nil
}

func regularFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// secureFilePermissions best-effort tightens path to mode without failing startup
// on read-only, foreign-owned, or non-POSIX filesystems.
func secureFilePermissions(path string, mode os.FileMode, label string) {
	if err := os.Chmod(path, mode); err == nil {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		log.Printf("config: warning: cannot inspect %s permissions (%s): %v", label, path, err)
		return
	}
	if current := info.Mode().Perm(); current&^mode == 0 {
		return
	}
	log.Printf("config: warning: %s (%s) has mode %#o and could not be tightened to %#o; restrict permissions manually",
		label, path, info.Mode().Perm(), mode)
}
