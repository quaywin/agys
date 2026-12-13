package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
)

// WriteFileAtomic writes data to a temporary file in the same target directory,
// fsyncs it, and renames it atomically to filename.
func WriteFileAtomic(filename string, data []byte, perm os.FileMode) error {
	return writeFileAtomic(filename, data, perm, true)
}

// WriteFileAtomicNoSync writes data to a temporary file and renames it atomically without calling fsync.
// Ideal for high-frequency or ephemeral metadata caches to avoid disk I/O blocking.
func WriteFileAtomicNoSync(filename string, data []byte, perm os.FileMode) error {
	return writeFileAtomic(filename, data, perm, false)
}

func writeFileAtomic(filename string, data []byte, perm os.FileMode, sync bool) error {
	dir := filepath.Dir(filename)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	tmpFile, err := os.CreateTemp(dir, ".agys-tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary file in %s: %w", dir, err)
	}
	tmpName := tmpFile.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to write data to temporary file %s: %w", tmpName, err)
	}

	if sync {
		if err := tmpFile.Sync(); err != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("failed to sync temporary file %s: %w", tmpName, err)
		}
	}

	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temporary file %s: %w", tmpName, err)
	}

	if err := os.Chmod(tmpName, perm); err != nil {
		return fmt.Errorf("failed to set permissions on temporary file %s: %w", tmpName, err)
	}

	if err := os.Rename(tmpName, filename); err != nil {
		return fmt.Errorf("failed to atomically rename %s to %s: %w", tmpName, filename, err)
	}

	return nil
}
