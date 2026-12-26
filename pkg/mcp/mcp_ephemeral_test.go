package mcp

import (
	"os"
	"testing"
)

func TestEphemeralMcpServerLifecycleAndNoPromotion(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("AGYS_REAL_HOME", homeDir)
	agysDir := t.TempDir()
	t.Setenv("AGYS_DIR", agysDir)
	profileDir := t.TempDir()
	otherProfileDir := t.TempDir()

	// Seed a stale ephemeral entry belonging to a non-existent PID.
	staleName := EphemeralSSHMcpPrefix + "99999999-deadbeef"
	if err := RegisterEphemeralMcpServer(profileDir, McpServerEntry{
		Name:    staleName,
		Command: "agys",
		Args:    []string{"mcp-ssh", "--host", "old@host"},
	}); err != nil {
		t.Fatalf("failed to seed stale entry: %v", err)
	}

	// Register an active entry for the current PID.
	activeName := NewEphemeralSSHMcpName()
	if err := RegisterEphemeralMcpServer(profileDir, McpServerEntry{
		Name:    activeName,
		Command: "/opt/agys",
		Args:    []string{"mcp-ssh", "--host", "user@host"},
	}); err != nil {
		t.Fatalf("RegisterEphemeralMcpServer failed: %v", err)
	}

	// Stale entry should already be pruned; active entry present.
	_, servers, _, err := loadMcpDocument(GetMcpConfigPath(profileDir))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := servers[staleName]; ok {
		t.Errorf("expected stale ephemeral entry %q to be pruned", staleName)
	}
	if _, ok := servers[activeName]; !ok {
		t.Fatalf("expected active ephemeral entry %q to be present", activeName)
	}

	// Applying shared MCP servers must never promote ephemeral SSH entries.
	if err := ApplySharedMcpServers(profileDir); err != nil {
		t.Fatalf("ApplySharedMcpServers failed: %v", err)
	}
	if err := ApplySharedMcpServers(otherProfileDir); err != nil {
		t.Fatalf("ApplySharedMcpServers(other) failed: %v", err)
	}
	sharedEntries, err := ReadSharedMcpServers()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range sharedEntries {
		if e.Name == activeName || e.Name == staleName {
			t.Fatalf("ephemeral SSH MCP entry %q leaked into shared registry", e.Name)
		}
	}

	// Removing active entry cleans config and state cleanly.
	if err := RemoveEphemeralMcpServer(profileDir, activeName); err != nil {
		t.Fatalf("RemoveEphemeralMcpServer failed: %v", err)
	}
	_, servers, _, err = loadMcpDocument(GetMcpConfigPath(profileDir))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := servers[activeName]; ok {
		t.Errorf("expected active ephemeral entry %q to be removed", activeName)
	}

	// Verify dead ephemeral entry without mcp_state.json is still never promoted and gets pruned.
	_ = os.Remove(mustStatePath(t))
	if err := RegisterEphemeralMcpServer(profileDir, McpServerEntry{
		Name:    staleName,
		Command: "agys",
		Args:    []string{"mcp-ssh", "--host", "old@host"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(mustStatePath(t))
	if err := ApplySharedMcpServers(profileDir); err != nil {
		t.Fatal(err)
	}
	sharedEntries, err = ReadSharedMcpServers()
	if err != nil {
		t.Fatal(err)
	}
	if len(sharedEntries) != 0 {
		t.Fatalf("expected shared registry empty even without state file, got %+v", sharedEntries)
	}
	_, servers, _, err = loadMcpDocument(GetMcpConfigPath(profileDir))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := servers[staleName]; ok {
		t.Errorf("expected stale entry %q pruned during ApplySharedMcpServers", staleName)
	}
}

func mustStatePath(t *testing.T) string {
	t.Helper()
	p, err := getMcpStatePath()
	if err != nil {
		t.Fatal(err)
	}
	return p
}
