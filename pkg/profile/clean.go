package profile

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultTempFileMaxAge protects in-flight atomic writes from being deleted during cleanup.
	DefaultTempFileMaxAge = 10 * time.Minute
	// DefaultStaleSessionMaxAge avoids deleting session context files for active panes.
	DefaultStaleSessionMaxAge = 24 * time.Hour
)

// CleanOptions configures which cache and stale files CleanProfiles inspects and removes.
type CleanOptions struct {
	// Profiles restricts cleanup to these profile names. When empty, all profiles and global temp files are included.
	Profiles []string
	// DryRun reports matching items and sizes without deleting anything.
	DryRun bool
	// IncludeToolchains includes duplicated per-profile toolchains (.rustup, .cargo, go).
	IncludeToolchains bool
	// IncludeHistory includes saved conversation and brain directories under .gemini.
	IncludeHistory bool
	// TempFileMaxAge skips .agys-tmp-* files newer than this age (defaults to DefaultTempFileMaxAge).
	TempFileMaxAge time.Duration
	// StaleSessionMaxAge skips .session_context_*.json files newer than this age (defaults to DefaultStaleSessionMaxAge).
	StaleSessionMaxAge time.Duration
	// Now allows deterministic time control in unit tests.
	Now func() time.Time
}

// CleanItem describes a single file or directory matched by CleanProfiles.
type CleanItem struct {
	Scope     string
	Category  string
	RelPath   string
	Path      string
	SizeBytes int64
	IsDir     bool
	Removed   bool
	Err       error
}

// CleanResult summarizes the outcome of CleanProfiles.
type CleanResult struct {
	Items        []CleanItem
	TotalBytes   int64
	FreedBytes   int64
	RemovedCount int
	ErrorCount   int
	DryRun       bool
}

type cleanTarget struct {
	category string
	relPath  string
}

var defaultCacheTargets = []cleanTarget{
	{category: "cache", relPath: ".cache"},
	{category: "cache", relPath: ".npm"},
	{category: "cache", relPath: ".yarn"},
	{category: "cache", relPath: ".pnpm-store"},
	{category: "cache", relPath: filepath.Join("Library", "Caches")},
	{category: "cache", relPath: filepath.Join("ide-data", "logs")},
	{category: "cache", relPath: filepath.Join("ide-data", "blob_storage")},
	{category: "cache", relPath: filepath.Join(".gemini", "antigravity-cli", "cache")},
	{category: "cache", relPath: filepath.Join(".gemini", "antigravity-cli", "log")},
}

var toolchainTargets = []cleanTarget{
	{category: "toolchain", relPath: ".rustup"},
	{category: "toolchain", relPath: ".cargo"},
	{category: "toolchain", relPath: "go"},
}

var historyTargets = []cleanTarget{
	{category: "history", relPath: filepath.Join(".gemini", "antigravity-cli", "conversations")},
	{category: "history", relPath: filepath.Join(".gemini", "antigravity-cli", "brain")},
	{category: "history", relPath: filepath.Join(".gemini", "antigravity", "conversations")},
	{category: "history", relPath: filepath.Join(".gemini", "antigravity", "brain")},
}

var staleBinaryTargets = []cleanTarget{
	{category: "stale", relPath: filepath.Join(".local", "bin", "agys")},
	{category: "stale", relPath: filepath.Join("go", "bin", "agys")},
}

// CleanProfiles scans and optionally removes per-profile tool caches, orphaned temporary files,
// stale session context files, and opt-in toolchains or conversation history.
// Symlinks are always skipped to prevent touching shared directories outside a profile.
func CleanProfiles(opts CleanOptions) (*CleanResult, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	tempMaxAge := opts.TempFileMaxAge
	if tempMaxAge <= 0 {
		tempMaxAge = DefaultTempFileMaxAge
	}
	sessionMaxAge := opts.StaleSessionMaxAge
	if sessionMaxAge <= 0 {
		sessionMaxAge = DefaultStaleSessionMaxAge
	}

	targetAll := len(opts.Profiles) == 0
	var profiles []string
	if targetAll {
		listed, err := List()
		if err != nil {
			return nil, fmt.Errorf("failed to list profiles: %w", err)
		}
		profiles = listed
	} else {
		seen := make(map[string]bool, len(opts.Profiles))
		for _, name := range opts.Profiles {
			if seen[name] {
				continue
			}
			exists, _, err := Exists(name)
			if err != nil {
				return nil, err
			}
			if !exists {
				return nil, fmt.Errorf("profile %q does not exist", name)
			}
			seen[name] = true
			profiles = append(profiles, name)
		}
	}

	result := &CleanResult{DryRun: opts.DryRun}

	// 1. Scan global orphaned .agys-tmp-* files when cleaning all profiles.
	if targetAll {
		if agysDir, err := GetAgysDir(); err == nil {
			collectTempFiles(&result.Items, "global", agysDir, now, tempMaxAge, false)
		}
	}

	// 2. Scan each profile directory.
	for _, pName := range profiles {
		pDir, err := GetProfileDir(pName)
		if err != nil {
			continue
		}

		for _, t := range defaultCacheTargets {
			collectTargetPath(&result.Items, pName, pDir, t, true)
		}
		for _, t := range staleBinaryTargets {
			collectTargetPath(&result.Items, pName, pDir, t, false)
		}
		if opts.IncludeToolchains {
			for _, t := range toolchainTargets {
				collectTargetPath(&result.Items, pName, pDir, t, true)
			}
		}
		if opts.IncludeHistory {
			for _, t := range historyTargets {
				collectTargetPath(&result.Items, pName, pDir, t, true)
			}
		}

		collectTempFiles(&result.Items, pName, pDir, now, tempMaxAge, true)
		collectStaleSessionFiles(&result.Items, pName, pDir, now, sessionMaxAge)
	}

	// 3. Tally sizes and remove items when not in dry-run mode.
	for i := range result.Items {
		item := &result.Items[i]
		result.TotalBytes += item.SizeBytes
		if opts.DryRun {
			continue
		}

		var removeErr error
		if item.IsDir {
			removeErr = os.RemoveAll(item.Path)
		} else {
			removeErr = os.Remove(item.Path)
		}
		if removeErr != nil && !os.IsNotExist(removeErr) {
			item.Err = removeErr
			result.ErrorCount++
			continue
		}
		item.Removed = true
		result.RemovedCount++
		result.FreedBytes += item.SizeBytes
	}

	return result, nil
}

func collectTargetPath(items *[]CleanItem, scope, baseDir string, t cleanTarget, allowDir bool) {
	fullPath := filepath.Join(baseDir, t.relPath)
	info, err := os.Lstat(fullPath)
	if err != nil {
		return
	}
	// Never follow or remove symlinks so shared host directories stay safe.
	if info.Mode()&os.ModeSymlink != 0 {
		return
	}
	if info.IsDir() && !allowDir {
		return
	}

	size := info.Size()
	if info.IsDir() {
		size = computeDirSize(fullPath)
	}

	*items = append(*items, CleanItem{
		Scope:     scope,
		Category:  t.category,
		RelPath:   filepath.ToSlash(t.relPath),
		Path:      fullPath,
		SizeBytes: size,
		IsDir:     info.IsDir(),
	})
}

func collectTempFiles(items *[]CleanItem, scope, dir string, now time.Time, maxAge time.Duration, skipIfDirMissing bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if skipIfDirMissing || os.IsNotExist(err) {
			return
		}
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".agys-tmp-") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		info, err := os.Lstat(fullPath)
		if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if now.Sub(info.ModTime()) < maxAge {
			continue
		}
		*items = append(*items, CleanItem{
			Scope:     scope,
			Category:  "temp",
			RelPath:   name,
			Path:      fullPath,
			SizeBytes: info.Size(),
			IsDir:     false,
		})
	}
}

func collectStaleSessionFiles(items *[]CleanItem, scope, dir string, now time.Time, maxAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".session_context_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		info, err := os.Lstat(fullPath)
		if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if now.Sub(info.ModTime()) < maxAge {
			continue
		}
		*items = append(*items, CleanItem{
			Scope:     scope,
			Category:  "stale-session",
			RelPath:   name,
			Path:      fullPath,
			SizeBytes: info.Size(),
			IsDir:     false,
		})
	}
}

func computeDirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// CleanStaleEphemeralFiles removes orphaned .agys-tmp-* files (older than DefaultTempFileMaxAge)
// from the global agys dir and all profiles, plus stale .session_context_*.json files
// (older than DefaultStaleSessionMaxAge). It never touches tool caches, tokens, or history.
func CleanStaleEphemeralFiles() int {
	return cleanStaleEphemeralFilesAt(time.Now())
}

func cleanStaleEphemeralFilesAt(now time.Time) int {
	var items []CleanItem
	if agysDir, err := GetAgysDir(); err == nil {
		collectTempFiles(&items, "global", agysDir, now, DefaultTempFileMaxAge, false)
	}
	if profiles, err := List(); err == nil {
		for _, pName := range profiles {
			pDir, err := GetProfileDir(pName)
			if err != nil {
				continue
			}
			collectTempFiles(&items, pName, pDir, now, DefaultTempFileMaxAge, true)
			collectStaleSessionFiles(&items, pName, pDir, now, DefaultStaleSessionMaxAge)
		}
	}
	removed := 0
	for _, item := range items {
		if err := os.Remove(item.Path); err == nil {
			removed++
		}
	}
	return removed
}

// GetProfileCacheSize returns the total size in bytes of default regenerable caches inside a profile.
// Symlinks are skipped so shared host directories are never counted.
func GetProfileCacheSize(profileName string) (int64, error) {
	pDir, err := GetProfileDir(profileName)
	if err != nil {
		return 0, err
	}
	var items []CleanItem
	for _, t := range defaultCacheTargets {
		collectTargetPath(&items, profileName, pDir, t, true)
	}
	var total int64
	for _, item := range items {
		total += item.SizeBytes
	}
	return total, nil
}

// FormatBytes formats a byte count as a compact human-readable string (e.g., 1.4 GB, 520 MB).
func FormatBytes(b int64) string {
	if b < 0 {
		b = 0
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.2f GB", float64(b)/float64(gb))
	case b >= mb:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
