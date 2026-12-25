package profile

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

var validProfileNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// GetRealUserHome returns the actual user home directory (e.g. /Users/username or /home/user),
// correctly stripping any active profile path (e.g. ~/.agys/profiles/<name>) when HOME is overridden.
func GetRealUserHome() (string, error) {
	if val := os.Getenv("AGYS_REAL_HOME"); val != "" {
		return filepath.Clean(val), nil
	}
	home := os.Getenv("HOME")
	if home != "" {
		agysSep := string(filepath.Separator) + ".agys"
		if idx := strings.Index(home, agysSep); idx != -1 {
			home = home[:idx]
		}
		if home == "" {
			home = "/"
		}
		return filepath.Clean(home), nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("unable to determine user home directory: %w", err)
	}
	agysSep := string(filepath.Separator) + ".agys"
	if idx := strings.Index(homeDir, agysSep); idx != -1 {
		homeDir = homeDir[:idx]
	}
	if homeDir == "" {
		homeDir = "/"
	}
	return filepath.Clean(homeDir), nil
}

// GetAgysDir returns the root configuration directory (~/.agys or $AGYS_DIR).
func GetAgysDir() (string, error) {
	if custom := os.Getenv("AGYS_DIR"); custom != "" {
		return custom, nil
	}
	realHome, err := GetRealUserHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(realHome, ".agys"), nil
}

// GetBaseDir returns the global base directory for storing profiles (~/.agys/profiles).
func GetBaseDir() (string, error) {
	agysDir, err := GetAgysDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(agysDir, "profiles"), nil
}

// GetProfileDir returns the directory path for a specific profile name.
func GetProfileDir(name string) (string, error) {
	if IsAuto(name) {
		return "", fmt.Errorf("profile name %q is a reserved system keyword", name)
	}
	if err := ValidateName(name); err != nil {
		return "", err
	}
	baseDir, err := GetBaseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(baseDir, name), nil
}

// ResolveProfileFromEnv detects the active profile name and profile directory from AGYS_PROFILE or HOME environment variable.
// If HOME points inside ~/.agys/profiles/<name>, it extracts (<name>, <profileDir>).
// Otherwise, it falls back to GetCurrent() and GetProfileDir().
func ResolveProfileFromEnv() (string, string) {
	if prof := os.Getenv("AGYS_PROFILE"); prof != "" {
		if pDir, err := GetProfileDir(prof); err == nil {
			return prof, pDir
		}
	}
	home := os.Getenv("HOME")
	if home != "" {
		agysProfiles := string(filepath.Separator) + ".agys" + string(filepath.Separator) + "profiles" + string(filepath.Separator)
		if idx := strings.Index(home, agysProfiles); idx != -1 {
			sub := home[idx+len(agysProfiles):]
			parts := strings.Split(sub, string(filepath.Separator))
			if len(parts) > 0 && parts[0] != "" {
				profName := parts[0]
				if pDir, err := GetProfileDir(profName); err == nil {
					return profName, pDir
				}
				return profName, home[:idx+len(agysProfiles)+len(profName)]
			}
		}
	}
	curr, _ := GetCurrent()
	if curr != "" && curr != "auto" {
		if pDir, err := GetProfileDir(curr); err == nil {
			return curr, pDir
		}
	}
	return curr, home
}

// ValidateName ensures profile names contain only allowed characters and are not reserved keywords.
func ValidateName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("profile name cannot be empty")
	}
	if IsAuto(name) {
		return fmt.Errorf("invalid profile name %q: reserved keyword", name)
	}
	if !validProfileNameRegex.MatchString(name) {
		return fmt.Errorf("invalid profile name %q: must contain only letters, numbers, hyphens, and underscores", name)
	}
	return nil
}

// Exists checks if a profile directory exists.
func Exists(name string) (bool, string, error) {
	profileDir, err := GetProfileDir(name)
	if err != nil {
		return false, "", err
	}
	info, err := os.Stat(profileDir)
	if os.IsNotExist(err) {
		return false, profileDir, nil
	}
	if err != nil {
		return false, profileDir, err
	}
	return info.IsDir(), profileDir, nil
}

// Create initializes a new profile folder.
func Create(name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	profileDir, err := GetProfileDir(name)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(profileDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create profile directory %s: %w", profileDir, err)
	}
	_ = EnsureKeychain(profileDir)
	_ = SyncStatusLineSettings(profileDir)
	_ = SyncHerdrIntegration(profileDir)
	_ = EnsureGitConfig(profileDir)
	_ = EnsureGlobalSkills(profileDir)
	_ = EnsureSharedHistory(profileDir)
	_ = EnsureOnboardingCompleted(profileDir)
	return profileDir, nil
}

// List returns a sorted slice of available profile names.
func List() ([]string, error) {
	baseDir, err := GetBaseDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(baseDir)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read profile directory: %w", err)
	}

	var profiles []string
	for _, entry := range entries {
		if entry.IsDir() {
			profiles = append(profiles, entry.Name())
		}
	}
	sort.Strings(profiles)
	return profiles, nil
}

// Delete removes the specified profile directory.
func Delete(name string) error {
	exists, profileDir, err := Exists(name)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("profile %q does not exist", name)
	}
	if err := os.RemoveAll(profileDir); err != nil {
		return fmt.Errorf("failed to delete profile directory %s: %w", profileDir, err)
	}

	current, _ := GetCurrentRaw()
	if current == name {
		_ = UnsetCurrent()
	}
	clearDisabledProfile(name)

	return nil
}

// Rename renames an existing profile directory to a new profile name.
func Rename(oldName, newName string) error {
	if err := ValidateName(oldName); err != nil {
		return fmt.Errorf("invalid old profile name: %w", err)
	}
	if err := ValidateName(newName); err != nil {
		return fmt.Errorf("invalid new profile name: %w", err)
	}

	exists, oldDir, err := Exists(oldName)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("profile %q does not exist", oldName)
	}

	newExists, newDir, err := Exists(newName)
	if err != nil {
		return err
	}
	if newExists {
		return fmt.Errorf("profile %q already exists", newName)
	}

	current, _ := GetCurrentRaw()

	if err := os.Rename(oldDir, newDir); err != nil {
		return fmt.Errorf("failed to rename profile directory from %s to %s: %w", oldDir, newDir, err)
	}

	renameDisabledProfile(oldName, newName)

	if current == oldName {
		if IsDisabled(newName) {
			_ = UnsetCurrent()
		} else {
			_ = SetCurrent(newName)
		}
	}

	_ = SyncHerdrIntegration(newDir)
	return nil
}

const currentProfileFilename = "current"

// GetCurrentRaw returns the raw name in ~/.agys/current without filtering disabled profiles.
func GetCurrentRaw() (string, error) {
	agysDir, err := GetAgysDir()
	if err != nil {
		return "", err
	}
	currentFile := filepath.Join(agysDir, currentProfileFilename)
	data, err := os.ReadFile(currentFile)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to read current profile file: %w", err)
	}

	name := strings.TrimSpace(string(data))
	if name == "" {
		return "", nil
	}
	if IsAuto(name) {
		return AutoProfileKeyword, nil
	}
	return name, nil
}

// GetCurrent returns the name of the currently configured default profile, or empty string if none or disabled.
func GetCurrent() (string, error) {
	name, err := GetCurrentRaw()
	if err != nil || name == "" {
		return "", err
	}
	if IsAuto(name) {
		return AutoProfileKeyword, nil
	}

	// Verify profile still exists and is enabled
	exists, _, err := Exists(name)
	if err != nil {
		return "", err
	}
	if !exists || IsDisabled(name) {
		return "", nil
	}

	return name, nil
}

// SetCurrent sets the default active profile.
func SetCurrent(name string) error {
	if IsAuto(name) {
		name = AutoProfileKeyword
	} else {
		exists, _, err := Exists(name)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("profile %q does not exist", name)
		}
		if IsDisabled(name) {
			return DisabledProfileError(name)
		}
	}

	return WithFileLock(context.Background(), func() error {
		agysDir, err := GetAgysDir()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(agysDir, 0700); err != nil {
			return fmt.Errorf("failed to create agys directory %s: %w", agysDir, err)
		}

		currentFile := filepath.Join(agysDir, currentProfileFilename)
		if err := WriteFileAtomic(currentFile, []byte(name+"\n"), 0600); err != nil {
			return fmt.Errorf("failed to write current profile file: %w", err)
		}

		return nil
	})
}

// UnsetCurrent removes the default active profile setting.
func UnsetCurrent() error {
	return WithFileLock(context.Background(), func() error {
		agysDir, err := GetAgysDir()
		if err != nil {
			return err
		}
		currentFile := filepath.Join(agysDir, currentProfileFilename)
		if err := os.Remove(currentFile); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to remove current profile file: %w", err)
		}
		return nil
	})
}

// BuildCmd constructs an exec.Cmd for running `agy` with isolated profile environment variables.
func BuildCmd(profileDir string, args ...string) *exec.Cmd {
	return BuildCmdContext(context.Background(), profileDir, args...)
}

// GetAgyPath locates the agy executable binary on the system.
func GetAgyPath() string {
	agyPath, err := exec.LookPath("agy")
	if err == nil {
		return agyPath
	}
	if userHome, errHome := GetRealUserHome(); errHome == nil {
		candidates := []string{
			filepath.Join(userHome, ".local", "bin", "agy"),
			filepath.Join(userHome, "bin", "agy"),
			filepath.Join(userHome, ".gemini", "antigravity-cli", "bin", "agy"),
			"/usr/local/bin/agy",
			"/opt/homebrew/bin/agy",
		}
		for _, candidate := range candidates {
			if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return "agy"
}

func buildIsolatedAgyCmd(ctx context.Context, profileDir string, args ...string) *exec.Cmd {
	agyPath := GetAgyPath()

	cmd := exec.CommandContext(ctx, agyPath, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	realUserHome, _ := GetRealUserHome()

	envMap := map[string]string{
		"AGYS_PROFILE":                     filepath.Base(profileDir),
		"AGYS_REAL_HOME":                   realUserHome,
		"HOME":                             profileDir,
		"USERPROFILE":                      profileDir,
		"GEMINI_DIR":                       filepath.Join(profileDir, ".gemini"),
		"GEMINI_CLI_DIR":                   filepath.Join(profileDir, ".gemini", "antigravity-cli"),
		"ANTIGRAVITY_DIR":                  filepath.Join(profileDir, ".gemini", "antigravity-cli"),
		"XDG_CONFIG_HOME":                  filepath.Join(profileDir, ".config"),
		"XDG_DATA_HOME":                    filepath.Join(profileDir, ".local", "share"),
		"XDG_CACHE_HOME":                   filepath.Join(profileDir, ".cache"),
		"HERDR_CONFIG_PATH":                GetHerdrConfigPath(),
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "true",
	}
	applySharedCacheEnv(envMap, realUserHome)

	if os.Getenv("GIT_CONFIG_GLOBAL") == "" {
		profileGitConfig := filepath.Join(profileDir, ".gitconfig")
		if _, err := os.Stat(profileGitConfig); err == nil {
			envMap["GIT_CONFIG_GLOBAL"] = profileGitConfig
		} else if realUserHome != "" {
			realGitConfig := filepath.Join(realUserHome, ".gitconfig")
			if _, err := os.Stat(realGitConfig); err == nil {
				envMap["GIT_CONFIG_GLOBAL"] = realGitConfig
			}
		}
	}

	// Ensure PATH retains real user binary locations and prevents stale profile binaries from shadowing agys
	envMap["PATH"] = SanitizeProfilePath(os.Getenv("PATH"), realUserHome, profileDir)

	cmd.Env = SanitizeAgyEnv(os.Environ(), envMap)
	return cmd
}

func isProfileLocalPath(p string) bool {
	if p == "" {
		return false
	}
	slashed := filepath.ToSlash(filepath.Clean(p))
	if strings.Contains(slashed, "/.agys/profiles/") || strings.HasSuffix(slashed, "/.agys/profiles") {
		return true
	}
	if baseDir, err := GetBaseDir(); err == nil && baseDir != "" {
		baseSlashed := filepath.ToSlash(filepath.Clean(baseDir))
		if slashed == baseSlashed || strings.HasPrefix(slashed, baseSlashed+"/") {
			return true
		}
	}
	return false
}

// SharedCacheEnv returns redirected shared cache and toolchain environment variables for realUserHome
// while preserving any existing user-configured variables outside .agys/profiles.
func SharedCacheEnv(realUserHome string) map[string]string {
	envMap := make(map[string]string)
	applySharedCacheEnv(envMap, realUserHome)
	return envMap
}

func applyNPMCasePair(envMap map[string]string, upperKey, lowerKey, sharedPath string) {
	upper := os.Getenv(upperKey)
	lower := os.Getenv(lowerKey)
	if isProfileLocalPath(lower) {
		envMap[lowerKey] = sharedPath
	}
	if upper == "" && lower == "" {
		envMap[upperKey] = sharedPath
	} else if isProfileLocalPath(upper) || (upper == "" && isProfileLocalPath(lower)) {
		envMap[upperKey] = sharedPath
	}
}

// applySharedCacheEnv redirects heavy tool caches, toolchains, and runtime managers to realUserHome
// so multiple isolated profiles do not duplicate multi-gigabyte caches or SDKs on disk.
// Existing user-configured environment variables outside .agys/profiles are preserved.
func applySharedCacheEnv(envMap map[string]string, realUserHome string) {
	if realUserHome == "" {
		return
	}

	type envPathDefault struct {
		key string
		rel []string
	}

	sharedDirs := []envPathDefault{
		// Core tool caches and toolchains
		{"XDG_CACHE_HOME", []string{".cache"}},
		{"RUSTUP_HOME", []string{".rustup"}},
		{"CARGO_HOME", []string{".cargo"}},
		{"GOPATH", []string{"go"}},
		// Explicit overrides for tools that ignore XDG_CACHE_HOME (especially on macOS).
		{"UV_CACHE_DIR", []string{".cache", "uv"}},
		{"PIP_CACHE_DIR", []string{".cache", "pip"}},
		{"HF_HOME", []string{".cache", "huggingface"}},
		{"TORCH_HOME", []string{".cache", "torch"}},
		{"YARN_CACHE_FOLDER", []string{".cache", "yarn"}},
		{"BUN_INSTALL_CACHE_DIR", []string{".bun", "install", "cache"}},
		{"PUPPETEER_CACHE_DIR", []string{".cache", "puppeteer"}},
		// Shared runtime / version managers so SDKs and libraries aren't reinstalled per profile.
		{"MISE_DATA_DIR", []string{".local", "share", "mise"}},
		{"MISE_CACHE_DIR", []string{".cache", "mise"}},
		{"UV_PYTHON_INSTALL_DIR", []string{".local", "share", "uv", "python"}},
		{"UV_TOOL_DIR", []string{".local", "share", "uv", "tools"}},
		{"UV_TOOL_BIN_DIR", []string{".local", "bin"}},
		{"HEX_HOME", []string{".hex"}},
		{"MIX_HOME", []string{".mix"}},
		{"NVM_DIR", []string{".nvm"}},
		{"VOLTA_HOME", []string{".volta"}},
		{"BUN_INSTALL", []string{".bun"}},
		{"PYENV_ROOT", []string{".pyenv"}},
		{"ASDF_DATA_DIR", []string{".asdf"}},
		{"RBENV_ROOT", []string{".rbenv"}},
		{"GRADLE_USER_HOME", []string{".gradle"}},
		{"PUB_CACHE", []string{".pub-cache"}},
		{"CP_HOME_DIR", []string{".cocoapods"}},
	}

	var sharedNpmDevDir string
	if runtime.GOOS == "darwin" {
		sharedDirs = append(sharedDirs,
			envPathDefault{"GOCACHE", []string{"Library", "Caches", "go-build"}},
			envPathDefault{"PLAYWRIGHT_BROWSERS_PATH", []string{"Library", "Caches", "ms-playwright"}},
			envPathDefault{"ELECTRON_CACHE", []string{"Library", "Caches", "electron"}},
			envPathDefault{"HOMEBREW_CACHE", []string{"Library", "Caches", "Homebrew"}},
			envPathDefault{"DENO_DIR", []string{"Library", "Caches", "deno"}},
			envPathDefault{"COMPOSER_CACHE_DIR", []string{"Library", "Caches", "composer"}},
			envPathDefault{"FNM_DIR", []string{"Library", "Application Support", "fnm"}},
			envPathDefault{"PNPM_HOME", []string{"Library", "pnpm"}},
		)
		sharedNpmDevDir = filepath.Join(realUserHome, "Library", "Caches", "node-gyp")
	} else {
		sharedDirs = append(sharedDirs,
			envPathDefault{"GOCACHE", []string{".cache", "go-build"}},
			envPathDefault{"PLAYWRIGHT_BROWSERS_PATH", []string{".cache", "ms-playwright"}},
			envPathDefault{"ELECTRON_CACHE", []string{".cache", "electron"}},
			envPathDefault{"HOMEBREW_CACHE", []string{".cache", "Homebrew"}},
			envPathDefault{"DENO_DIR", []string{".cache", "deno"}},
			envPathDefault{"COMPOSER_CACHE_DIR", []string{".cache", "composer"}},
			envPathDefault{"FNM_DIR", []string{".local", "share", "fnm"}},
			envPathDefault{"PNPM_HOME", []string{".local", "share", "pnpm"}},
		)
		sharedNpmDevDir = filepath.Join(realUserHome, ".cache", "node-gyp")
	}

	for _, item := range sharedDirs {
		existing := os.Getenv(item.key)
		if existing == "" || isProfileLocalPath(existing) {
			parts := append([]string{realUserHome}, item.rel...)
			envMap[item.key] = filepath.Join(parts...)
		}
	}

	// Respect lowercase npm_config_* if configured outside .agys/profiles, and
	// override both casings if either points inside a profile directory.
	applyNPMCasePair(envMap, "NPM_CONFIG_CACHE", "npm_config_cache", filepath.Join(realUserHome, ".npm"))
	applyNPMCasePair(envMap, "NPM_CONFIG_DEVDIR", "npm_config_devdir", sharedNpmDevDir)

	// Only default GOMODCACHE when GOPATH is also defaulted to realUserHome/go,
	// or when GOMODCACHE itself points inside a profile directory.
	existingGoMod := os.Getenv("GOMODCACHE")
	if isProfileLocalPath(existingGoMod) || (existingGoMod == "" && envMap["GOPATH"] == filepath.Join(realUserHome, "go")) {
		envMap["GOMODCACHE"] = filepath.Join(realUserHome, "go", "pkg", "mod")
	}
}

// BuildCmdContext constructs an exec.Cmd with context cancellation for running `agy` with isolated profile environment variables.
func BuildCmdContext(ctx context.Context, profileDir string, args ...string) *exec.Cmd {
	_ = EnsureKeychain(profileDir)
	_ = SyncHerdrIntegration(profileDir)
	_ = EnsureGitConfig(profileDir)
	_ = EnsureGlobalSkills(profileDir)
	_ = EnsureSharedHistory(profileDir)
	CleanStaleProfileBinaries(profileDir)

	return buildIsolatedAgyCmd(ctx, profileDir, args...)
}

// BuildACPCmdContext constructs a fast-start exec.Cmd for `agy acp`, deferring non-critical housekeeping
// (global skills symlink, Herdr hook sync, binary cleanup) out of the synchronous ACP launch path.
func BuildACPCmdContext(ctx context.Context, profileDir string, args ...string) *exec.Cmd {
	_ = EnsureKeychain(profileDir)
	_ = EnsureGitConfig(profileDir)

	return buildIsolatedAgyCmd(ctx, profileDir, args...)
}

// SanitizeAgyEnv prepares an environment variable slice for executing `agy`:
//  1. It strips SSH variables (SSH_CLIENT, SSH_CONNECTION, SSH_TTY) to prevent
//     agy's remote terminal detection logic from sending uncoordinated DA2 escape queries (\x1b[>c) to /dev/tty,
//     which causes phantom sequences like "0;0c[>1;0;0c" to leak into the interactive prompt across network/SSH bridges.
//  2. It ensures TERM_PROGRAM is populated so agy recognizes the host terminal multiplexer and skips
//     terminal probing routines (Resolution order: envMap > baseEnv > host os.Getenv > "herdr" (if in Herdr) > "agys").
//  3. It applies specified overrides from envMap without producing duplicate keys.
func SanitizeAgyEnv(baseEnv []string, envMap map[string]string) []string {
	if baseEnv == nil {
		baseEnv = os.Environ()
	}

	mergedMap := make(map[string]string, len(envMap)+1)
	for k, v := range envMap {
		mergedMap[k] = v
	}

	// Ensure TERM_PROGRAM is populated with a non-empty value
	if tp, ok := mergedMap["TERM_PROGRAM"]; !ok || tp == "" {
		resolvedTP := ""
		// 1. Check baseEnv first (prevents host OS environment leak into isolated/testing environments)
		for _, e := range baseEnv {
			if strings.HasPrefix(e, "TERM_PROGRAM=") {
				parts := strings.SplitN(e, "=", 2)
				if len(parts) == 2 && parts[1] != "" {
					resolvedTP = parts[1]
				}
			}
		}
		// 2. Fall back to host process environment, Herdr, or default to "agys"
		if resolvedTP == "" {
			if hostTP := os.Getenv("TERM_PROGRAM"); hostTP != "" {
				resolvedTP = hostTP
			} else if IsInHerdrEnvironment() {
				resolvedTP = "herdr"
			} else {
				resolvedTP = "agys"
			}
		}
		mergedMap["TERM_PROGRAM"] = resolvedTP
	}

	newEnv := make([]string, 0, len(baseEnv)+len(mergedMap))
	seen := make(map[string]bool, len(mergedMap))

	for _, e := range baseEnv {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 {
			key := parts[0]
			// Strip SSH variables to disable agy's remote DA2 probe
			if key == "SSH_CLIENT" || key == "SSH_CONNECTION" || key == "SSH_TTY" {
				continue
			}
			if newVal, ok := mergedMap[key]; ok {
				if !seen[key] {
					newEnv = append(newEnv, key+"="+newVal)
					seen[key] = true
				}
				continue
			}
		}
		newEnv = append(newEnv, e)
	}

	for k, v := range mergedMap {
		if !seen[k] {
			newEnv = append(newEnv, k+"="+v)
		}
	}

	return newEnv
}

// CleanStaleProfileBinaries removes any orphaned or accidentally created agys binaries inside a profile directory.
func CleanStaleProfileBinaries(profileDir string) {
	if profileDir == "" {
		return
	}
	staleTargets := []string{
		filepath.Join(profileDir, ".local", "bin", "agys"),
		filepath.Join(profileDir, "go", "bin", "agys"),
	}
	for _, target := range staleTargets {
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			_ = os.Remove(target)
		}
	}
}

// SanitizeProfilePath cleans and prioritizes PATH for executing child processes under profileDir:
// 1. Places real user binary locations (.local/bin, go/bin, Homebrew, /usr/local/bin) at the front of PATH.
// 2. Removes any stale or shadowed .local/bin, go/bin, or binary paths inside .agys/profiles.
// 3. Removes directories from other profiles to prevent cross-profile leakage.
// 4. Preserves system paths and user tools while eliminating duplicate entries.
func SanitizeProfilePath(pathEnv string, realUserHome string, profileDir string) string {
	var candidates []string
	if realUserHome != "" {
		candidates = []string{
			filepath.Join(realUserHome, ".local", "bin"),
			filepath.Join(realUserHome, "go", "bin"),
			"/opt/homebrew/bin",
			"/opt/homebrew/sbin",
			"/usr/local/bin",
		}
	}

	baseDir, _ := GetBaseDir()
	var cleanBaseDir string
	if baseDir != "" {
		cleanBaseDir = filepath.Clean(baseDir)
	}
	var cleanCurrentProfile string
	if profileDir != "" {
		cleanCurrentProfile = filepath.Clean(profileDir)
	}

	var result []string
	seen := make(map[string]bool)

	// 1. Prepend valid real user binary candidate directories first
	for _, c := range candidates {
		cleanC := filepath.Clean(c)
		if info, err := os.Stat(cleanC); err == nil && info.IsDir() {
			if !seen[cleanC] {
				seen[cleanC] = true
				result = append(result, cleanC)
			}
		}
	}

	// 2. Filter and deduplicate entries from existing pathEnv
	for _, p := range filepath.SplitList(pathEnv) {
		if strings.TrimSpace(p) == "" {
			continue
		}
		cleanP := filepath.Clean(p)

		// Filter out any directory inside ~/.agys/profiles
		if (cleanBaseDir != "" && strings.HasPrefix(cleanP, cleanBaseDir+string(filepath.Separator))) ||
			strings.Contains(cleanP, ".agys"+string(filepath.Separator)+"profiles") {
			// Never allow .local/bin or go/bin directories from within any profile
			sep := string(filepath.Separator)
			if strings.Contains(cleanP, sep+".local"+sep) || strings.HasSuffix(cleanP, sep+".local") ||
				strings.Contains(cleanP, sep+"go"+sep+"bin") || strings.HasSuffix(cleanP, sep+"go"+sep+"bin") {
				continue
			}
			// Never allow directories from other profiles
			if cleanCurrentProfile != "" && !strings.HasPrefix(cleanP, cleanCurrentProfile+string(filepath.Separator)) {
				continue
			}
		}

		if !seen[cleanP] {
			seen[cleanP] = true
			result = append(result, cleanP)
		}
	}

	return strings.Join(result, string(os.PathListSeparator))
}

// GetUnifiedSessionMarkerPath returns the legacy top-level marker file path for agy unified auth sessions.
func GetUnifiedSessionMarkerPath(profileDir string) string {
	return filepath.Join(profileDir, ".gemini", "antigravity-unified-session")
}

// GetUnifiedSessionMarkerPaths returns all unified auth session marker file paths checked by agy CLI/IDE.
func GetUnifiedSessionMarkerPaths(profileDir string) []string {
	return []string{
		filepath.Join(profileDir, ".gemini", "antigravity-unified-session"),
		filepath.Join(profileDir, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified-session"),
		filepath.Join(profileDir, ".gemini", "antigravity", "antigravity-oauth-token-unified-session"),
		filepath.Join(profileDir, ".gemini", "antigravity-ide", "antigravity-oauth-token-unified-session"),
	}
}

// GetUnifiedTokenFilePaths returns all candidate unified OAuth token file paths for a profile directory.
func GetUnifiedTokenFilePaths(profileDir string) []string {
	return []string{
		filepath.Join(profileDir, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified"),
		filepath.Join(profileDir, ".gemini", "antigravity", "antigravity-oauth-token-unified"),
		filepath.Join(profileDir, ".gemini", "antigravity-ide", "antigravity-oauth-token-unified"),
	}
}

// GetLegacyTokenFilePaths returns all candidate legacy OAuth token file paths for a profile directory.
func GetLegacyTokenFilePaths(profileDir string) []string {
	return []string{
		filepath.Join(profileDir, ".gemini", "antigravity-cli", "antigravity-oauth-token"),
		filepath.Join(profileDir, ".gemini", "antigravity", "antigravity-oauth-token"),
		filepath.Join(profileDir, ".gemini", "jetski-standalone-oauth-token"),
		filepath.Join(profileDir, ".gemini", "antigravity-cli", "jetski-standalone-oauth-token"),
		filepath.Join(profileDir, ".gemini", "antigravity", "jetski-standalone-oauth-token"),
		filepath.Join(profileDir, ".gemini", "antigravity-ide", "antigravity-oauth-token"),
		filepath.Join(profileDir, ".gemini", "oauth_creds.json"),
	}
}

// GetTokenFilePaths returns all candidate token file paths for a profile directory in priority order.
func GetTokenFilePaths(profileDir string) []string {
	unified := GetUnifiedTokenFilePaths(profileDir)
	legacy := GetLegacyTokenFilePaths(profileDir)
	paths := make([]string, 0, len(unified)+len(legacy))
	paths = append(paths, unified...)
	paths = append(paths, legacy...)
	return paths
}

// ReadRawTokenData reads token data from the first existing candidate file in profileDir.
func ReadRawTokenData(profileDir string) ([]byte, error) {
	for _, p := range GetTokenFilePaths(profileDir) {
		data, err := os.ReadFile(p)
		if err == nil && len(bytes.TrimSpace(data)) > 0 {
			return data, nil
		}
	}
	return nil, fmt.Errorf("token file not found (not logged in)")
}

// HasProfileToken quickly checks whether profileName has at least one existing non-empty token file on disk.
func HasProfileToken(profileName string) bool {
	profileDir, err := GetProfileDir(profileName)
	if err != nil {
		return false
	}
	for _, p := range GetTokenFilePaths(profileDir) {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Size() > 0 {
			return true
		}
	}
	return false
}

func isUnifiedTokenJSON(rawJSON string) bool {
	var meta struct {
		Unified bool `json:"unified"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &meta); err != nil {
		return false
	}
	return meta.Unified
}

func hasUnifiedTokenFile(profileDir string) bool {
	for _, p := range GetUnifiedTokenFilePaths(profileDir) {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Size() > 0 {
			return true
		}
	}
	return false
}

// WriteTokenToProfile writes token JSON to standard token file paths in profileDir.
// It skips writing to files whose content is already identical to rawJSON to avoid unnecessary fsync disk I/O.
func WriteTokenToProfile(profileDir string, rawJSON string) error {
	trimmed := []byte(strings.TrimSpace(rawJSON) + "\n")
	unified := isUnifiedTokenJSON(rawJSON) || hasUnifiedTokenFile(profileDir)

	var paths []string
	if unified {
		paths = GetUnifiedTokenFilePaths(profileDir)
	} else {
		paths = GetLegacyTokenFilePaths(profileDir)
	}

	for _, p := range paths {
		if existing, err := os.ReadFile(p); err == nil {
			if bytes.Equal(existing, trimmed) {
				continue
			}
		}
		_ = os.MkdirAll(filepath.Dir(p), 0700)
		_ = WriteFileAtomic(p, trimmed, 0600)
	}

	if unified {
		for _, markerPath := range GetUnifiedSessionMarkerPaths(profileDir) {
			if _, err := os.Stat(markerPath); os.IsNotExist(err) {
				_ = os.MkdirAll(filepath.Dir(markerPath), 0700)
				_ = WriteFileAtomic(markerPath, []byte{}, 0600)
			}
		}
	}
	return nil
}

// SyncAllTokenLocations synchronizes existing token data across all standard token paths in profileDir.
func SyncAllTokenLocations(profileDir string) error {
	data, err := ReadRawTokenData(profileDir)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return WriteTokenToProfile(profileDir, string(data))
}

const (
	keychainServiceName        = "gemini"
	keychainLegacyAccountName  = "antigravity"
	keychainUnifiedAccountName = "antigravity-unified"
)

var (
	keychainDeleteAccountFn = func(ctx context.Context, account string) {
		_ = exec.CommandContext(ctx, "security", "delete-generic-password", "-s", keychainServiceName, "-a", account).Run()
	}
	keychainFindAccountFn = func(ctx context.Context, account string) ([]byte, error) {
		return exec.CommandContext(ctx, "security", "find-generic-password", "-s", keychainServiceName, "-a", account, "-w").Output()
	}
	keychainSetAccountFn = func(ctx context.Context, account, value string) {
		_ = exec.CommandContext(ctx, "security", "add-generic-password", "-s", keychainServiceName, "-a", account, "-w", value, "-U").Run()
	}
)

// HasUnifiedSessionMarker reports whether any unified session marker file exists in profileDir.
func HasUnifiedSessionMarker(profileDir string) bool {
	for _, markerPath := range GetUnifiedSessionMarkerPaths(profileDir) {
		if fi, err := os.Stat(markerPath); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func hasUnifiedSessionMarker(profileDir string) bool {
	return HasUnifiedSessionMarker(profileDir)
}

func decodeKeychainTokenPayload(out []byte) (rawJSON string, accessToken string, refreshToken string, ok bool) {
	tokenStr := strings.TrimSpace(string(out))
	if tokenStr == "" {
		return "", "", "", false
	}
	rawJSON = tokenStr
	if strings.HasPrefix(tokenStr, "go-keyring-base64:") {
		b64Part := strings.TrimPrefix(tokenStr, "go-keyring-base64:")
		decoded, decodeErr := base64.StdEncoding.DecodeString(b64Part)
		if decodeErr == nil {
			rawJSON = string(decoded)
		}
	}

	var keyTok struct {
		Token struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		} `json:"token"`
	}
	if json.Unmarshal([]byte(rawJSON), &keyTok) != nil || keyTok.Token.AccessToken == "" {
		return "", "", "", false
	}
	return rawJSON, keyTok.Token.AccessToken, keyTok.Token.RefreshToken, true
}

func readKeychainToken(ctx context.Context, preferUnified bool) (account string, rawJSON string, accessToken string, refreshToken string, found bool) {
	accounts := []string{keychainLegacyAccountName, keychainUnifiedAccountName}
	if preferUnified {
		accounts = []string{keychainUnifiedAccountName, keychainLegacyAccountName}
	}
	for _, acct := range accounts {
		secCtx, secCancel := context.WithTimeout(ctx, 3*time.Second)
		out, err := keychainFindAccountFn(secCtx, acct)
		secCancel()
		if err != nil || len(bytes.TrimSpace(out)) == 0 {
			continue
		}
		if raw, acc, ref, ok := decodeKeychainTokenPayload(out); ok {
			return acct, raw, acc, ref, true
		}
	}
	return "", "", "", "", false
}

// ClearKeychainToken removes the cached generic password items from macOS Keychain.
// This forces `agy` to load the profile-isolated token file from disk instead of using a stale token from another profile.
func ClearKeychainToken() {
	if runtime.GOOS == "darwin" && os.Getenv("AGYS_SKIP_KEYCHAIN") != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		keychainDeleteAccountFn(ctx, keychainLegacyAccountName)
		keychainDeleteAccountFn(ctx, keychainUnifiedAccountName)
	}
}

// SyncDiskTokenToKeychain loads the profile's isolated token file from disk and seeds macOS Keychain if present.
func SyncDiskTokenToKeychain(profileDir string) {
	if runtime.GOOS != "darwin" || os.Getenv("AGYS_SKIP_KEYCHAIN") == "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = WithKeychainLock(ctx, func() error {
		data, err := ReadRawTokenData(profileDir)
		if err != nil || len(bytes.TrimSpace(data)) == 0 {
			ClearKeychainToken()
			return nil
		}

		var tok struct {
			Token struct {
				AccessToken string `json:"access_token"`
			} `json:"token"`
		}
		if json.Unmarshal(data, &tok) != nil || tok.Token.AccessToken == "" {
			ClearKeychainToken()
			return nil
		}

		account := keychainLegacyAccountName
		otherAccount := keychainUnifiedAccountName
		if isUnifiedTokenJSON(string(data)) || hasUnifiedTokenFile(profileDir) {
			account = keychainUnifiedAccountName
			otherAccount = keychainLegacyAccountName
		}

		b64Val := "go-keyring-base64:" + base64.StdEncoding.EncodeToString(bytes.TrimSpace(data))
		secCtx, secCancel := context.WithTimeout(ctx, 3*time.Second)
		defer secCancel()
		keychainDeleteAccountFn(secCtx, otherAccount)
		keychainSetAccountFn(secCtx, account, b64Val)
		return nil
	})
}

// ReadTokenFromDir reads the oauth token file directly from a profile directory path.
func ReadTokenFromDir(profileDir string) (*OAuthToken, error) {
	data, err := ReadRawTokenData(profileDir)
	if err != nil {
		return nil, err
	}

	var oauthToken OAuthToken
	if err := json.Unmarshal(data, &oauthToken); err != nil {
		return nil, fmt.Errorf("failed to parse token JSON: %w", err)
	}
	return &oauthToken, nil
}

// InvalidateAccountCaches removes cached account metadata (email, tier, quota, project ID)
// so re-authenticating or switching accounts in a profile does not serve stale data.
func InvalidateAccountCaches(profileDir string) {
	if profileDir == "" {
		return
	}
	for _, name := range []string{emailFilename, tierCacheFilename, quotaCacheFilename, projectIDFilename, noProjectCacheFilename} {
		_ = os.Remove(filepath.Join(profileDir, name))
	}
}

// SyncKeychainTokenToDisk captures any new token saved to macOS Keychain (e.g. after login) and persists it to the profile directory.
// If initialRefreshToken was non-empty before agy ran, but the disk token is missing after agy ran (e.g. user logged out),
// it invalidates account caches and refrains from restoring stale Keychain tokens.
func SyncKeychainTokenToDisk(profileDir string, initialRefreshToken string) {
	if runtime.GOOS != "darwin" || os.Getenv("AGYS_SKIP_KEYCHAIN") == "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = WithKeychainLock(ctx, func() error {
		defer ClearKeychainToken()

		// Read disk token AFTER agy execution
		diskTok, readDiskErr := ReadTokenFromDir(profileDir)

		preferUnified := hasUnifiedTokenFile(profileDir) || hasUnifiedSessionMarker(profileDir)
		acct, rawJSON, keyAccessToken, keyRefreshToken, found := readKeychainToken(ctx, preferUnified)
		if !found {
			// Keychain is empty
			if initialRefreshToken != "" && readDiskErr != nil {
				// Token was present before execution, but disk token was deleted during execution (e.g. user typed /logout)
				InvalidateAccountCaches(profileDir)
			}
			return nil
		}

		// Case 1: Disk token exists after agy run (agy wrote token to disk during run or updated it)
		if readDiskErr == nil && diskTok != nil && diskTok.Token.AccessToken != "" {
			// If initialRefreshToken was recorded and keyTok's refresh token differs from initialRefreshToken,
			// keyTok MUST belong to another profile that ran concurrently and wrote to macOS Keychain.
			// We must reject keyTok and keep diskTok intact.
			if initialRefreshToken != "" && keyRefreshToken != "" && keyRefreshToken != initialRefreshToken {
				fmt.Fprintf(os.Stderr, "[agys] Warning: Keychain token belongs to another profile (refresh token mismatch). Keeping isolated profile token on disk.\n")
				return nil
			}

			// If disk token already has a refresh token and keyTok has a different refresh token, reject it
			if diskTok.Token.RefreshToken != "" && keyRefreshToken != "" && keyRefreshToken != diskTok.Token.RefreshToken {
				fmt.Fprintf(os.Stderr, "[agys] Warning: Keychain token mismatch detected. Keeping isolated profile token on disk.\n")
				return nil
			}

			// If Keychain token has a refreshed access token (same account/refresh token), persist to disk
			if keyAccessToken != diskTok.Token.AccessToken {
				cachePath := filepath.Join(profileDir, emailFilename)
				_ = os.Remove(cachePath) // Force email re-fetch for updated token

				_ = WriteTokenToProfile(profileDir, rawJSON)
			}
			return nil
		}

		// Case 2: Disk token does NOT exist after agy run (e.g. user typed /logout, or fresh profile)
		// Check if Keychain contains a NEW token from a fresh login during the session
		if keyAccessToken != "" {
			if initialRefreshToken != "" && keyRefreshToken == initialRefreshToken {
				// Keychain still contains the OLD token from before /logout, but user logged out without logging in to a new account.
				// Do NOT restore the old token. Clean up account caches.
				InvalidateAccountCaches(profileDir)
				return nil
			}

			// User logged in to a new account (or fresh login on empty profile)! Save new token from Keychain to disk.
			InvalidateAccountCaches(profileDir)

			if acct == keychainUnifiedAccountName && !isUnifiedTokenJSON(rawJSON) {
				// Ensure unified Keychain items persist to unified token paths even if the JSON omitted "unified":true.
				for _, p := range GetUnifiedTokenFilePaths(profileDir) {
					_ = os.MkdirAll(filepath.Dir(p), 0700)
					_ = WriteFileAtomic(p, []byte(strings.TrimSpace(rawJSON)+"\n"), 0600)
				}
			}
			_ = WriteTokenToProfile(profileDir, rawJSON)
			return nil
		}

		// Case 3: Disk token does not exist AND Keychain is empty
		if initialRefreshToken != "" {
			// Profile had a token before, but user logged out and did not log back in
			InvalidateAccountCaches(profileDir)
		}

		return nil
	})
}

// EnsureKeychain links the profile's Library/Keychains directory to the user's main Library/Keychains on macOS.
// This prevents macOS SecurityAgent from showing system UI popup dialogs ("A keychain cannot be found")
// while avoiding running security CLI commands that prompt for passwords.
func EnsureKeychain(profileDir string) error {
	if runtime.GOOS != "darwin" {
		return nil
	}

	SyncDiskTokenToKeychain(profileDir)

	userHome, err := GetRealUserHome()
	if err != nil {
		return nil
	}

	realKeychainsDir := filepath.Join(userHome, "Library", "Keychains")
	if _, err := os.Stat(realKeychainsDir); os.IsNotExist(err) {
		return nil
	}

	profileLibDir := filepath.Join(profileDir, "Library")
	if err := os.MkdirAll(profileLibDir, 0700); err != nil {
		return fmt.Errorf("failed to create Library directory in profile: %w", err)
	}

	profileKeychainsDir := filepath.Join(profileLibDir, "Keychains")

	// If profileKeychainsDir exists, check if it's already symlinked correctly
	if info, err := os.Lstat(profileKeychainsDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(profileKeychainsDir)
			if err == nil && target == realKeychainsDir {
				return nil
			}
			// Remove outdated symlink
			_ = os.Remove(profileKeychainsDir)
		} else {
			// Remove existing directory to replace with symlink
			_ = os.RemoveAll(profileKeychainsDir)
		}
	}

	// Create symlink from profile's Library/Keychains -> user's main Library/Keychains
	if err := os.Symlink(realKeychainsDir, profileKeychainsDir); err != nil {
		return fmt.Errorf("failed to symlink Keychains directory: %w", err)
	}

	return nil
}

// IsCLIConfigured checks if a profile has CLI authentication configured.
func IsCLIConfigured(name string) bool {
	return HasProfileToken(name)
}

// IsIDEConfigured checks if a profile has IDE user data configured/initialized.
func IsIDEConfigured(name string) bool {
	profileDir, err := GetProfileDir(name)
	if err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(profileDir, "ide-data", "User")); err == nil {
		return true
	}
	entries, err := os.ReadDir(filepath.Join(profileDir, "ide-data"))
	return err == nil && len(entries) > 0
}

// GetProfileBrainDirs returns all valid brain directories for a profile (.gemini/antigravity-cli/brain, .gemini/antigravity/brain).
func GetProfileBrainDirs(profileDir string) []string {
	var dirs []string
	cliBrain := filepath.Join(profileDir, ".gemini", "antigravity-cli", "brain")
	if info, err := os.Stat(cliBrain); err == nil && info.IsDir() {
		dirs = append(dirs, cliBrain)
	}
	appBrain := filepath.Join(profileDir, ".gemini", "antigravity", "brain")
	if info, err := os.Stat(appBrain); err == nil && info.IsDir() {
		dirs = append(dirs, appBrain)
	}
	if len(dirs) == 0 {
		dirs = append(dirs, cliBrain)
	}
	return dirs
}

// GetConfigSummary returns a formatted summary of configured tools for a profile ("CLI, IDE", "CLI", "IDE", or "-").
func GetConfigSummary(name string) string {
	cli := IsCLIConfigured(name)
	ide := IsIDEConfigured(name)
	if cli && ide {
		return "CLI, IDE"
	}
	if cli {
		return "CLI"
	}
	if ide {
		return "IDE"
	}
	return "-"
}
