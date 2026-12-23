package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/quaywin/agys/pkg/fsutil"
	"github.com/quaywin/agys/pkg/profile"
	"os"
	"path/filepath"
	"strings"
)

// GetMcpConfigPath returns the absolute path to the profile's mcp_config.json file
// (matching agy's global MCP config path: ~/.gemini/config/mcp_config.json).
func GetMcpConfigPath(profileDir string) string {
	return filepath.Join(profileDir, ".gemini", "config", "mcp_config.json")
}

// McpServerEntry represents a parsed MCP server entry from mcp_config.json.
// Type is derived when absent: "stdio" for command-based servers, "http" for
// httpUrl-based servers, "sse" for url-based remote servers.
type McpServerEntry struct {
	Name    string            `json:"name"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	URL     string            `json:"url,omitempty"`
	Type    string            `json:"type,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Transport returns the effective transport of the server ("stdio", "http" or "sse").
func (e McpServerEntry) Transport() string {
	switch e.Type {
	case "streamable-http":
		return "http"
	case "stdio", "http", "sse":
		return e.Type
	}
	if e.Command != "" {
		return "stdio"
	}
	if e.URL != "" {
		return "sse"
	}
	return "unknown"
}

// Summary renders a compact one-line description of the server (command or URL).
func (e McpServerEntry) Summary() string {
	if e.Command != "" {
		return strings.TrimSpace(e.Command + " " + strings.Join(e.Args, " "))
	}
	return e.URL
}

type mcpServerFields struct {
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	URL       string            `json:"url"`
	HTTPURL   string            `json:"httpUrl"`
	ServerURL string            `json:"serverUrl"`
	Type      string            `json:"type"`
	Env       map[string]string `json:"env"`
	Headers   map[string]string `json:"headers"`
}

// parseMcpDocument decodes mcp_config.json bytes, preserving every unknown
// top-level key and unknown per-server field as raw JSON so writes never
// destroy them. JSON `null` (whole file or the mcpServers key) decodes to a
// nil map without error — coerced to empty so later writes cannot panic.
func parseMcpDocument(data []byte) (map[string]json.RawMessage, map[string]map[string]json.RawMessage, error) {
	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(data, &topLevel); err != nil {
		return nil, nil, fmt.Errorf("failed to parse mcp_config.json: %w", err)
	}
	if topLevel == nil {
		topLevel = map[string]json.RawMessage{}
	}
	servers := map[string]map[string]json.RawMessage{}
	if raw, ok := topLevel["mcpServers"]; ok {
		if err := json.Unmarshal(raw, &servers); err != nil {
			return nil, nil, fmt.Errorf("failed to parse mcpServers in mcp_config.json: %w", err)
		}
		if servers == nil {
			servers = map[string]map[string]json.RawMessage{}
		}
	}
	return topLevel, servers, nil
}

// loadMcpDocument reads mcp_config.json from disk. A missing or empty
// (whitespace-only) file yields empty maps and exists=false.
func loadMcpDocument(configPath string) (topLevel map[string]json.RawMessage, servers map[string]map[string]json.RawMessage, exists bool, err error) {
	data, readErr := os.ReadFile(configPath)
	if os.IsNotExist(readErr) {
		return map[string]json.RawMessage{}, map[string]map[string]json.RawMessage{}, false, nil
	}
	if readErr != nil {
		return nil, nil, false, fmt.Errorf("failed to read mcp_config.json: %w", readErr)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]json.RawMessage{}, map[string]map[string]json.RawMessage{}, false, nil
	}
	topLevel, servers, err = parseMcpDocument(data)
	if err != nil {
		return nil, nil, false, err
	}
	return topLevel, servers, true, nil
}

// marshalMcpDocument renders the config document (2-space indent, trailing
// newline). The servers map is marshaled compact and embedded as RawMessage —
// MarshalIndent re-indents the whole rendered stream, so one walk is saved.
func marshalMcpDocument(topLevel map[string]json.RawMessage, servers map[string]map[string]json.RawMessage) ([]byte, error) {
	serversRaw, err := json.Marshal(servers)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal mcpServers: %w", err)
	}
	topLevel["mcpServers"] = serversRaw
	data, err := json.MarshalIndent(topLevel, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to marshal mcp_config.json: %w", err)
	}
	return append(data, '\n'), nil
}

// saveMcpDocument marshals the document back to disk (2-space indent, atomic write).
func saveMcpDocument(configPath string, topLevel map[string]json.RawMessage, servers map[string]map[string]json.RawMessage) error {
	data, err := marshalMcpDocument(topLevel, servers)
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(configPath, data, 0600); err != nil {
		return fmt.Errorf("failed to write mcp_config.json: %w", err)
	}
	return nil
}

// decodeMcpServerEntries converts a raw `mcpServers` JSON object into entries
// in a single Unmarshal pass.
func decodeMcpServerEntries(raw json.RawMessage) ([]McpServerEntry, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var fieldsByName map[string]mcpServerFields
	if err := json.Unmarshal(raw, &fieldsByName); err != nil {
		return nil, fmt.Errorf("failed to parse mcpServers: %w", err)
	}
	entries := make([]McpServerEntry, 0, len(fieldsByName))
	for name, f := range fieldsByName {
		e := McpServerEntry{
			Name:    name,
			Command: f.Command,
			Args:    f.Args,
			URL:     f.URL,
			Type:    f.Type,
			Env:     f.Env,
			Headers: f.Headers,
		}
		if e.URL == "" {
			if f.HTTPURL != "" {
				e.URL = f.HTTPURL
			} else if f.ServerURL != "" {
				e.URL = f.ServerURL
			}
			if e.URL != "" && e.Type == "" {
				e.Type = "http"
			}
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// ReadMcpServers reads and parses all configured MCP servers for a given profile.
// Returns an empty slice if mcp_config.json does not exist.
func ReadMcpServers(profileName string) ([]McpServerEntry, error) {
	exists, profileDir, err := profile.Exists(profileName)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("profile %q does not exist", profileName)
	}

	topLevel, _, _, err := loadMcpDocument(GetMcpConfigPath(profileDir))
	if err != nil {
		return nil, err
	}

	return decodeMcpServerEntries(topLevel["mcpServers"])
}

// validateMcpServerName rejects empty names and names unsafe for shell/JSON keys.
func validateMcpServerName(name string) error {
	if name == "" {
		return fmt.Errorf("server name must not be empty")
	}
	if strings.ContainsAny(name, " \t\n\"'\\") {
		return fmt.Errorf("server name must not contain whitespace or quotes: %q", name)
	}
	return nil
}

// validateMcpServerEntry checks name sanity and transport consistency.
func validateMcpServerEntry(entry McpServerEntry) error {
	if err := validateMcpServerName(entry.Name); err != nil {
		return err
	}
	if entry.Command == "" && entry.URL == "" {
		return fmt.Errorf("server %q needs either a command (stdio) or a URL (remote)", entry.Name)
	}
	if entry.Command != "" && entry.URL != "" {
		return fmt.Errorf("server %q cannot have both a command and a URL", entry.Name)
	}
	return nil
}

// AddMcpServer adds (or overwrites when overwrite=true) an MCP server entry in
// the profile's mcp_config.json, preserving all unrelated configuration.
// Returns whether an existing entry was replaced.
func AddMcpServer(profileName string, entry McpServerEntry, overwrite bool) (bool, error) {
	if err := validateMcpServerEntry(entry); err != nil {
		return false, err
	}

	exists, profileDir, err := profile.Exists(profileName)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, fmt.Errorf("profile %q does not exist", profileName)
	}

	configPath := GetMcpConfigPath(profileDir)
	var existed bool
	err = profile.WithFileLock(nil, func() error {
		topLevel, servers, _, loadErr := loadMcpDocument(configPath)
		if loadErr != nil {
			return loadErr
		}
		_, existed = servers[entry.Name]
		if existed && !overwrite {
			return fmt.Errorf("server %q already exists in profile %q (use --force to overwrite)", entry.Name, profileName)
		}

		servers[entry.Name] = buildMcpServerFields(entry)
		if saveErr := saveMcpDocument(configPath, topLevel, servers); saveErr != nil {
			return saveErr
		}
		return setMcpLocalOnlyLocked(profileDir, entry.Name, true)
	})
	if err != nil {
		return false, err
	}
	return existed, nil
}

// RemoveMcpServer removes an MCP server entry from the profile's mcp_config.json.
func RemoveMcpServer(profileName, name string) error {
	if err := validateMcpServerName(name); err != nil {
		return err
	}
	exists, profileDir, err := profile.Exists(profileName)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("profile %q does not exist", profileName)
	}

	configPath := GetMcpConfigPath(profileDir)
	return profile.WithFileLock(nil, func() error {
		topLevel, servers, _, loadErr := loadMcpDocument(configPath)
		if loadErr != nil {
			return loadErr
		}
		if _, found := servers[name]; !found {
			return fmt.Errorf("server %q not found in profile %q", name, profileName)
		}
		delete(servers, name)

		if saveErr := saveMcpDocument(configPath, topLevel, servers); saveErr != nil {
			return saveErr
		}
		return setMcpLocalOnlyLocked(profileDir, name, false)
	})
}

// SyncMcpConfig copies the mcp_config.json from srcProfile to targetProfile.
func SyncMcpConfig(srcProfile, targetProfile string) error {
	if strings.EqualFold(srcProfile, targetProfile) {
		return nil
	}

	srcExists, srcDir, err := profile.Exists(srcProfile)
	if err != nil {
		return err
	}
	if !srcExists {
		return fmt.Errorf("source profile %q does not exist", srcProfile)
	}

	targetExists, targetDir, err := profile.Exists(targetProfile)
	if err != nil {
		return err
	}
	if !targetExists {
		return fmt.Errorf("target profile %q does not exist", targetProfile)
	}

	srcConfig := GetMcpConfigPath(srcDir)
	data, err := os.ReadFile(srcConfig)
	if err != nil {
		return fmt.Errorf("failed to read source mcp_config.json from %q: %w", srcProfile, err)
	}

	targetConfig := GetMcpConfigPath(targetDir)
	if err := os.MkdirAll(filepath.Dir(targetConfig), 0700); err != nil {
		return fmt.Errorf("failed to create target config directory: %w", err)
	}

	if err := fsutil.WriteFileAtomic(targetConfig, data, 0600); err != nil {
		return fmt.Errorf("failed to write target mcp_config.json in %q: %w", targetProfile, err)
	}

	// The copy replaced the target's config wholesale: re-derive its inject
	// state from the copied content so registry-owned entries keep receiving
	// updates instead of being misclassified as locally modified.
	_ = seedMcpInjectStateForSync(srcDir, targetDir, data)

	return nil
}

// SyncMcpConfigToAll synchronizes the mcp_config.json from srcProfile to all other configured profiles.
// Returns the list of successfully updated profiles.
func SyncMcpConfigToAll(srcProfile string) ([]string, error) {
	profiles, err := profile.List()
	if err != nil {
		return nil, err
	}

	var synced []string
	for _, p := range profiles {
		if strings.EqualFold(p, srcProfile) {
			continue
		}
		if err := SyncMcpConfig(srcProfile, p); err != nil {
			return synced, err
		}
		synced = append(synced, p)
	}

	return synced, nil
}
