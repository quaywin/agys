package mcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/quaywin/agys/pkg/fsutil"
	"github.com/quaywin/agys/pkg/profile"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// SharedMcpConfigFile is the agys-wide registry of MCP servers shared by
	// every profile; merged into a profile's mcp_config.json at launch.
	SharedMcpConfigFile = "mcp_shared.json"
	// McpInjectStateFile tracks which profile entries were injected from the
	// shared registry so local servers are never overwritten and removed
	// shared servers are cleaned up on the next launch.
	McpInjectStateFile = "mcp_state.json"
)

// agysDirFile joins a file name under the agys state directory.
func agysDirFile(name string) (string, error) {
	agysDir, err := profile.GetAgysDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(agysDir, name), nil
}

// GetSharedMcpConfigPath returns the absolute path of the shared MCP registry.
func GetSharedMcpConfigPath() (string, error) {
	return agysDirFile(SharedMcpConfigFile)
}

func getMcpStatePath() (string, error) {
	return agysDirFile(McpInjectStateFile)
}

// ReadSharedMcpServers returns the MCP servers from the shared registry.
// A missing registry file yields an empty slice.
func ReadSharedMcpServers() ([]McpServerEntry, error) {
	path, err := GetSharedMcpConfigPath()
	if err != nil {
		return nil, err
	}
	topLevel, _, exists, err := loadMcpDocument(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read shared MCP registry: %w", err)
	}
	if !exists {
		return nil, nil
	}
	return decodeMcpServerEntries(topLevel["mcpServers"])
}

// AddSharedMcpServer adds (or overwrites when overwrite=true) a server in the
// shared registry.
func AddSharedMcpServer(entry McpServerEntry, overwrite bool) error {
	if err := validateMcpServerEntry(entry); err != nil {
		return err
	}

	path, err := GetSharedMcpConfigPath()
	if err != nil {
		return err
	}
	return profile.WithFileLock(nil, func() error {
		topLevel, servers, _, loadErr := loadMcpDocument(path)
		if loadErr != nil {
			return loadErr
		}
		if _, dup := servers[entry.Name]; dup && !overwrite {
			return fmt.Errorf("server %q already exists in the shared registry (use --force to overwrite)", entry.Name)
		}
		servers[entry.Name] = buildMcpServerFields(entry)
		if saveErr := saveMcpDocument(path, topLevel, servers); saveErr != nil {
			return saveErr
		}
		return setMcpSuppressedLocked(entry.Name, false)
	})
}

// RemoveSharedMcpServer removes a server from the shared registry.
func RemoveSharedMcpServer(name string) error {
	if err := validateMcpServerName(name); err != nil {
		return err
	}
	path, err := GetSharedMcpConfigPath()
	if err != nil {
		return err
	}
	return profile.WithFileLock(nil, func() error {
		topLevel, servers, _, loadErr := loadMcpDocument(path)
		if loadErr != nil {
			return loadErr
		}
		if _, found := servers[name]; !found {
			return fmt.Errorf("server %q not found in the shared registry", name)
		}
		delete(servers, name)
		if saveErr := saveMcpDocument(path, topLevel, servers); saveErr != nil {
			return saveErr
		}
		return setMcpSuppressedLocked(name, true)
	})
}

// buildMcpServerFields serializes an entry into per-server JSON fields,
// matching the stdio (command/args) and remote (url/httpUrl) conventions.
func buildMcpServerFields(entry McpServerEntry) map[string]json.RawMessage {
	fields := map[string]json.RawMessage{}
	patch := func(key string, value any) {
		raw, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return
		}
		fields[key] = raw
	}
	if entry.Command != "" {
		patch("command", entry.Command)
		if len(entry.Args) > 0 {
			patch("args", entry.Args)
		}
	}
	if entry.URL != "" {
		patch("url", entry.URL)
		if entry.Type == "http" || entry.Type == "sse" {
			patch("type", entry.Type)
		}
	}
	if len(entry.Env) > 0 {
		patch("env", entry.Env)
	}
	if len(entry.Headers) > 0 {
		patch("headers", entry.Headers)
	}
	return fields
}

// mcpServerEntryHash builds a short deterministic fingerprint of a server's
// fields so injected entries can be told apart from locally modified ones.
func mcpServerEntryHash(fields map[string]json.RawMessage) string {
	raw, err := json.Marshal(fields)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:12]
}

// hashMcpServerFields memoizes entry hashes for one reconcile pass (the same
// fields map is otherwise hashed twice — once per phase).
func hashMcpServerFields(fieldsByName map[string]map[string]json.RawMessage) map[string]string {
	hashes := make(map[string]string, len(fieldsByName))
	for name, fields := range fieldsByName {
		hashes[name] = mcpServerEntryHash(fields)
	}
	return hashes
}

// mcpInjectState tracks injected shared server names (and their content
// hashes) per profile directory, plus explicit per-profile local-only entries
// and servers removed from the shared registry (so auto-promotion never
// promotes `-p` overrides or resurrects deleted shared servers).
type mcpInjectState struct {
	Profiles   map[string]*mcpProfileInjectState `json:"profiles"`
	LocalOnly  map[string]map[string]bool        `json:"localOnly,omitempty"`
	Suppressed map[string]bool                   `json:"suppressed,omitempty"`
}

type mcpProfileInjectState struct {
	Injected map[string]string `json:"injected"`
}

func loadMcpInjectState(path string) *mcpInjectState {
	state := &mcpInjectState{Profiles: map[string]*mcpProfileInjectState{}}
	data, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	if err := json.Unmarshal(data, state); err != nil {
		return &mcpInjectState{Profiles: map[string]*mcpProfileInjectState{}}
	}
	if state.Profiles == nil {
		state.Profiles = map[string]*mcpProfileInjectState{}
	}
	return state
}

func saveMcpInjectState(path string, state *mcpInjectState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(data, '\n'), 0600)
}

func (s *mcpInjectState) isLocalOnly(profileDir, name string) bool {
	if s.LocalOnly == nil {
		return false
	}
	return s.LocalOnly[profileDir][name]
}

func (s *mcpInjectState) setLocalOnly(profileDir, name string, local bool) {
	if local {
		if s.LocalOnly == nil {
			s.LocalOnly = map[string]map[string]bool{}
		}
		if s.LocalOnly[profileDir] == nil {
			s.LocalOnly[profileDir] = map[string]bool{}
		}
		s.LocalOnly[profileDir][name] = true
		return
	}
	if s.LocalOnly == nil || s.LocalOnly[profileDir] == nil {
		return
	}
	delete(s.LocalOnly[profileDir], name)
	if len(s.LocalOnly[profileDir]) == 0 {
		delete(s.LocalOnly, profileDir)
	}
	if len(s.LocalOnly) == 0 {
		s.LocalOnly = nil
	}
}

func (s *mcpInjectState) isSuppressed(name string) bool {
	if s.Suppressed == nil {
		return false
	}
	return s.Suppressed[name]
}

func (s *mcpInjectState) setSuppressed(name string, suppressed bool) {
	if suppressed {
		if s.Suppressed == nil {
			s.Suppressed = map[string]bool{}
		}
		s.Suppressed[name] = true
		return
	}
	if s.Suppressed == nil {
		return
	}
	delete(s.Suppressed, name)
	if len(s.Suppressed) == 0 {
		s.Suppressed = nil
	}
}

func updateMcpStateLocked(mutate func(state *mcpInjectState)) error {
	statePath, err := getMcpStatePath()
	if err != nil {
		return err
	}
	origData, _ := os.ReadFile(statePath)
	state := loadMcpInjectState(statePath)
	mutate(state)
	newData, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	newData = append(newData, '\n')
	if bytesEqualTrailingNewline(origData, newData) {
		return nil
	}
	return fsutil.WriteFileAtomic(statePath, newData, 0600)
}

func setMcpLocalOnlyLocked(profileDir, name string, local bool) error {
	return updateMcpStateLocked(func(state *mcpInjectState) {
		state.setLocalOnly(profileDir, name, local)
	})
}

func setMcpSuppressedLocked(name string, suppressed bool) error {
	return updateMcpStateLocked(func(state *mcpInjectState) {
		state.setSuppressed(name, suppressed)
	})
}

// profileInjectStateFor returns (creating if needed) the state entry for a dir.
func (s *mcpInjectState) profileInjectStateFor(profileDir string) *mcpProfileInjectState {
	entry, ok := s.Profiles[profileDir]
	if !ok || entry == nil {
		entry = &mcpProfileInjectState{Injected: map[string]string{}}
		s.Profiles[profileDir] = entry
	}
	if entry.Injected == nil {
		entry.Injected = map[string]string{}
	}
	return entry
}

// seedMcpInjectStateForSync re-derives the inject state after mcp sync copied
// a profile's config wholesale: registry-owned entries (matched by name) are
// tracked with their copied content hash so registry updates keep propagating,
// while local-only entries from src stay local-only on target.
func seedMcpInjectStateForSync(srcDir, targetDir string, configData []byte) error {
	return profile.WithFileLock(nil, func() error {
		sharedPath, err := GetSharedMcpConfigPath()
		if err != nil {
			return err
		}
		_, sharedServers, _, err := loadMcpDocument(sharedPath)
		if err != nil {
			return err
		}
		_, copiedServers, err := parseMcpDocument(configData)
		if err != nil {
			return fmt.Errorf("failed to parse copied mcp_config.json: %w", err)
		}

		return updateMcpStateLocked(func(state *mcpInjectState) {
			// Preserve explicit local-only entries from src (including overrides
			// of shared servers) so the next launch never overwrites them.
			if state.LocalOnly != nil {
				delete(state.LocalOnly, targetDir)
				if len(state.LocalOnly) == 0 {
					state.LocalOnly = nil
				}
			}
			injected := map[string]string{}
			for name, fields := range copiedServers {
				if state.isLocalOnly(srcDir, name) {
					state.setLocalOnly(targetDir, name, true)
					continue
				}
				if _, isShared := sharedServers[name]; isShared {
					injected[name] = mcpServerEntryHash(fields)
				}
			}
			if len(injected) == 0 {
				delete(state.Profiles, targetDir)
			} else {
				state.profileInjectStateFor(targetDir).Injected = injected
			}
		})
	})
}

type mcpDiscoverySource struct {
	profileDir string
	configPath string
	isHost     bool
	modTime    time.Time
}

// mcpDiscoverySources returns all readable MCP config sources (profiles plus
// host ~/.gemini/config/mcp_config.json), ordered newest mtime first so the
// most recently edited definition wins when a server is first promoted.
func mcpDiscoverySources() []mcpDiscoverySource {
	seenPaths := map[string]bool{}
	var sources []mcpDiscoverySource

	add := func(profileDir string, isHost bool) {
		if profileDir == "" {
			return
		}
		cfgPath := filepath.Clean(GetMcpConfigPath(profileDir))
		if seenPaths[cfgPath] {
			return
		}
		seenPaths[cfgPath] = true
		info, err := os.Stat(cfgPath)
		if err != nil || info.IsDir() || info.Size() == 0 {
			return
		}
		sources = append(sources, mcpDiscoverySource{
			profileDir: profileDir,
			configPath: cfgPath,
			isHost:     isHost,
			modTime:    info.ModTime(),
		})
	}

	if profiles, err := profile.List(); err == nil {
		for _, p := range profiles {
			if dir, dirErr := profile.GetProfileDir(p); dirErr == nil {
				add(dir, false)
			}
		}
	}
	if realHome, err := profile.GetRealUserHome(); err == nil && realHome != "" {
		add(realHome, true)
	}

	sort.Slice(sources, func(i, j int) bool {
		if !sources[i].modTime.Equal(sources[j].modTime) {
			return sources[i].modTime.After(sources[j].modTime)
		}
		if sources[i].isHost != sources[j].isHost {
			return sources[i].isHost
		}
		return sources[i].configPath < sources[j].configPath
	})
	return sources
}

// promoteUnsharedMcpServers discovers MCP servers added outside
// `agys mcp add` (in host ~/.gemini/config/mcp_config.json or any profile's
// .gemini/config/mcp_config.json) and promotes them into sharedServers so
// every other profile receives them automatically. Entries marked LocalOnly
// (added via -p/-a or locally customized) and entries in Suppressed (removed
// from the shared registry) are skipped. When a server is promoted from a
// profile (or matches a promoted entry verbatim), that profile's inject state
// records it immediately so a later `agys mcp remove <name>` cleans it up
// even if the source profile hasn't launched in between. Returns the sorted
// list of newly promoted server names and the per-server count of non-local
// sources containing each server.
func promoteUnsharedMcpServers(currentProfileDir string, currentServers map[string]map[string]json.RawMessage, sharedServers map[string]map[string]json.RawMessage, state *mcpInjectState) (promotedNames []string, nonLocalCounts map[string]int) {
	nonLocalCounts = map[string]int{}
	currentPath := filepath.Clean(GetMcpConfigPath(currentProfileDir))
	promotedHashes := map[string]string{}
	type pendingAdopt struct {
		profileDir string
		name       string
		hash       string
	}
	var matches []pendingAdopt

	for _, src := range mcpDiscoverySources() {
		var servers map[string]map[string]json.RawMessage
		if src.configPath == currentPath {
			servers = currentServers
		} else {
			var exists bool
			var err error
			_, servers, exists, err = loadMcpDocument(src.configPath)
			if err != nil || !exists {
				continue
			}
		}
		if len(servers) == 0 {
			continue
		}
		for name, fields := range servers {
			if strings.HasPrefix(name, EphemeralSSHMcpPrefix) {
				continue
			}
			if !src.isHost && state.isLocalOnly(src.profileDir, name) {
				continue
			}
			nonLocalCounts[name]++
			if hash, newlyPromoted := promotedHashes[name]; newlyPromoted {
				if !src.isHost && mcpServerEntryHash(fields) == hash {
					matches = append(matches, pendingAdopt{src.profileDir, name, hash})
				}
				continue
			}
			if _, alreadyShared := sharedServers[name]; alreadyShared {
				continue
			}
			if state.isSuppressed(name) {
				continue
			}
			sharedServers[name] = fields
			promotedNames = append(promotedNames, name)
			hash := mcpServerEntryHash(fields)
			promotedHashes[name] = hash
			if !src.isHost {
				matches = append(matches, pendingAdopt{src.profileDir, name, hash})
			}
		}
	}

	for _, m := range matches {
		state.profileInjectStateFor(m.profileDir).Injected[m.name] = m.hash
	}
	sort.Strings(promotedNames)
	return promotedNames, nonLocalCounts
}

// reconcileSharedMcpServers applies the shared registry to a profile's server
// map in place. Pure — no I/O — so both the launch merge and the read-only
// effective view share one code path. Returns the resulting ownership set
// (names the registry owns after reconciliation, i.e. the post-reconcile
// inject-state).
//
// Ownership rules:
//   - tracked & unmodified → refreshed from shared (updated or removed)
//   - tracked & modified locally → kept as the user's own, no longer tracked
//   - untracked local entry (created here, or synced in) → never overwritten;
//     adopted only when its content exactly matches the registry
//   - absent → injected from shared
func reconcileSharedMcpServers(servers map[string]map[string]json.RawMessage, sharedServers map[string]map[string]json.RawMessage, injected map[string]string) map[string]string {
	sharedHashes := hashMcpServerFields(sharedServers)

	// Phase 1 — reconcile entries injected on a previous launch.
	for name, injectedHash := range injected {
		localFields, present := servers[name]
		if !present {
			delete(injected, name)
			continue
		}
		localHash := mcpServerEntryHash(localFields)
		_, stillShared := sharedServers[name]
		if stillShared {
			// Unmodified, or already matching the latest registry content
			// (e.g. the previous launch wrote the config but failed to
			// persist the state): refresh from shared.
			if localHash == injectedHash || localHash == sharedHashes[name] {
				delete(servers, name)
				continue
			}
			// Locally customized — the user's version wins, shared stops owning it.
			delete(injected, name)
			continue
		}
		if localHash == injectedHash {
			delete(servers, name) // removed from shared and untouched → clean up
		}
		delete(injected, name)
	}

	// Phase 2 — inject the current shared registry.
	for name, sharedFields := range sharedServers {
		if localFields, present := servers[name]; present {
			// Locally owned entry: leave it alone unless it already matches
			// the registry, in which case adopt it back into tracking.
			if mcpServerEntryHash(localFields) == sharedHashes[name] {
				injected[name] = sharedHashes[name]
			}
			continue
		}
		servers[name] = sharedFields
		injected[name] = sharedHashes[name]
	}

	return injected
}

// ApplySharedMcpServers promotes newly added MCP servers from the host and
// other profiles into the shared registry, then merges the registry into the
// profile's mcp_config.json just before agys launches agy for that profile.
// Explicit local-only entries (-p/-a) and locally customized entries are never
// overwritten or promoted; previously injected entries are updated or removed
// to mirror the registry. Unknown top-level keys and unknown per-server fields
// are preserved. Registry is written first, config second, state third, so a
// partial failure self-heals via content-hash adoption. Files are only written
// when their content actually changes — this runs on every agy launch.
func ApplySharedMcpServers(profileDir string) error {
	sharedPath, err := GetSharedMcpConfigPath()
	if err != nil {
		return err
	}

	// Cross-process lock: concurrent launches (user run + herdr hook) must not
	// interleave the registry/state read-modify-write.
	return profile.WithFileLock(nil, func() error {
		origSharedData, sharedStatErr := os.ReadFile(sharedPath)
		sharedExists := sharedStatErr == nil
		sharedTopLevel, sharedServers, _, err := loadMcpDocument(sharedPath)
		if err != nil {
			return fmt.Errorf("failed to load shared MCP registry: %w", err)
		}

		statePath, err := getMcpStatePath()
		if err != nil {
			return err
		}
		origStateData, _ := os.ReadFile(statePath)
		state := loadMcpInjectState(statePath)

		configPath := GetMcpConfigPath(profileDir)
		origConfigData, _ := os.ReadFile(configPath)
		topLevel, servers, _, err := loadMcpDocument(configPath)
		if err != nil {
			return fmt.Errorf("failed to load profile MCP config: %w", err)
		}

		promotedNames, nonLocalCounts := promoteUnsharedMcpServers(profileDir, servers, sharedServers, state)
		promoted := len(promotedNames) > 0

		prunedStale := pruneStaleEphemeralServersLocked(profileDir, servers, state)

		if !sharedExists && !promoted && !prunedStale && state.Profiles[profileDir] == nil && len(state.Suppressed) == 0 {
			return nil // nothing shared yet — leave the profile untouched
		}

		hadNonLocalBefore := make(map[string]bool, len(servers))
		for name := range servers {
			if !state.isLocalOnly(profileDir, name) {
				hadNonLocalBefore[name] = true
			}
		}

		profileState := state.profileInjectStateFor(profileDir)
		prevInjected := make(map[string]bool, len(profileState.Injected))
		for name := range profileState.Injected {
			prevInjected[name] = true
		}

		profileState.Injected = reconcileSharedMcpServers(servers, sharedServers, profileState.Injected)

		// If a previously injected shared server was edited directly on disk,
		// record it as local-only so it is never re-promoted or deleted.
		for name := range prevInjected {
			if _, stillShared := sharedServers[name]; stillShared {
				if _, stillPresent := servers[name]; stillPresent {
					if _, stillTracked := profileState.Injected[name]; !stillTracked {
						state.setLocalOnly(profileDir, name, true)
					}
				}
			}
		}

		// Prune Suppressed entries once no non-local source contains them.
		for name := range state.Suppressed {
			remaining := nonLocalCounts[name]
			if hadNonLocalBefore[name] {
				if _, stillPresent := servers[name]; !stillPresent || state.isLocalOnly(profileDir, name) {
					remaining--
				}
			}
			if remaining <= 0 {
				state.setSuppressed(name, false)
			}
		}

		// Keep the state file tidy: an empty inject set removes the entry.
		if len(profileState.Injected) == 0 {
			delete(state.Profiles, profileDir)
		}

		// Registry first, config second, state third: if the state write fails,
		// the next launch re-adopts entries whose content matches the registry.
		if promoted {
			newSharedData, err := marshalMcpDocument(sharedTopLevel, sharedServers)
			if err != nil {
				return err
			}
			if !bytesEqualTrailingNewline(origSharedData, newSharedData) {
				if err := fsutil.WriteFileAtomic(sharedPath, newSharedData, 0600); err != nil {
					return fmt.Errorf("failed to write shared MCP registry: %w", err)
				}
				fmt.Fprintf(os.Stderr, "[agys] promoted MCP server(s) to shared registry: %s\n", strings.Join(promotedNames, ", "))
			}
		}

		if !(len(servers) == 0 && len(topLevel) == 0 && len(bytes.TrimSpace(origConfigData)) == 0) {
			newConfigData, err := marshalMcpDocument(topLevel, servers)
			if err != nil {
				return err
			}
			if !bytesEqualTrailingNewline(origConfigData, newConfigData) {
				if err := fsutil.WriteFileAtomic(configPath, newConfigData, 0600); err != nil {
					return fmt.Errorf("failed to write mcp_config.json: %w", err)
				}
			}
		}

		newStateData, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal MCP inject state: %w", err)
		}
		newStateData = append(newStateData, '\n')
		if !bytesEqualTrailingNewline(origStateData, newStateData) {
			if err := fsutil.WriteFileAtomic(statePath, newStateData, 0600); err != nil {
				return fmt.Errorf("failed to save MCP inject state: %w", err)
			}
		}
		return nil
	})
}

// bytesEqualTrailingNewline compares b against want, tolerating a missing
// trailing newline on b (the on-disk form before a previous normalized write).
func bytesEqualTrailingNewline(b, want []byte) bool {
	if len(b) > 0 && !bytes.HasSuffix(b, []byte("\n")) {
		b = append(append([]byte{}, b...), '\n')
	}
	return bytes.Equal(b, want)
}

// EffectiveMcpServers returns the server set a profile will run with after the
// shared registry is merged at launch — without writing anything — together
// with the ownership set (names the registry owns after reconciliation). It
// replays the same reconciliation ApplySharedMcpServers performs, so a locally
// owned entry that shares a name with a registry server shows up as the local
// version, exactly like the profile will run it.
func EffectiveMcpServers(profileName string) ([]McpServerEntry, map[string]bool, error) {
	exists, dir, err := profile.Exists(profileName)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		return nil, nil, fmt.Errorf("profile %q does not exist", profileName)
	}

	_, servers, _, err := loadMcpDocument(GetMcpConfigPath(dir))
	if err != nil {
		return nil, nil, err
	}
	sharedPath, err := GetSharedMcpConfigPath()
	if err != nil {
		return nil, nil, err
	}
	_, sharedServers, _, err := loadMcpDocument(sharedPath)
	if err != nil {
		return nil, nil, err
	}

	injected := map[string]string{}
	if statePath, err := getMcpStatePath(); err == nil {
		if profileState := loadMcpInjectState(statePath).Profiles[dir]; profileState != nil && profileState.Injected != nil {
			injected = profileState.Injected
		}
	}

	ownedNames := reconcileSharedMcpServers(servers, sharedServers, injected)
	sharedOwned := make(map[string]bool, len(ownedNames))
	for name := range ownedNames {
		sharedOwned[name] = true
	}
	entries, err := decodeMcpServerEntries(topLevelRawMcpServers(servers))
	if err != nil {
		return nil, nil, err
	}
	return entries, sharedOwned, nil
}

// topLevelRawMcpServers re-encodes a parsed servers map into the raw
// `mcpServers` JSON form for decodeMcpServerEntries.
func topLevelRawMcpServers(servers map[string]map[string]json.RawMessage) json.RawMessage {
	raw, err := json.Marshal(servers)
	if err != nil {
		return nil
	}
	return raw
}

// LocallyOwnedMcpServerProfiles lists profiles that own a local server with
// the given name — entries the shared registry will not overwrite. Ownership
// is derived from the same reconciliation the launch merge performs.
func LocallyOwnedMcpServerProfiles(name string) ([]string, error) {
	profiles, err := profile.List()
	if err != nil {
		return nil, err
	}
	var owned []string
	for _, p := range profiles {
		entries, sharedOwned, err := EffectiveMcpServers(p)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.Name == name && !sharedOwned[name] {
				owned = append(owned, p)
				break
			}
		}
	}
	return owned, nil
}

// MergeSharedMcpForLaunch best-effort merges the shared registry into the
// profile before agy starts; a merge failure never blocks the launch.
func MergeSharedMcpForLaunch(profileDir string) {
	if err := ApplySharedMcpServers(profileDir); err != nil {
		fmt.Fprintf(os.Stderr, "[agys] warning: failed to merge shared MCP servers into %s: %v\n", profileDir, err)
	}
}
