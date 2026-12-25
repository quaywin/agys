package profile

import (
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultTempFileMaxAge protects in-flight atomic writes from being deleted during cleanup.
	DefaultTempFileMaxAge = 10 * time.Minute
	// DefaultStaleSessionMaxAge avoids deleting session context files for active panes.
	DefaultStaleSessionMaxAge = 24 * time.Hour
	// DefaultScratchMaxAge protects scratch directories of recent or active conversations.
	DefaultScratchMaxAge = 14 * 24 * time.Hour
)

// CleanOptions configures which cache and stale files CleanProfiles inspects and removes.
type CleanOptions struct {
	// Profiles restricts cleanup to these profile names. When empty, all profiles and global temp files are included.
	Profiles []string
	// DryRun reports matching items and sizes without deleting anything.
	DryRun bool
	// IncludeToolchains includes duplicated per-profile toolchains and runtime managers redirected by applySharedCacheEnv.
	IncludeToolchains bool
	// IncludeScratch includes brain/<conversation>/scratch directories older than OlderThan (or DefaultScratchMaxAge).
	IncludeScratch bool
	// IncludeHistory includes saved conversation and brain directories under .gemini.
	// When OlderThan > 0, only conversations whose latest activity exceeds OlderThan are removed.
	IncludeHistory bool
	// OlderThan restricts IncludeHistory (and overrides DefaultScratchMaxAge for IncludeScratch) to items older than this age.
	OlderThan time.Duration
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
	{category: "toolchain", relPath: filepath.Join(".local", "share", "mise")},
	{category: "toolchain", relPath: filepath.Join(".local", "share", "uv", "python")},
	{category: "toolchain", relPath: filepath.Join(".local", "share", "uv", "tools")},
	{category: "toolchain", relPath: filepath.Join(".local", "share", "fnm")},
	{category: "toolchain", relPath: filepath.Join(".local", "share", "pnpm")},
	{category: "toolchain", relPath: filepath.Join("Library", "Application Support", "fnm")},
	{category: "toolchain", relPath: filepath.Join("Library", "pnpm")},
	{category: "toolchain", relPath: ".hex"},
	{category: "toolchain", relPath: ".mix"},
	{category: "toolchain", relPath: ".nvm"},
	{category: "toolchain", relPath: ".volta"},
	{category: "toolchain", relPath: ".bun"},
	{category: "toolchain", relPath: ".pyenv"},
	{category: "toolchain", relPath: ".asdf"},
	{category: "toolchain", relPath: ".rbenv"},
	{category: "toolchain", relPath: ".gradle"},
	{category: "toolchain", relPath: ".pub-cache"},
	{category: "toolchain", relPath: ".cocoapods"},
}

var historyRoots = []string{
	filepath.Join(".gemini", "antigravity-cli"),
	filepath.Join(".gemini", "antigravity"),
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

	// 1. Scan global orphaned .agys-tmp-* files and shared history store when cleaning all profiles.
	if targetAll {
		if agysDir, err := GetAgysDir(); err == nil {
			collectTempFiles(&result.Items, "global", agysDir, now, tempMaxAge, false)
		}
		if IsSharedHistoryEnabled() && (opts.IncludeHistory || opts.IncludeScratch) {
			if sharedDir, err := GetSharedHistoryDir(); err == nil {
				if info, statErr := os.Stat(sharedDir); statErr == nil && info.IsDir() {
					var removedSharedKeys map[string]bool
					if opts.IncludeHistory {
						if opts.OlderThan > 0 {
							removedSharedKeys = collectOldHistoryInRoots(&result.Items, "shared", sharedDir, []string{"."}, now, opts.OlderThan)
						} else {
							// Remove entries inside shared subdirs while keeping the parent directories so profile symlinks stay valid.
							for _, sub := range SharedHistorySubdirs {
								collectDirChildren(&result.Items, "shared", sharedDir, sub, "history")
							}
						}
					}
					if opts.IncludeScratch && !(opts.IncludeHistory && opts.OlderThan <= 0) {
						scratchMaxAge := opts.OlderThan
						if scratchMaxAge <= 0 {
							scratchMaxAge = DefaultScratchMaxAge
						}
						collectOldScratchInRoots(&result.Items, "shared", sharedDir, []string{"."}, now, scratchMaxAge, removedSharedKeys)
					}
				}
			}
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
		var removedHistoryKeys map[string]bool
		if opts.IncludeHistory {
			if opts.OlderThan > 0 {
				removedHistoryKeys = collectOldHistory(&result.Items, pName, pDir, now, opts.OlderThan)
			} else {
				for _, t := range historyTargets {
					collectTargetPath(&result.Items, pName, pDir, t, true)
				}
			}
		}
		if opts.IncludeScratch && !(opts.IncludeHistory && opts.OlderThan <= 0) {
			scratchMaxAge := opts.OlderThan
			if scratchMaxAge <= 0 {
				scratchMaxAge = DefaultScratchMaxAge
			}
			collectOldScratch(&result.Items, pName, pDir, now, scratchMaxAge, removedHistoryKeys)
		}

		collectTempFiles(&result.Items, pName, pDir, now, tempMaxAge, true)
		collectStaleSessionFiles(&result.Items, pName, pDir, now, sessionMaxAge)
	}

	// 3. Tally sizes and remove items when not in dry-run mode.
	for i := range result.Items {
		result.TotalBytes += result.Items[i].SizeBytes
	}
	if !opts.DryRun {
		ApplyCleanResult(result)
	}

	return result, nil
}

// ApplyCleanResult deletes the items previously collected by CleanProfiles in dry-run mode
// without rescanning profile directories.
func ApplyCleanResult(preview *CleanResult) *CleanResult {
	if preview == nil {
		return &CleanResult{}
	}
	preview.DryRun = false
	preview.RemovedCount = 0
	preview.FreedBytes = 0
	preview.ErrorCount = 0
	for i := range preview.Items {
		item := &preview.Items[i]
		item.Removed = false
		item.Err = nil

		var removeErr error
		if item.IsDir {
			removeErr = os.RemoveAll(item.Path)
		} else {
			removeErr = os.Remove(item.Path)
		}
		if removeErr != nil && !os.IsNotExist(removeErr) {
			item.Err = removeErr
			preview.ErrorCount++
			continue
		}
		item.Removed = true
		preview.RemovedCount++
		preview.FreedBytes += item.SizeBytes
	}
	return preview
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

func collectDirChildren(items *[]CleanItem, scope, baseDir, relDir, category string) {
	dirPath := filepath.Join(baseDir, relDir)
	info, err := os.Lstat(dirPath)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return
	}
	for _, entry := range entries {
		fullPath := filepath.Join(dirPath, entry.Name())
		einfo, lerr := os.Lstat(fullPath)
		if lerr != nil || einfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		size := einfo.Size()
		if einfo.IsDir() {
			size = computeDirSize(fullPath)
		}
		*items = append(*items, CleanItem{
			Scope:     scope,
			Category:  category,
			RelPath:   filepath.ToSlash(filepath.Join(relDir, entry.Name())),
			Path:      fullPath,
			SizeBytes: size,
			IsDir:     einfo.IsDir(),
		})
	}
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
	size, _ := computeDirSizeAndMaxModTime(root, time.Time{})
	return size
}

func computeDirSizeAndMaxModTime(root string, initialMod time.Time) (int64, time.Time) {
	var total int64
	maxMod := initialMod
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		if info.ModTime().After(maxMod) {
			maxMod = info.ModTime()
		}
		if !d.IsDir() && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, maxMod
}

// ParseAgeDuration parses a positive age duration supporting day ("d") and week ("w") suffixes
// in addition to standard Go duration syntax (e.g., "14d", "90d", "2w", "24h").
func ParseAgeDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, fmt.Errorf("duration cannot be empty")
	}
	var unit time.Duration
	switch {
	case strings.HasSuffix(s, "d"):
		unit = 24 * time.Hour
		s = strings.TrimSuffix(s, "d")
	case strings.HasSuffix(s, "w"):
		unit = 7 * 24 * time.Hour
		s = strings.TrimSuffix(s, "w")
	}
	if unit > 0 {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 || n > math.MaxInt64/int64(unit) {
			return 0, fmt.Errorf("invalid duration %q (expected positive value such as 14d, 90d, 2w, or 24h)", raw)
		}
		return time.Duration(n) * unit, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid duration %q (expected positive value such as 14d, 90d, 2w, or 24h)", raw)
	}
	return d, nil
}

type convCleanupEntry struct {
	relPath string
	path    string
	size    int64
	isDir   bool
}

type convCleanupGroup struct {
	entries    []convCleanupEntry
	maxMod     time.Time
	hasDB      bool
	hasBrain   bool
	hasSymlink bool
}

func conversationIDFromDBFile(name string) string {
	for _, suffix := range []string{".db-wal", ".db-shm", ".db"} {
		if strings.HasSuffix(name, suffix) {
			return strings.TrimSuffix(name, suffix)
		}
	}
	return name
}

func collectOldHistory(items *[]CleanItem, scope, profileDir string, now time.Time, maxAge time.Duration) map[string]bool {
	return collectOldHistoryInRoots(items, scope, profileDir, historyRoots, now, maxAge)
}

func collectOldHistoryInRoots(items *[]CleanItem, scope, baseDir string, roots []string, now time.Time, maxAge time.Duration) map[string]bool {
	removedKeys := make(map[string]bool)

	for _, root := range roots {
		rootDir := filepath.Join(baseDir, root)
		if rootInfo, err := os.Lstat(rootDir); err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
			continue
		}

		groups := make(map[string]*convCleanupGroup)
		getGroup := func(convID string) *convCleanupGroup {
			g, ok := groups[convID]
			if !ok {
				g = &convCleanupGroup{}
				groups[convID] = g
			}
			return g
		}

		// 1. conversations/<id>.db*
		convDir := filepath.Join(rootDir, "conversations")
		if info, err := os.Lstat(convDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			if entries, err := os.ReadDir(convDir); err == nil {
				for _, entry := range entries {
					name := entry.Name()
					convID := conversationIDFromDBFile(name)
					if convID == "" || strings.HasPrefix(convID, ".") {
						continue
					}
					fullPath := filepath.Join(convDir, name)
					linfo, lerr := os.Lstat(fullPath)
					if lerr != nil {
						continue
					}
					g := getGroup(convID)
					if linfo.Mode()&os.ModeSymlink != 0 {
						g.hasSymlink = true
						continue
					}
					if linfo.IsDir() {
						continue
					}
					g.hasDB = true
					if linfo.ModTime().After(g.maxMod) {
						g.maxMod = linfo.ModTime()
					}
					g.entries = append(g.entries, convCleanupEntry{
						relPath: filepath.ToSlash(filepath.Join(root, "conversations", name)),
						path:    fullPath,
						size:    linfo.Size(),
						isDir:   false,
					})
				}
			}
		}

		// 2. brain/<id>
		brainDir := filepath.Join(rootDir, "brain")
		if info, err := os.Lstat(brainDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			if entries, err := os.ReadDir(brainDir); err == nil {
				for _, entry := range entries {
					convID := entry.Name()
					if convID == "" || strings.HasPrefix(convID, ".") {
						continue
					}
					fullPath := filepath.Join(brainDir, convID)
					linfo, lerr := os.Lstat(fullPath)
					if lerr != nil {
						continue
					}
					g := getGroup(convID)
					if linfo.Mode()&os.ModeSymlink != 0 {
						g.hasSymlink = true
						continue
					}
					if !linfo.IsDir() {
						continue
					}
					size, maxMod := computeDirSizeAndMaxModTime(fullPath, linfo.ModTime())
					g.hasBrain = true
					if maxMod.After(g.maxMod) {
						g.maxMod = maxMod
					}
					g.entries = append(g.entries, convCleanupEntry{
						relPath: filepath.ToSlash(filepath.Join(root, "brain", convID)),
						path:    fullPath,
						size:    size,
						isDir:   true,
					})
				}
			}
		}

		// 3. annotations/<id>.pbtxt and presence/<id>.lock
		for _, meta := range []struct {
			subdir string
			suffix string
		}{
			{subdir: "annotations", suffix: ".pbtxt"},
			{subdir: "presence", suffix: ".lock"},
		} {
			metaDir := filepath.Join(rootDir, meta.subdir)
			if info, err := os.Lstat(metaDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			entries, err := os.ReadDir(metaDir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				name := entry.Name()
				if !strings.HasSuffix(name, meta.suffix) {
					continue
				}
				convID := strings.TrimSuffix(name, meta.suffix)
				if convID == "" {
					continue
				}
				g, ok := groups[convID]
				if !ok {
					continue
				}
				fullPath := filepath.Join(metaDir, name)
				linfo, lerr := os.Lstat(fullPath)
				if lerr != nil {
					continue
				}
				if linfo.Mode()&os.ModeSymlink != 0 {
					g.hasSymlink = true
					continue
				}
				if linfo.IsDir() {
					continue
				}
				if linfo.ModTime().After(g.maxMod) {
					g.maxMod = linfo.ModTime()
				}
				g.entries = append(g.entries, convCleanupEntry{
					relPath: filepath.ToSlash(filepath.Join(root, meta.subdir, name)),
					path:    fullPath,
					size:    linfo.Size(),
					isDir:   false,
				})
			}
		}

		convIDs := make([]string, 0, len(groups))
		for convID := range groups {
			convIDs = append(convIDs, convID)
		}
		sort.Strings(convIDs)

		for _, convID := range convIDs {
			g := groups[convID]
			if g.hasSymlink || (!g.hasDB && !g.hasBrain) {
				continue
			}
			if now.Sub(g.maxMod) < maxAge {
				continue
			}
			removedKeys[root+"/"+convID] = true
			for _, e := range g.entries {
				*items = append(*items, CleanItem{
					Scope:     scope,
					Category:  "history",
					RelPath:   e.relPath,
					Path:      e.path,
					SizeBytes: e.size,
					IsDir:     e.isDir,
				})
			}
		}
	}

	return removedKeys
}

func collectOldScratch(items *[]CleanItem, scope, profileDir string, now time.Time, maxAge time.Duration, skipConvKeys map[string]bool) {
	collectOldScratchInRoots(items, scope, profileDir, historyRoots, now, maxAge, skipConvKeys)
}

func collectOldScratchInRoots(items *[]CleanItem, scope, baseDir string, roots []string, now time.Time, maxAge time.Duration, skipConvKeys map[string]bool) {
	for _, root := range roots {
		brainDir := filepath.Join(baseDir, root, "brain")
		info, err := os.Lstat(brainDir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		entries, err := os.ReadDir(brainDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			convID := entry.Name()
			if convID == "" || strings.HasPrefix(convID, ".") {
				continue
			}
			if skipConvKeys[root+"/"+convID] {
				continue
			}
			convDir := filepath.Join(brainDir, convID)
			cinfo, cerr := os.Lstat(convDir)
			if cerr != nil || !cinfo.IsDir() || cinfo.Mode()&os.ModeSymlink != 0 {
				continue
			}
			scratchDir := filepath.Join(convDir, "scratch")
			sinfo, serr := os.Lstat(scratchDir)
			if serr != nil || !sinfo.IsDir() || sinfo.Mode()&os.ModeSymlink != 0 {
				continue
			}
			size, maxMod := computeDirSizeAndMaxModTime(scratchDir, sinfo.ModTime())
			if size == 0 || now.Sub(maxMod) < maxAge {
				continue
			}
			*items = append(*items, CleanItem{
				Scope:     scope,
				Category:  "scratch",
				RelPath:   filepath.ToSlash(filepath.Join(root, "brain", convID, "scratch")),
				Path:      scratchDir,
				SizeBytes: size,
				IsDir:     true,
			})
		}
	}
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
	return sumProfileTargets(profileName, defaultCacheTargets)
}

// GetProfileToolchainSize returns the total size in bytes of duplicated per-profile toolchains
// and runtime managers covered by CleanOptions.IncludeToolchains.
// Symlinks are skipped so shared host directories are never counted.
func GetProfileToolchainSize(profileName string) (int64, error) {
	return sumProfileTargets(profileName, toolchainTargets)
}

// GetProfileToolchainDirs returns the relative paths of non-empty duplicated toolchain/runtime
// directories present inside a profile in O(1) per target (no recursive walk).
// Symlinks and empty directories are skipped so shared host directories stay untouched.
func GetProfileToolchainDirs(profileName string) ([]string, error) {
	pDir, err := GetProfileDir(profileName)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, t := range toolchainTargets {
		fullPath := filepath.Join(pDir, t.relPath)
		info, lerr := os.Lstat(fullPath)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			f, openErr := os.Open(fullPath)
			if openErr != nil {
				continue
			}
			names, _ := f.Readdirnames(1)
			_ = f.Close()
			if len(names) == 0 {
				continue
			}
		} else if info.Size() == 0 {
			continue
		}
		found = append(found, filepath.ToSlash(t.relPath))
	}
	return found, nil
}

func sumProfileTargets(profileName string, targets []cleanTarget) (int64, error) {
	pDir, err := GetProfileDir(profileName)
	if err != nil {
		return 0, err
	}
	var items []CleanItem
	for _, t := range targets {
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
