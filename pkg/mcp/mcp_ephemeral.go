package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/quaywin/agys/pkg/fsutil"
	"github.com/quaywin/agys/pkg/profile"
)

// EphemeralSSHMcpPrefix marks session-scoped SSH MCP servers injected by `agys ssh`.
// They are never promoted to the shared registry and stale entries from dead PIDs are pruned.
const EphemeralSSHMcpPrefix = "agys-ssh-"

// NewEphemeralSSHMcpName returns a unique session-scoped MCP server name encoding the current PID.
func NewEphemeralSSHMcpName() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s%d-%s", EphemeralSSHMcpPrefix, os.Getpid(), hex.EncodeToString(b[:]))
}

func isStaleEphemeralSSHMcpName(name string) bool {
	if !strings.HasPrefix(name, EphemeralSSHMcpPrefix) {
		return false
	}
	rest := strings.TrimPrefix(name, EphemeralSSHMcpPrefix)
	pidPart, _, ok := strings.Cut(rest, "-")
	if !ok {
		return false
	}
	pid, err := strconv.Atoi(pidPart)
	if err != nil || pid <= 0 || pid == os.Getpid() {
		return false
	}
	return !profile.IsProcessAlive(pid)
}

func pruneStaleEphemeralServersLocked(profileDir string, servers map[string]map[string]json.RawMessage, state *mcpInjectState) bool {
	changed := false
	for name := range servers {
		if isStaleEphemeralSSHMcpName(name) {
			delete(servers, name)
			state.setLocalOnly(profileDir, name, false)
			changed = true
		}
	}
	if state.LocalOnly != nil {
		for name := range state.LocalOnly[profileDir] {
			if isStaleEphemeralSSHMcpName(name) {
				state.setLocalOnly(profileDir, name, false)
				changed = true
			}
		}
	}
	return changed
}

func saveMcpInjectStateIfChanged(statePath string, origStateData []byte, state *mcpInjectState) error {
	newStateData, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal MCP inject state: %w", err)
	}
	newStateData = append(newStateData, '\n')
	if bytesEqualTrailingNewline(origStateData, newStateData) {
		return nil
	}
	if err := fsutil.WriteFileAtomic(statePath, newStateData, 0600); err != nil {
		return fmt.Errorf("failed to save MCP inject state: %w", err)
	}
	return nil
}

// RegisterEphemeralMcpServer injects a session-scoped MCP server entry into the profile's
// mcp_config.json and marks it LocalOnly so it is never promoted into mcp_shared.json.
func RegisterEphemeralMcpServer(profileDir string, entry McpServerEntry) error {
	if err := validateMcpServerEntry(entry); err != nil {
		return err
	}
	return profile.WithFileLock(nil, func() error {
		configPath := GetMcpConfigPath(profileDir)
		topLevel, servers, _, err := loadMcpDocument(configPath)
		if err != nil {
			return fmt.Errorf("failed to load profile MCP config: %w", err)
		}

		statePath, err := getMcpStatePath()
		if err != nil {
			return err
		}
		origStateData, _ := os.ReadFile(statePath)
		state := loadMcpInjectState(statePath)

		pruneStaleEphemeralServersLocked(profileDir, servers, state)
		servers[entry.Name] = buildMcpServerFields(entry)
		state.setLocalOnly(profileDir, entry.Name, true)

		if err := saveMcpDocument(configPath, topLevel, servers); err != nil {
			return err
		}
		return saveMcpInjectStateIfChanged(statePath, origStateData, state)
	})
}

// RemoveEphemeralMcpServer deletes a previously registered session-scoped MCP server entry
// from the profile's mcp_config.json and clears its LocalOnly state marker.
func RemoveEphemeralMcpServer(profileDir, name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	return profile.WithFileLock(nil, func() error {
		configPath := GetMcpConfigPath(profileDir)
		origConfigData, _ := os.ReadFile(configPath)
		topLevel, servers, exists, err := loadMcpDocument(configPath)
		if err != nil {
			return fmt.Errorf("failed to load profile MCP config: %w", err)
		}

		statePath, err := getMcpStatePath()
		if err != nil {
			return err
		}
		origStateData, _ := os.ReadFile(statePath)
		state := loadMcpInjectState(statePath)

		_, hadServer := servers[name]
		if hadServer {
			delete(servers, name)
		}
		prunedStale := pruneStaleEphemeralServersLocked(profileDir, servers, state)
		state.setLocalOnly(profileDir, name, false)

		if exists && (hadServer || prunedStale) {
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

		return saveMcpInjectStateIfChanged(statePath, origStateData, state)
	})
}
