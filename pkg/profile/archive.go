package profile

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

var allowedGlobalImportFiles = map[string]bool{
	"mcp_shared.json": true,
	"priorities.json": true,
	"disabled.json":   true,
	"current":         true,
}

// AgysImportOptions configures archive restoration behavior.
type AgysImportOptions struct {
	Overwrite bool
	NoHistory bool
	Mirror    bool
}

// AgysImportResult summarizes profiles and global configuration files restored by ImportAgysState.
type AgysImportResult struct {
	Profiles          []string
	GlobalFiles       []string
	PrunedProfiles    []string
	PrunedGlobalFiles []string
}

var ignoredDirNames = map[string]bool{
	".cache":             true,
	".npm":               true,
	".yarn":              true,
	".pnpm-store":        true,
	".rustup":            true,
	".cargo":             true,
	".docker":            true,
	".Trash":             true,
	"node_modules":       true,
	"colima":             true,
	"_lima":              true,
	"_disks":             true,
	"Caches":             true,
	"GPUCache":           true,
	"DawnGraphiteCache":  true,
	"DawnWebGPUCache":    true,
	"Code Cache":         true,
	"CachedData":         true,
	"CachedProfilesData": true,
	"Crashpad":           true,
	"crashes":            true,
}

func isHistoryPath(relSlash string) bool {
	return relSlash == ".gemini/antigravity-cli/conversations" ||
		strings.HasPrefix(relSlash, ".gemini/antigravity-cli/conversations/") ||
		relSlash == ".gemini/antigravity-cli/brain" ||
		strings.HasPrefix(relSlash, ".gemini/antigravity-cli/brain/") ||
		relSlash == ".gemini/antigravity/conversations" ||
		strings.HasPrefix(relSlash, ".gemini/antigravity/conversations/") ||
		relSlash == ".gemini/antigravity/brain" ||
		strings.HasPrefix(relSlash, ".gemini/antigravity/brain/")
}

func shouldSkipArchivePath(relPathInsideProfile string, isSymlink, isDir, isSpecial, noHistory bool) (bool, bool) {
	if relPathInsideProfile == "." || relPathInsideProfile == "" {
		return false, false
	}

	if isSpecial {
		return true, isDir
	}

	relSlash := strings.TrimPrefix(filepath.ToSlash(relPathInsideProfile), "./")
	if relSlash == "" || relSlash == "." {
		return false, false
	}

	base := path.Base(relSlash)
	if base == ".agys.lock" || base == ".keychain.lock" || base == ".DS_Store" ||
		strings.HasPrefix(base, "._") || strings.HasPrefix(base, ".agys-tmp-") ||
		(strings.HasPrefix(base, ".quota_watcher") && strings.HasSuffix(base, ".lock")) {
		return true, isDir
	}

	// Skip host symlinked .gitconfig and .agents/skills to avoid baking host-specific paths into archive
	if (base == ".gitconfig" || relSlash == ".agents/skills") && isSymlink {
		return true, false
	}

	parts := strings.Split(relSlash, "/")
	for i, part := range parts {
		if ignoredDirNames[part] {
			return true, isDir
		}
		// Profile root specific skips
		if i == 0 && (part == "go" || part == ".npm" || part == ".cache" || part == ".rustup" || part == ".cargo" || part == ".docker") {
			return true, isDir
		}
	}

	// ide-data temporary logs or blob storage
	if strings.HasPrefix(relSlash, "ide-data/logs") ||
		strings.HasPrefix(relSlash, "ide-data/blob_storage") {
		return true, isDir
	}

	if noHistory && isHistoryPath(relSlash) {
		return true, isDir
	}

	return false, false
}

// ShouldSkipArchiveEntry determines whether a file or directory inside a profile should be excluded from export/cloning.
func ShouldSkipArchiveEntry(relPathInsideProfile string, info os.FileInfo) (skip bool, isDir bool) {
	if info == nil {
		return false, false
	}
	isSpecial := info.Mode()&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice) != 0
	isSymlink := info.Mode()&os.ModeSymlink != 0
	return shouldSkipArchivePath(relPathInsideProfile, isSymlink, info.IsDir(), isSpecial, false)
}

func isSharedHistorySymlinkPath(relSlash string) bool {
	clean := strings.TrimPrefix(filepath.ToSlash(relSlash), "./")
	for _, sub := range SharedHistorySubdirs {
		if clean == ".gemini/antigravity-cli/"+sub {
			return true
		}
	}
	return false
}

func writeDirTreeToTar(tw *tar.Writer, rootDir, archivePrefix string) error {
	return filepath.Walk(rootDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(rootDir, p)
		if err != nil {
			return err
		}
		if info.Mode()&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice) != 0 {
			return nil
		}
		base := filepath.Base(p)
		if base == ".DS_Store" || strings.HasPrefix(base, "._") || strings.HasPrefix(base, ".agys-tmp-") {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		header, err := tar.FileInfoHeader(info, info.Name())
		if err != nil {
			return err
		}
		if rel == "." {
			header.Name = filepath.ToSlash(archivePrefix)
		} else {
			header.Name = filepath.ToSlash(path.Join(filepath.ToSlash(archivePrefix), filepath.ToSlash(rel)))
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(p)
			if err != nil {
				return err
			}
			header.Linkname = linkTarget
		}
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			file, err := os.Open(p)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, file)
			file.Close()
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func writeProfileToTar(tw *tar.Writer, baseDir, profileName, profileDir string, derefShared bool) (sawSharedLink bool, err error) {
	err = filepath.Walk(profileDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		relInsideProfile, err := filepath.Rel(profileDir, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relInsideProfile)

		// Dereference shared history symlinks for self-contained single-profile exports,
		// or skip them in multi-profile exports (where shared/antigravity-cli is archived once).
		if info.Mode()&os.ModeSymlink != 0 && isSharedHistorySymlinkPath(relSlash) {
			sawSharedLink = true
			if derefShared {
				if resolved, rerr := filepath.EvalSymlinks(p); rerr == nil {
					if rinfo, serr := os.Stat(resolved); serr == nil && rinfo.IsDir() {
						return writeDirTreeToTar(tw, resolved, path.Join(profileName, relSlash))
					}
				}
			}
			return nil
		}

		skip, isDir := ShouldSkipArchiveEntry(relInsideProfile, info)
		if skip {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}

		relPath, err := filepath.Rel(baseDir, p)
		if err != nil {
			return err
		}
		relPath = filepath.ToSlash(relPath)

		header, err := tar.FileInfoHeader(info, info.Name())
		if err != nil {
			return err
		}
		header.Name = relPath

		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(p)
			if err != nil {
				return err
			}
			header.Linkname = linkTarget
		}

		if err := tw.WriteHeader(header); err != nil {
			return err
		}

		if info.Mode().IsRegular() {
			file, err := os.Open(p)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, file)
			file.Close()
			if err != nil {
				return err
			}
		}

		return nil
	})
	return sawSharedLink, err
}

// ShouldSkipArchiveHeader determines whether a tar archive entry inside a profile should be skipped on import.
func ShouldSkipArchiveHeader(relPathInsideProfile string, header *tar.Header, noHistory bool) bool {
	if header == nil {
		return true
	}
	isDir := header.Typeflag == tar.TypeDir
	isSymlink := header.Typeflag == tar.TypeSymlink
	// Never bake remote host absolute symlinks for shared history into imported profiles.
	if isSymlink && isSharedHistorySymlinkPath(relPathInsideProfile) {
		return true
	}
	isSpecial := header.Typeflag != tar.TypeDir && header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeSymlink
	skip, _ := shouldSkipArchivePath(relPathInsideProfile, isSymlink, isDir, isSpecial, noHistory)
	return skip
}

// ExportProfile packages a profile directory into a gzipped tar archive.
// Shared history symlinks are dereferenced so single-profile exports remain portable.
func ExportProfile(profileName string, writer io.Writer) error {
	exists, profileDir, err := Exists(profileName)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("profile %q does not exist", profileName)
	}

	gw := gzip.NewWriter(writer)
	defer gw.Close()

	tw := tar.NewWriter(gw)
	defer tw.Close()

	baseDir := filepath.Dir(profileDir)
	if _, err := writeProfileToTar(tw, baseDir, profileName, profileDir, true); err != nil {
		return err
	}

	if err := tw.Close(); err != nil {
		return err
	}
	return gw.Close()
}

func extractTarEntry(tr *tar.Reader, header *tar.Header, targetPath string) error {
	switch header.Typeflag {
	case tar.TypeDir:
		dirMode := header.FileInfo().Mode().Perm() | 0700
		if err := os.MkdirAll(targetPath, dirMode); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", targetPath, err)
		}
	case tar.TypeReg:
		parentDir := filepath.Dir(targetPath)
		if err := os.MkdirAll(parentDir, 0700); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", parentDir, err)
		}

		if info, lerr := os.Lstat(targetPath); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(targetPath)
		}

		file, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, header.FileInfo().Mode().Perm())
		if err != nil && os.IsPermission(err) {
			_ = os.Remove(targetPath)
			file, err = os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, header.FileInfo().Mode().Perm())
		}
		if err != nil {
			return fmt.Errorf("failed to create file %s: %w", targetPath, err)
		}

		if _, err := io.Copy(file, tr); err != nil {
			file.Close()
			return fmt.Errorf("failed to write file %s: %w", targetPath, err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("failed to close file %s: %w", targetPath, err)
		}
	case tar.TypeSymlink:
		parentDir := filepath.Dir(targetPath)
		if err := os.MkdirAll(parentDir, 0700); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", parentDir, err)
		}
		_ = os.Remove(targetPath)
		if err := os.Symlink(header.Linkname, targetPath); err != nil {
			return fmt.Errorf("failed to create symlink %s: %w", targetPath, err)
		}
	}
	return nil
}

func checkTargetWithinDir(rootDir, targetPath, rawHeaderName string) error {
	cleanRoot := filepath.Clean(rootDir)
	cleanTarget := filepath.Clean(targetPath)
	if !strings.HasPrefix(cleanTarget, cleanRoot+string(filepath.Separator)) && cleanTarget != cleanRoot {
		return fmt.Errorf("tar entry attempts directory traversal: %s", rawHeaderName)
	}
	return nil
}

func isActiveProfileDir(profileDir string) bool {
	cleanProf := filepath.Clean(profileDir)
	if home := os.Getenv("HOME"); home != "" {
		cleanHome := filepath.Clean(home)
		if cleanHome == cleanProf || strings.HasPrefix(cleanHome, cleanProf+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func prepareProfileImportDir(baseDir, profileName string, overwrite, preserveExisting bool, cleared map[string]bool) error {
	if cleared[profileName] {
		return nil
	}
	profileDir := filepath.Join(baseDir, profileName)
	exists, _, err := Exists(profileName)
	if err != nil {
		return err
	}
	if exists {
		if !overwrite {
			return fmt.Errorf("profile %q already exists; use --force to overwrite", profileName)
		}
		if !preserveExisting && !isActiveProfileDir(profileDir) {
			if err := os.RemoveAll(profileDir); err != nil {
				return fmt.Errorf("failed to remove existing profile directory %s: %w", profileDir, err)
			}
		}
	}
	if err := os.MkdirAll(profileDir, 0700); err != nil {
		return fmt.Errorf("failed to create profile directory %s: %w", profileDir, err)
	}
	cleared[profileName] = true
	return nil
}

// ImportProfile extracts a gzipped tar archive into the profiles base directory under the target profile name.
func ImportProfile(reader io.Reader, targetProfileName string, overwrite bool) error {
	return ImportProfileWithOptions(reader, targetProfileName, AgysImportOptions{Overwrite: overwrite})
}

// ImportProfileWithOptions extracts a gzipped tar archive into the profiles base directory with additional options.
func ImportProfileWithOptions(reader io.Reader, targetProfileName string, opts AgysImportOptions) error {
	if err := ValidateName(targetProfileName); err != nil {
		return fmt.Errorf("invalid target profile name: %w", err)
	}

	baseDir, err := GetBaseDir()
	if err != nil {
		return err
	}
	if err := prepareProfileImportDir(baseDir, targetProfileName, opts.Overwrite, opts.NoHistory, make(map[string]bool)); err != nil {
		return err
	}
	targetDir := filepath.Join(baseDir, targetProfileName)

	gr, err := gzip.NewReader(reader)
	if err != nil {
		return fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	var rootPrefix string

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("error reading tar archive: %w", err)
		}

		parts, err := splitAndValidateArchivePath(header.Name)
		if err != nil {
			return err
		}
		if len(parts) == 0 {
			continue
		}

		if rootPrefix == "" && validProfileNameRegex.MatchString(parts[0]) {
			rootPrefix = parts[0]
		}

		var relPath string
		if rootPrefix != "" && parts[0] == rootPrefix {
			if len(parts) == 1 {
				continue
			}
			relPath = filepath.Join(parts[1:]...)
		} else {
			relPath = filepath.Join(parts...)
		}

		targetPath := filepath.Join(targetDir, relPath)
		if err := checkTargetWithinDir(targetDir, targetPath, header.Name); err != nil {
			return err
		}

		if ShouldSkipArchiveHeader(filepath.ToSlash(relPath), header, opts.NoHistory) {
			continue
		}

		if err := extractTarEntry(tr, header, targetPath); err != nil {
			return err
		}
	}

	return nil
}

// ExportAll packages all existing profiles into a single gzipped tar archive.
func ExportAll(writer io.Writer) error {
	profiles, err := List()
	if err != nil {
		return err
	}
	if len(profiles) == 0 {
		return fmt.Errorf("no profiles found to export")
	}

	gw := gzip.NewWriter(writer)
	defer gw.Close()

	tw := tar.NewWriter(gw)
	defer tw.Close()

	baseDir, err := GetBaseDir()
	if err != nil {
		return err
	}

	sawShared := false
	for _, pName := range profiles {
		profileDir := filepath.Join(baseDir, pName)
		linked, err := writeProfileToTar(tw, baseDir, pName, profileDir, false)
		if err != nil {
			return err
		}
		if linked {
			sawShared = true
		}
	}

	if sawShared {
		if sharedDir, sErr := GetSharedHistoryDir(); sErr == nil {
			if info, statErr := os.Stat(sharedDir); statErr == nil && info.IsDir() {
				if err := writeDirTreeToTar(tw, sharedDir, "shared/antigravity-cli"); err != nil {
					return err
				}
			}
		}
	}

	if err := tw.Close(); err != nil {
		return err
	}
	return gw.Close()
}

func splitAndValidateArchivePath(rawName string) ([]string, error) {
	slashName := filepath.ToSlash(rawName)
	if strings.HasPrefix(slashName, "/") {
		return nil, fmt.Errorf("tar entry attempts directory traversal: %s", rawName)
	}
	for _, seg := range strings.Split(slashName, "/") {
		if seg == ".." {
			return nil, fmt.Errorf("tar entry attempts directory traversal: %s", rawName)
		}
	}
	cleaned := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(rawName)), "./")
	if cleaned == "" || cleaned == "." {
		return nil, nil
	}
	parts := strings.Split(cleaned, "/")
	if len(parts) == 0 || parts[0] == "" || parts[0] == "." || parts[0] == ".." {
		return nil, nil
	}
	return parts, nil
}

// ImportAll restores all profiles from a gzipped tar archive.
func ImportAll(reader io.Reader, overwrite bool) error {
	baseDir, err := GetBaseDir()
	if err != nil {
		return err
	}

	gr, err := gzip.NewReader(reader)
	if err != nil {
		return fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)

	clearedProfiles := make(map[string]bool)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("error reading tar archive: %w", err)
		}

		parts, err := splitAndValidateArchivePath(header.Name)
		if err != nil {
			return err
		}
		if len(parts) == 0 {
			continue
		}

		if len(parts) >= 2 && parts[0] == "shared" && parts[1] == "antigravity-cli" {
			if err := extractSharedHistoryEntry(tr, header, parts[2:]); err != nil {
				return err
			}
			continue
		}

		pName := parts[0]
		if !validProfileNameRegex.MatchString(pName) {
			return fmt.Errorf("archive contains invalid profile name: %s", pName)
		}

		if err := prepareProfileImportDir(baseDir, pName, overwrite, false, clearedProfiles); err != nil {
			return err
		}

		relInsideProfile := strings.Join(parts[1:], "/")
		if ShouldSkipArchiveHeader(relInsideProfile, header, false) {
			continue
		}

		targetPath := filepath.Join(baseDir, filepath.Join(parts...))
		if err := checkTargetWithinDir(baseDir, targetPath, header.Name); err != nil {
			return err
		}

		if err := extractTarEntry(tr, header, targetPath); err != nil {
			return err
		}
	}

	return nil
}

// ImportAgysState restores profiles and allowlisted global configuration files
// (mcp_shared.json, priorities.json, disabled.json, current) from a gzipped tar stream rooted at ~/.agys.
func ImportAgysState(reader io.Reader, opts AgysImportOptions) (*AgysImportResult, error) {
	if opts.Mirror && !opts.Overwrite {
		return nil, fmt.Errorf("mirror mode requires overwrite (--force)")
	}

	agysDir, err := GetAgysDir()
	if err != nil {
		return nil, err
	}
	baseDir, err := GetBaseDir()
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(agysDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create agys directory: %w", err)
	}
	if err := os.MkdirAll(baseDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create profiles directory: %w", err)
	}

	gr, err := gzip.NewReader(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	clearedProfiles := make(map[string]bool)
	importedGlobalSet := make(map[string]bool)
	result := &AgysImportResult{}

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("error reading tar archive: %w", err)
		}

		parts, err := splitAndValidateArchivePath(header.Name)
		if err != nil {
			return nil, err
		}
		if len(parts) == 0 {
			continue
		}

		if len(parts) >= 2 && parts[0] == "shared" && parts[1] == "antigravity-cli" {
			if !opts.NoHistory {
				if err := extractSharedHistoryEntry(tr, header, parts[2:]); err != nil {
					return nil, err
				}
			}
			continue
		}

		if parts[0] == "profiles" {
			if len(parts) == 1 {
				continue
			}
			pName := parts[1]
			if !validProfileNameRegex.MatchString(pName) {
				return nil, fmt.Errorf("archive contains invalid profile name: %s", pName)
			}

			if !clearedProfiles[pName] {
				if err := prepareProfileImportDir(baseDir, pName, opts.Overwrite, opts.NoHistory, clearedProfiles); err != nil {
					return nil, err
				}
				result.Profiles = append(result.Profiles, pName)
			}

			if len(parts) == 2 {
				continue
			}

			relInsideProfile := strings.Join(parts[2:], "/")
			if ShouldSkipArchiveHeader(relInsideProfile, header, opts.NoHistory) {
				continue
			}

			profileDir := filepath.Join(baseDir, pName)
			targetPath := filepath.Join(profileDir, filepath.Join(parts[2:]...))
			if err := checkTargetWithinDir(profileDir, targetPath, header.Name); err != nil {
				return nil, err
			}
			if err := extractTarEntry(tr, header, targetPath); err != nil {
				return nil, err
			}
			continue
		}

		if len(parts) == 1 && allowedGlobalImportFiles[parts[0]] && header.Typeflag == tar.TypeReg {
			targetPath := filepath.Join(agysDir, parts[0])
			if !opts.Overwrite {
				if _, statErr := os.Stat(targetPath); statErr == nil {
					continue
				}
			}
			data, err := io.ReadAll(io.LimitReader(tr, 10<<20))
			if err != nil {
				return nil, fmt.Errorf("failed to read global config %s: %w", parts[0], err)
			}
			if err := WriteFileAtomic(targetPath, data, 0600); err != nil {
				return nil, fmt.Errorf("failed to write global config %s: %w", parts[0], err)
			}
			importedGlobalSet[parts[0]] = true
			result.GlobalFiles = append(result.GlobalFiles, parts[0])
		}
	}

	if opts.Mirror {
		if err := pruneMirrorTargets(agysDir, baseDir, clearedProfiles, importedGlobalSet, result); err != nil {
			return nil, err
		}
	}

	return result, nil
}

func extractSharedHistoryEntry(tr *tar.Reader, header *tar.Header, subParts []string) error {
	if len(subParts) == 0 {
		return nil
	}
	sharedDir, err := GetSharedHistoryDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(sharedDir, 0700); err != nil {
		return fmt.Errorf("failed to create shared history directory: %w", err)
	}
	targetPath := filepath.Join(sharedDir, filepath.Join(subParts...))
	if err := checkTargetWithinDir(sharedDir, targetPath, header.Name); err != nil {
		return err
	}
	return extractTarEntry(tr, header, targetPath)
}

func pruneMirrorTargets(agysDir, baseDir string, importedProfiles, importedGlobals map[string]bool, result *AgysImportResult) error {
	if len(importedProfiles) == 0 {
		return fmt.Errorf("refusing to mirror: archive contained no profiles")
	}

	localProfiles, err := List()
	if err != nil {
		return fmt.Errorf("failed to list local profiles for mirror pruning: %w", err)
	}
	for _, p := range localProfiles {
		if importedProfiles[p] {
			continue
		}
		profileDir := filepath.Join(baseDir, p)
		if isActiveProfileDir(profileDir) {
			continue
		}
		if err := os.RemoveAll(profileDir); err != nil {
			return fmt.Errorf("failed to prune profile %q: %w", p, err)
		}
		result.PrunedProfiles = append(result.PrunedProfiles, p)
	}
	sort.Strings(result.PrunedProfiles)

	for name := range allowedGlobalImportFiles {
		if importedGlobals[name] {
			continue
		}
		targetPath := filepath.Join(agysDir, name)
		if _, statErr := os.Stat(targetPath); statErr == nil {
			if err := os.Remove(targetPath); err != nil {
				return fmt.Errorf("failed to prune global config %q: %w", name, err)
			}
			result.PrunedGlobalFiles = append(result.PrunedGlobalFiles, name)
		}
	}
	sort.Strings(result.PrunedGlobalFiles)
	return nil
}
