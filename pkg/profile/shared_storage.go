package profile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	// IsolatedHistoryEnvVar opts out of default shared conversation history when set to "1".
	IsolatedHistoryEnvVar = "AGYS_ISOLATED_HISTORY"
	storageConfigFilename = "storage.json"
)

// SharedHistorySubdirs lists the UUID-scoped antigravity-cli subdirectories shared across profiles by default.
// Single-file indexes (conversation_summaries.db, history.jsonl, jetbox_summaries_proto.pb) and auth/daemon state stay isolated per profile.
var SharedHistorySubdirs = []string{
	"conversations",
	"brain",
	"annotations",
	"presence",
	"media_cas",
}

// StorageConfig stores persistent shared-storage preferences at ~/.agys/storage.json.
type StorageConfig struct {
	SharedHistory *bool  `json:"shared_history,omitempty"`
	SharedDir     string `json:"shared_dir,omitempty"`
}

// ProfileStorageStatus summarizes a single profile's conversation-storage linkage state.
type ProfileStorageStatus struct {
	Profile       string
	SharedCount   int
	LocalDirs     []string
	BrokenLinks   []string
	CustomLinks   []string
	MissingCount  int
	ActiveWarning bool
}

// SharedMigrationResult summarizes moving a profile's local history dirs into shared storage.
type SharedMigrationResult struct {
	Profile     string
	MovedDirs   []string
	MovedItems  int
	MergedItems int
	SkippedDirs []string
	DryRun      bool
}

// SharedMoveResult summarizes relocating the shared history directory to a new destination.
type SharedMoveResult struct {
	OldDir          string
	NewDir          string
	BytesMoved      int64
	FilesMoved      int
	RelinkedCount   int
	DryRun          bool
	UpdatedProfiles []string
}

// GetStorageConfigPath returns the absolute path to ~/.agys/storage.json (or $AGYS_DIR/storage.json).
func GetStorageConfigPath() (string, error) {
	agysDir, err := GetAgysDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(agysDir, storageConfigFilename), nil
}

// LoadStorageConfig reads ~/.agys/storage.json. Returns an empty config (default shared enabled) if missing.
func LoadStorageConfig() (*StorageConfig, error) {
	cfgPath, err := GetStorageConfigPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(cfgPath)
	if os.IsNotExist(err) {
		return &StorageConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read storage config: %w", err)
	}
	var cfg StorageConfig
	if len(strings.TrimSpace(string(data))) == 0 {
		return &StorageConfig{}, nil
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse storage config %s: %w", cfgPath, err)
	}
	return &cfg, nil
}

// SaveStorageConfig atomically writes ~/.agys/storage.json under the global agys file lock.
func SaveStorageConfig(cfg *StorageConfig) error {
	if cfg == nil {
		cfg = &StorageConfig{}
	}
	return WithFileLock(context.Background(), func() error {
		cfgPath, err := GetStorageConfigPath()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
			return err
		}
		data, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return err
		}
		return WriteFileAtomic(cfgPath, append(data, '\n'), 0600)
	})
}

// isSharedHistoryEnabledFromConfig computes whether shared history is enabled given an already-loaded config.
func isSharedHistoryEnabledFromConfig(cfg *StorageConfig) bool {
	if os.Getenv(IsolatedHistoryEnvVar) == "1" {
		return false
	}
	if cfg == nil || cfg.SharedHistory == nil {
		return true
	}
	return *cfg.SharedHistory
}

func sharedHistoryDirFromConfig(cfg *StorageConfig, agysDir string) (string, bool) {
	if cfg != nil && strings.TrimSpace(cfg.SharedDir) != "" {
		return filepath.Clean(ExpandTilde(strings.TrimSpace(cfg.SharedDir))), true
	}
	return filepath.Join(agysDir, "shared", "antigravity-cli"), false
}

// IsSharedHistoryEnabled reports whether profiles should link UUID-scoped history dirs to the shared store.
// Defaults to true unless AGYS_ISOLATED_HISTORY=1 or storage.json explicitly sets shared_history=false.
func IsSharedHistoryEnabled() bool {
	if os.Getenv(IsolatedHistoryEnvVar) == "1" {
		return false
	}
	cfg, err := LoadStorageConfig()
	if err != nil {
		return true
	}
	return isSharedHistoryEnabledFromConfig(cfg)
}

// GetSharedHistoryDirWithSource returns the shared antigravity-cli directory path and whether it is a custom path.
func GetSharedHistoryDirWithSource() (string, bool, error) {
	cfg, err := LoadStorageConfig()
	if err != nil {
		cfg = nil
	}
	agysDir, err := GetAgysDir()
	if err != nil {
		return "", false, err
	}
	dir, isCustom := sharedHistoryDirFromConfig(cfg, agysDir)
	return dir, isCustom, nil
}

// GetSharedHistoryDir returns the resolved shared antigravity-cli directory path.
func GetSharedHistoryDir() (string, error) {
	dir, _, err := GetSharedHistoryDirWithSource()
	return dir, err
}

// SameRealPath reports whether paths a and b resolve to the same physical filesystem location.
func SameRealPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ra := resolvePathBestEffort(a)
	rb := resolvePathBestEffort(b)
	return filepath.Clean(ra) == filepath.Clean(rb)
}

func resolvePathBestEffort(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	// Resolve deepest existing ancestor so non-existent leaf names still match across symlinked parents.
	var tail []string
	curr := clean
	for {
		parent := filepath.Dir(curr)
		if parent == curr {
			return clean
		}
		tail = append([]string{filepath.Base(curr)}, tail...)
		curr = parent
		if resolved, err := filepath.EvalSymlinks(curr); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func isAgysManagedSharedTarget(target, agysDir, currentSharedDir string) bool {
	cleanTarget := filepath.Clean(target)
	for _, sub := range SharedHistorySubdirs {
		if cleanTarget == filepath.Join(currentSharedDir, sub) {
			return true
		}
	}
	defaultSharedPrefix := filepath.Join(agysDir, "shared") + string(filepath.Separator)
	return strings.HasPrefix(cleanTarget, defaultSharedPrefix)
}

// EnsureSharedHistory ensures missing UUID-scoped history dirs in profileDir symlink to the shared store.
// Existing real directories are NEVER overwritten or deleted passively; use MigrateProfileToSharedHistory instead.
func EnsureSharedHistory(profileDir string) error {
	if profileDir == "" || os.Getenv(IsolatedHistoryEnvVar) == "1" {
		return nil
	}
	cfg, _ := LoadStorageConfig()
	if !isSharedHistoryEnabledFromConfig(cfg) {
		return nil
	}
	agysDir, err := GetAgysDir()
	if err != nil {
		return err
	}
	sharedDir, isCustom := sharedHistoryDirFromConfig(cfg, agysDir)
	cliDir := filepath.Join(profileDir, ".gemini", "antigravity-cli")

	// Fast path: skip all MkdirAll calls when every symlink already points to the expected target.
	allLinked := true
	for _, sub := range SharedHistorySubdirs {
		linkPath := filepath.Join(cliDir, sub)
		target := filepath.Join(sharedDir, sub)
		info, lerr := os.Lstat(linkPath)
		if lerr != nil || info.Mode()&os.ModeSymlink == 0 {
			allLinked = false
			break
		}
		existingTarget, rerr := os.Readlink(linkPath)
		if rerr != nil || filepath.Clean(existingTarget) != filepath.Clean(target) {
			allLinked = false
			break
		}
	}
	if allLinked {
		if isCustom {
			if info, statErr := os.Stat(sharedDir); statErr != nil || !info.IsDir() {
				return fmt.Errorf("shared history directory %s is unavailable (is the target volume mounted?)", sharedDir)
			}
		}
		return nil
	}

	if isCustom {
		info, statErr := os.Stat(sharedDir)
		if statErr != nil || !info.IsDir() {
			return fmt.Errorf("shared history directory %s is unavailable (is the target volume mounted?)", sharedDir)
		}
	} else {
		if err := os.MkdirAll(sharedDir, 0700); err != nil {
			return fmt.Errorf("failed to create shared history directory %s: %w", sharedDir, err)
		}
	}

	if err := os.MkdirAll(cliDir, 0700); err != nil {
		return err
	}

	for _, sub := range SharedHistorySubdirs {
		target := filepath.Join(sharedDir, sub)
		linkPath := filepath.Join(cliDir, sub)
		info, lerr := os.Lstat(linkPath)
		if os.IsNotExist(lerr) {
			if err := os.MkdirAll(target, 0700); err != nil {
				return fmt.Errorf("failed to create shared history subdir %s: %w", target, err)
			}
			if err := os.Symlink(target, linkPath); err != nil {
				return fmt.Errorf("failed to link %s -> %s: %w", linkPath, target, err)
			}
			continue
		}
		if lerr != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			existingTarget, rerr := os.Readlink(linkPath)
			if rerr == nil && filepath.Clean(existingTarget) == filepath.Clean(target) {
				if err := os.MkdirAll(target, 0700); err != nil {
					return fmt.Errorf("failed to create shared history subdir %s: %w", target, err)
				}
				continue
			}
			if rerr == nil && isAgysManagedSharedTarget(existingTarget, agysDir, sharedDir) {
				if err := os.MkdirAll(target, 0700); err != nil {
					return fmt.Errorf("failed to create shared history subdir %s: %w", target, err)
				}
				_ = os.Remove(linkPath)
				_ = os.Symlink(target, linkPath)
			}
			continue
		}
		// Existing real directory: leave untouched during passive sync.
	}
	return nil
}

// IsProfileUsingSharedHistory reports whether profileName's brain directory resolves to the configured shared store.
func IsProfileUsingSharedHistory(profileName string) bool {
	if profileName == "" || !IsSharedHistoryEnabled() {
		return false
	}
	pDir, err := GetProfileDir(profileName)
	if err != nil {
		return false
	}
	sharedDir, err := GetSharedHistoryDir()
	if err != nil {
		return false
	}
	return SameRealPath(
		filepath.Join(pDir, ".gemini", "antigravity-cli", "brain"),
		filepath.Join(sharedDir, "brain"),
	)
}

// GetProfileStorageStatus inspects a profile's shared history linkage and checks for recent DB activity.
func GetProfileStorageStatus(profileName string) (*ProfileStorageStatus, error) {
	sharedDir, err := GetSharedHistoryDir()
	if err != nil {
		return nil, err
	}
	return getProfileStorageStatusForSharedDir(profileName, sharedDir)
}

// GetAllProfilesStorageStatus inspects all given profiles loading storage.json only once.
func GetAllProfilesStorageStatus(profiles []string) (map[string]*ProfileStorageStatus, string, bool, error) {
	cfg, _ := LoadStorageConfig()
	agysDir, err := GetAgysDir()
	if err != nil {
		return nil, "", false, err
	}
	sharedDir, isCustom := sharedHistoryDirFromConfig(cfg, agysDir)
	out := make(map[string]*ProfileStorageStatus, len(profiles))
	for _, p := range profiles {
		st, stErr := getProfileStorageStatusForSharedDir(p, sharedDir)
		if stErr == nil {
			out[p] = st
		}
	}
	return out, sharedDir, isCustom, nil
}

func getProfileStorageStatusForSharedDir(profileName, sharedDir string) (*ProfileStorageStatus, error) {
	pDir, err := GetProfileDir(profileName)
	if err != nil {
		return nil, err
	}
	cliDir := filepath.Join(pDir, ".gemini", "antigravity-cli")
	status := &ProfileStorageStatus{Profile: profileName}

	for _, sub := range SharedHistorySubdirs {
		linkPath := filepath.Join(cliDir, sub)
		expectedTarget := filepath.Join(sharedDir, sub)
		info, lerr := os.Lstat(linkPath)
		if os.IsNotExist(lerr) {
			status.MissingCount++
			continue
		}
		if lerr != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(linkPath)
			if rerr != nil {
				status.BrokenLinks = append(status.BrokenLinks, sub)
				continue
			}
			if _, statErr := os.Stat(linkPath); statErr != nil {
				status.BrokenLinks = append(status.BrokenLinks, sub)
				continue
			}
			if filepath.Clean(target) == filepath.Clean(expectedTarget) || SameRealPath(linkPath, expectedTarget) {
				status.SharedCount++
			} else {
				status.CustomLinks = append(status.CustomLinks, sub)
			}
			continue
		}
		if info.IsDir() {
			status.LocalDirs = append(status.LocalDirs, sub)
		}
	}

	if hasRecentWALActivity(filepath.Join(cliDir, "conversations"), 5*time.Minute) {
		status.ActiveWarning = true
	}
	return status, nil
}

func hasRecentWALActivity(convDir string, window time.Duration) bool {
	info, err := os.Lstat(convDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	entries, err := os.ReadDir(convDir)
	if err != nil {
		return false
	}
	cutoff := time.Now().Add(-window)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".db-wal") && !strings.HasSuffix(name, ".db-shm") {
			continue
		}
		einfo, eerr := entry.Info()
		if eerr == nil && einfo.ModTime().After(cutoff) {
			return true
		}
	}
	return false
}

// MigrateProfileToSharedHistory merges a profile's local UUID-scoped history dirs into sharedDir
// and replaces each migrated directory with a symlink pointing to sharedDir/<sub>.
func MigrateProfileToSharedHistory(profileName string, dryRun, force bool) (*SharedMigrationResult, error) {
	pDir, err := GetProfileDir(profileName)
	if err != nil {
		return nil, err
	}
	sharedDir, err := GetSharedHistoryDir()
	if err != nil {
		return nil, err
	}
	cliDir := filepath.Join(pDir, ".gemini", "antigravity-cli")

	if !force {
		if hasRecentWALActivity(filepath.Join(cliDir, "conversations"), 5*time.Minute) {
			return nil, fmt.Errorf("profile %q appears to have active conversation WAL files (close running agy sessions or pass --force)", profileName)
		}
	}

	res := &SharedMigrationResult{Profile: profileName, DryRun: dryRun}
	if !dryRun {
		if err := os.MkdirAll(sharedDir, 0700); err != nil {
			return nil, fmt.Errorf("failed to create shared history directory %s: %w", sharedDir, err)
		}
		if err := os.MkdirAll(cliDir, 0700); err != nil {
			return nil, err
		}
	}

	for _, sub := range SharedHistorySubdirs {
		srcDir := filepath.Join(cliDir, sub)
		dstDir := filepath.Join(sharedDir, sub)

		info, lerr := os.Lstat(srcDir)
		if os.IsNotExist(lerr) {
			if !dryRun {
				if err := os.MkdirAll(dstDir, 0700); err != nil {
					return nil, err
				}
				if err := os.Symlink(dstDir, srcDir); err != nil {
					return nil, err
				}
			}
			res.MovedDirs = append(res.MovedDirs, sub)
			continue
		}
		if lerr != nil {
			return nil, lerr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			existingTarget, rerr := os.Readlink(srcDir)
			if rerr == nil && filepath.Clean(existingTarget) == filepath.Clean(dstDir) {
				res.SkippedDirs = append(res.SkippedDirs, sub)
				continue
			}
			res.SkippedDirs = append(res.SkippedDirs, sub)
			continue
		}
		if !info.IsDir() {
			res.SkippedDirs = append(res.SkippedDirs, sub)
			continue
		}

		if dryRun {
			entries, _ := os.ReadDir(srcDir)
			res.MovedItems += len(entries)
			res.MovedDirs = append(res.MovedDirs, sub)
			continue
		}

		if err := os.MkdirAll(dstDir, 0700); err != nil {
			return nil, err
		}
		moved, merged, err := mergeMoveDirContents(srcDir, dstDir)
		if err != nil {
			return nil, fmt.Errorf("failed to migrate %s/%s: %w", profileName, sub, err)
		}
		res.MovedItems += moved
		res.MergedItems += merged

		// Use os.Remove (not RemoveAll) so we never delete unexpected remaining files.
		if err := os.Remove(srcDir); err != nil {
			return nil, fmt.Errorf("failed to replace non-empty directory %s: %w", srcDir, err)
		}
		if err := os.Symlink(dstDir, srcDir); err != nil {
			return nil, fmt.Errorf("failed to create symlink %s -> %s: %w", srcDir, dstDir, err)
		}
		res.MovedDirs = append(res.MovedDirs, sub)
	}

	return res, nil
}

// MoveSharedHistoryDir moves the shared history directory to destDir (cross-volume safe),
// updates storage.json, and refreshes symlinks across all profiles.
func MoveSharedHistoryDir(destDir string, dryRun, force bool) (*SharedMoveResult, error) {
	if strings.TrimSpace(destDir) == "" {
		return nil, fmt.Errorf("destination directory cannot be empty")
	}
	absDest, err := filepath.Abs(ExpandTilde(strings.TrimSpace(destDir)))
	if err != nil {
		return nil, fmt.Errorf("invalid destination directory %q: %w", destDir, err)
	}
	absDest = filepath.Clean(absDest)

	oldDir, err := GetSharedHistoryDir()
	if err != nil {
		return nil, err
	}
	absOld, err := filepath.Abs(oldDir)
	if err != nil {
		absOld = filepath.Clean(oldDir)
	}
	if SameRealPath(absOld, absDest) {
		return nil, fmt.Errorf("destination %s is already the active shared history directory", absDest)
	}
	if strings.HasPrefix(absDest, absOld+string(filepath.Separator)) {
		return nil, fmt.Errorf("destination %s cannot be inside current shared directory %s", absDest, absOld)
	}
	if baseDir, bErr := GetBaseDir(); bErr == nil && baseDir != "" {
		absBase, aErr := filepath.Abs(baseDir)
		if aErr != nil {
			absBase = filepath.Clean(baseDir)
		}
		if SameRealPath(absDest, absBase) || strings.HasPrefix(absDest, absBase+string(filepath.Separator)) {
			return nil, fmt.Errorf("destination %s cannot be inside profiles directory %s", absDest, absBase)
		}
	}

	// Ensure destination parent exists (prevents creating phantom folders under unmounted /Volumes/*).
	destParent := filepath.Dir(absDest)
	if pInfo, statErr := os.Stat(destParent); statErr != nil || !pInfo.IsDir() {
		return nil, fmt.Errorf("destination parent directory %s does not exist (is the target drive mounted?)", destParent)
	}

	if !force {
		if hasRecentWALActivity(filepath.Join(absOld, "conversations"), 5*time.Minute) {
			return nil, fmt.Errorf("shared conversations appear to have active WAL files (close running agy sessions or pass --force)")
		}
	}

	if dstInfo, statErr := os.Stat(absDest); statErr == nil {
		if !dstInfo.IsDir() {
			return nil, fmt.Errorf("destination %s exists and is not a directory", absDest)
		}
		entries, rerr := os.ReadDir(absDest)
		if rerr != nil {
			return nil, rerr
		}
		if len(entries) > 0 {
			return nil, fmt.Errorf("destination directory %s is not empty", absDest)
		}
	}

	oldInfo, statErr := os.Stat(absOld)
	if os.IsNotExist(statErr) {
		if !dryRun {
			if err := os.MkdirAll(absDest, 0700); err != nil {
				return nil, err
			}
			for _, sub := range SharedHistorySubdirs {
				if err := os.MkdirAll(filepath.Join(absDest, sub), 0700); err != nil {
					return nil, err
				}
			}
			cfg, _ := LoadStorageConfig()
			if cfg == nil {
				cfg = &StorageConfig{}
			}
			enabled := true
			cfg.SharedHistory = &enabled
			cfg.SharedDir = absDest
			if err := SaveStorageConfig(cfg); err != nil {
				return nil, err
			}
		}
		return &SharedMoveResult{OldDir: absOld, NewDir: absDest, DryRun: dryRun}, nil
	}
	if statErr != nil || !oldInfo.IsDir() {
		return nil, fmt.Errorf("current shared directory %s is not a valid directory: %v", absOld, statErr)
	}

	srcFiles, srcBytes := dirStats(absOld)
	res := &SharedMoveResult{
		OldDir:     absOld,
		NewDir:     absDest,
		BytesMoved: srcBytes,
		FilesMoved: srcFiles,
		DryRun:     dryRun,
	}
	if dryRun {
		return res, nil
	}

	// Remove empty pre-created destination dir before rename/copy swap.
	_ = os.Remove(absDest)
	if err := MovePathSafe(absOld, absDest); err != nil {
		return nil, fmt.Errorf("failed to move shared history to %s: %w", absDest, err)
	}

	cfg, _ := LoadStorageConfig()
	if cfg == nil {
		cfg = &StorageConfig{}
	}
	enabled := true
	cfg.SharedHistory = &enabled
	cfg.SharedDir = absDest
	if err := SaveStorageConfig(cfg); err != nil {
		if rollbackErr := MovePathSafe(absDest, absOld); rollbackErr != nil {
			return nil, fmt.Errorf("moved data to %s, failed to save storage config (%v), and rollback failed (%v)", absDest, err, rollbackErr)
		}
		return nil, fmt.Errorf("failed to save storage config (rolled back to %s): %w", absOld, err)
	}

	profiles, _ := List()
	sort.Strings(profiles)
	for _, p := range profiles {
		pDir, err := GetProfileDir(p)
		if err != nil {
			continue
		}
		cliDir := filepath.Join(pDir, ".gemini", "antigravity-cli")
		updated := false
		for _, sub := range SharedHistorySubdirs {
			linkPath := filepath.Join(cliDir, sub)
			info, lerr := os.Lstat(linkPath)
			if lerr != nil || info.Mode()&os.ModeSymlink == 0 {
				continue
			}
			target, rerr := os.Readlink(linkPath)
			if rerr != nil {
				continue
			}
			if filepath.Clean(target) == filepath.Join(absOld, sub) {
				newTarget := filepath.Join(absDest, sub)
				_ = os.Remove(linkPath)
				if serr := os.Symlink(newTarget, linkPath); serr == nil {
					res.RelinkedCount++
					updated = true
				}
			}
		}
		if updated {
			res.UpdatedProfiles = append(res.UpdatedProfiles, p)
		}
	}

	return res, nil
}

// MovePathSafe moves src to dst, falling back to verified copy+remove across filesystems (EXDEV).
func MovePathSafe(src, dst string) error {
	if SameRealPath(src, dst) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}

	info, statErr := os.Lstat(src)
	if statErr != nil {
		return statErr
	}
	if info.IsDir() {
		srcFiles, srcBytes := dirStats(src)
		if err := copyTreePreserve(src, dst); err != nil {
			_ = os.RemoveAll(dst)
			return err
		}
		dstFiles, dstBytes := dirStats(dst)
		if srcFiles != dstFiles || srcBytes != dstBytes {
			_ = os.RemoveAll(dst)
			return fmt.Errorf("verification mismatch copying %s -> %s (src: %d files/%d bytes, dst: %d files/%d bytes)",
				src, dst, srcFiles, srcBytes, dstFiles, dstBytes)
		}
		return os.RemoveAll(src)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, rerr := os.Readlink(src)
		if rerr != nil {
			return rerr
		}
		if err := os.Symlink(target, dst); err != nil {
			return err
		}
		return os.Remove(src)
	}
	if err := copyFilePreserve(src, dst, info); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return os.Remove(src)
}

func mergeMoveDirContents(srcDir, dstDir string) (moved, merged int, err error) {
	if filepath.Base(srcDir) == "conversations" {
		return mergeMoveConversationDBGroups(srcDir, dstDir)
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return 0, 0, err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(srcDir, entry.Name())
		dstPath := filepath.Join(dstDir, entry.Name())

		dstInfo, dstErr := os.Lstat(dstPath)
		if os.IsNotExist(dstErr) {
			if err := MovePathSafe(srcPath, dstPath); err != nil {
				return moved, merged, err
			}
			moved++
			continue
		}
		if dstErr != nil {
			return moved, merged, dstErr
		}

		srcInfo, srcErr := os.Lstat(srcPath)
		if srcErr != nil {
			return moved, merged, srcErr
		}
		if srcInfo.IsDir() && dstInfo.IsDir() && srcInfo.Mode()&os.ModeSymlink == 0 && dstInfo.Mode()&os.ModeSymlink == 0 {
			m, g, err := mergeMoveDirContents(srcPath, dstPath)
			if err != nil {
				return moved, merged, err
			}
			moved += m
			merged += g
			if err := os.Remove(srcPath); err != nil {
				return moved, merged, err
			}
			continue
		}

		// File collision: keep newer copy (never lose newer edits).
		if srcInfo.ModTime().After(dstInfo.ModTime()) {
			_ = os.Remove(dstPath)
			if err := MovePathSafe(srcPath, dstPath); err != nil {
				return moved, merged, err
			}
		} else {
			if err := os.Remove(srcPath); err != nil {
				return moved, merged, err
			}
		}
		merged++
	}
	return moved, merged, nil
}

// mergeMoveConversationDBGroups moves SQLite files (<id>.db, .db-wal, .db-shm) as atomic per-conversation
// groups so a collision never mixes a .db file from one profile with a .db-wal/.db-shm from another.
func mergeMoveConversationDBGroups(srcDir, dstDir string) (moved, merged int, err error) {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return 0, 0, err
	}
	type dbGroup struct {
		names  []string
		maxMod time.Time
	}
	groups := make(map[string]*dbGroup)
	for _, entry := range entries {
		name := entry.Name()
		gid := conversationIDFromDBFile(name)
		g, ok := groups[gid]
		if !ok {
			g = &dbGroup{}
			groups[gid] = g
		}
		g.names = append(g.names, name)
		if info, lerr := os.Lstat(filepath.Join(srcDir, name)); lerr == nil && info.ModTime().After(g.maxMod) {
			g.maxMod = info.ModTime()
		}
	}

	gids := make([]string, 0, len(groups))
	for gid := range groups {
		gids = append(gids, gid)
	}
	sort.Strings(gids)

	for _, gid := range gids {
		g := groups[gid]
		var dstMaxMod time.Time
		var existingDst []string
		for _, suffix := range []string{".db", ".db-wal", ".db-shm"} {
			candidate := gid + suffix
			if _, statErr := os.Lstat(filepath.Join(dstDir, candidate)); statErr == nil {
				existingDst = append(existingDst, candidate)
			}
		}
		for _, name := range g.names {
			if info, statErr := os.Lstat(filepath.Join(dstDir, name)); statErr == nil {
				found := false
				for _, e := range existingDst {
					if e == name {
						found = true
						break
					}
				}
				if !found {
					existingDst = append(existingDst, name)
				}
				if info.ModTime().After(dstMaxMod) {
					dstMaxMod = info.ModTime()
				}
			}
		}
		if len(existingDst) == 0 {
			for _, name := range g.names {
				if err := MovePathSafe(filepath.Join(srcDir, name), filepath.Join(dstDir, name)); err != nil {
					return moved, merged, err
				}
				moved++
			}
			continue
		}
		// Compute maxMod across all existing destination sidecars of this conversation ID.
		for _, name := range existingDst {
			if info, statErr := os.Lstat(filepath.Join(dstDir, name)); statErr == nil && info.ModTime().After(dstMaxMod) {
				dstMaxMod = info.ModTime()
			}
		}
		if g.maxMod.After(dstMaxMod) {
			for _, name := range existingDst {
				_ = os.Remove(filepath.Join(dstDir, name))
			}
			for _, name := range g.names {
				if err := MovePathSafe(filepath.Join(srcDir, name), filepath.Join(dstDir, name)); err != nil {
					return moved, merged, err
				}
			}
		} else {
			for _, name := range g.names {
				if err := os.Remove(filepath.Join(srcDir, name)); err != nil {
					return moved, merged, err
				}
			}
		}
		merged += len(g.names)
	}
	return moved, merged, nil
}

func dirStats(root string) (files int, bytes int64) {
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr == nil && info.Mode().IsRegular() {
			files++
			bytes += info.Size()
		}
		return nil
	})
	return files, bytes
}

func copyTreePreserve(src, dst string) error {
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, srcInfo.Mode().Perm()); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		info, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(srcPath)
			if err != nil {
				return err
			}
			if err := os.Symlink(target, dstPath); err != nil {
				return err
			}
		case info.IsDir():
			if err := copyTreePreserve(srcPath, dstPath); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFilePreserve(srcPath, dstPath, info); err != nil {
				return err
			}
		}
	}
	return os.Chtimes(dst, srcInfo.ModTime(), srcInfo.ModTime())
}

func copyFilePreserve(src, dst string, info os.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
	return nil
}
