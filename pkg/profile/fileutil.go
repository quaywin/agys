package profile

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/quaywin/agys/pkg/fsutil"
)

// ExpandTilde expands a leading ~/ or ~ in a path with the real user home directory.
func ExpandTilde(path string) string {
	if path == "" {
		return ""
	}
	if path == "~" {
		if realHome, err := GetRealUserHome(); err == nil {
			return realHome
		}
		return path
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		if realHome, err := GetRealUserHome(); err == nil {
			return filepath.Join(realHome, path[2:])
		}
	}
	return path
}

// WriteFileAtomic writes data to a temporary file in the same target directory
// and then renames it atomically to the target filename.
func WriteFileAtomic(filename string, data []byte, perm os.FileMode) error {
	return fsutil.WriteFileAtomic(filename, data, perm)
}

// WriteFileAtomicNoSync writes data to a temporary file and renames it atomically without calling fsync.
func WriteFileAtomicNoSync(filename string, data []byte, perm os.FileMode) error {
	return fsutil.WriteFileAtomicNoSync(filename, data, perm)
}
