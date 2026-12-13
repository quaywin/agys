package mcp

import (
	"encoding/json"
	"github.com/quaywin/agys/pkg/profile"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSharedRegistryCrud(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	// Missing registry reads as empty
	servers, err := ReadSharedMcpServers()
	if err != nil || len(servers) != 0 {
		t.Fatalf("expected empty shared registry, got %v (err: %v)", servers, err)
	}

	if err := AddSharedMcpServer(McpServerEntry{
		Name:    "context7",
		URL:     "https://mcp.context7.com/sse",
		Headers: map[string]string{"Authorization": "Bearer t"},
	}, false); err != nil {
		t.Fatalf("AddSharedMcpServer failed: %v", err)
	}
	if err := AddSharedMcpServer(McpServerEntry{
		Name:    "devtools",
		Command: "npx",
		Args:    []string{"-y", "chrome-devtools-mcp@latest"},
		Env:     map[string]string{"DEBUG": "1"},
	}, false); err != nil {
		t.Fatalf("AddSharedMcpServer failed: %v", err)
	}

	// Duplicate without overwrite fails
	if err := AddSharedMcpServer(McpServerEntry{Name: "context7", URL: "https://other"}, false); err == nil {
		t.Errorf("expected duplicate shared add to fail without --force")
	}

	servers, err = ReadSharedMcpServers()
	if err != nil || len(servers) != 2 {
		t.Fatalf("expected 2 shared servers, got %d (err: %v)", len(servers), err)
	}

	// Registry file has the standard schema and unknown keys survive writes
	path, _ := GetSharedMcpConfigPath()
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"mcpServers"`) {
		t.Errorf("unexpected registry schema:\n%s", string(data))
	}

	if err := RemoveSharedMcpServer("context7"); err != nil {
		t.Fatalf("RemoveSharedMcpServer failed: %v", err)
	}
	if err := RemoveSharedMcpServer("context7"); err == nil {
		t.Errorf("expected removing missing shared server to fail")
	}
	servers, _ = ReadSharedMcpServers()
	if len(servers) != 1 || servers[0].Name != "devtools" {
		t.Errorf("expected only devtools left, got %v", servers)
	}
}

func TestApplySharedMcpServersLifecycle(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, err := profile.Create(profileName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Pre-seed the profile with a LOCAL server and an unknown top-level key.
	cfgDir := filepath.Join(dir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(cfgDir, 0700)
	seedJSON := `{
  "futureAgyKey": {"keep": true},
  "mcpServers": {"local-only": {"command": "uvx", "args": ["local-server"]}}
}`
	_ = os.WriteFile(filepath.Join(cfgDir, "mcp_config.json"), []byte(seedJSON), 0600)

	// Shared registry with two servers.
	if err := AddSharedMcpServer(McpServerEntry{Name: "shared-a", Command: "npx"}, false); err != nil {
		t.Fatalf("AddSharedMcpServer failed: %v", err)
	}
	if err := AddSharedMcpServer(McpServerEntry{Name: "shared-b", URL: "https://b.example.com/sse"}, false); err != nil {
		t.Fatalf("AddSharedMcpServer failed: %v", err)
	}

	// 1. First apply: both shared servers injected, local server untouched.
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("ApplySharedMcpServers failed: %v", err)
	}
	local, err := ReadMcpServers(profileName)
	if err != nil {
		t.Fatalf("ReadMcpServers failed: %v", err)
	}
	byName := map[string]McpServerEntry{}
	for _, s := range local {
		byName[s.Name] = s
	}
	if len(local) != 3 {
		t.Fatalf("expected 3 servers after apply, got %d: %v", len(local), local)
	}
	if _, ok := byName["local-only"]; !ok {
		t.Errorf("local server lost after apply: %v", local)
	}
	if _, ok := byName["shared-a"]; !ok {
		t.Errorf("shared-a not injected: %v", local)
	}

	seed, _ := os.ReadFile(filepath.Join(cfgDir, "mcp_config.json"))
	if !strings.Contains(string(seed), `"futureAgyKey"`) {
		t.Errorf("unknown top-level key lost after apply:\n%s", string(seed))
	}

	// 2. Effective view matches post-apply reality.
	effective, _, err := EffectiveMcpServers(profileName)
	if err != nil {
		t.Fatalf("EffectiveMcpServers failed: %v", err)
	}
	if len(effective) != 3 {
		t.Errorf("expected 3 effective servers, got %d", len(effective))
	}

	// 3. Shared update propagates on re-apply.
	if err := AddSharedMcpServer(McpServerEntry{Name: "shared-a", Command: "node", Args: []string{"server.js"}}, true); err != nil {
		t.Fatalf("shared overwrite failed: %v", err)
	}
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("re-apply failed: %v", err)
	}
	local, _ = ReadMcpServers(profileName)
	byName = map[string]McpServerEntry{}
	for _, s := range local {
		byName[s.Name] = s
	}
	if got := byName["shared-a"]; got.Command != "node" || len(got.Args) != 1 {
		t.Errorf("shared update did not propagate: %+v", got)
	}

	// 4. Removing from shared cleans the injected entry on next apply.
	if err := RemoveSharedMcpServer("shared-b"); err != nil {
		t.Fatalf("RemoveSharedMcpServer failed: %v", err)
	}
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("apply after shared removal failed: %v", err)
	}
	local, _ = ReadMcpServers(profileName)
	byName = map[string]McpServerEntry{}
	for _, s := range local {
		byName[s.Name] = s
	}
	if _, ok := byName["shared-b"]; ok {
		t.Errorf("removed shared server still present in profile: %v", local)
	}
	if _, ok := byName["local-only"]; !ok {
		t.Errorf("local server lost: %v", local)
	}
	if _, ok := byName["shared-a"]; !ok {
		t.Errorf("still-shared server lost: %v", local)
	}
}

func TestApplySharedLocallyModifiedInjectedServerWins(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, err := profile.Create(profileName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := AddSharedMcpServer(McpServerEntry{Name: "dup", Command: "npx"}, false); err != nil {
		t.Fatalf("AddSharedMcpServer failed: %v", err)
	}
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("ApplySharedMcpServers failed: %v", err)
	}

	// User edits the injected entry locally (different command).
	if _, err := AddMcpServer(profileName, McpServerEntry{Name: "dup", Command: "node"}, true); err != nil {
		t.Fatalf("local overwrite failed: %v", err)
	}

	// Next launch merge: local customization wins, tracking dropped.
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("re-apply failed: %v", err)
	}
	local, _ := ReadMcpServers(profileName)
	for _, s := range local {
		if s.Name == "dup" && s.Command != "node" {
			t.Errorf("local customization overwritten by shared: %+v", s)
		}
	}

	// Shared removal no longer deletes the locally-owned variant.
	if err := RemoveSharedMcpServer("dup"); err != nil {
		t.Fatalf("RemoveSharedMcpServer failed: %v", err)
	}
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("apply failed: %v", err)
	}
	local, _ = ReadMcpServers(profileName)
	found := false
	for _, s := range local {
		if s.Name == "dup" {
			found = true
		}
	}
	if !found {
		t.Errorf("locally-owned server was deleted by shared removal: %v", local)
	}
}

func TestApplySharedNoRegistryLeavesProfileAlone(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, err := profile.Create(profileName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// No registry file exists: apply must be a no-op (even without a config file).
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("ApplySharedMcpServers with no registry failed: %v", err)
	}
	if _, err := os.Stat(GetMcpConfigPath(dir)); !os.IsNotExist(err) {
		t.Errorf("profile config should not have been created, stat err: %v", err)
	}
}

func TestEffectiveMcpServersLocalWinsOverUntrackedSameName(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, _ := profile.Create(profileName)
	cfgDir := filepath.Join(dir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(cfgDir, 0700)
	_ = os.WriteFile(filepath.Join(cfgDir, "mcp_config.json"), []byte(
		`{"mcpServers": {"same": {"command": "local-cmd"}, "mine": {"command": "mine-cmd"}}}`), 0600)

	_ = AddSharedMcpServer(McpServerEntry{Name: "same", Command: "shared-cmd"}, false)
	_ = AddSharedMcpServer(McpServerEntry{Name: "shared", Command: "shared2-cmd"}, false)

	effective, sharedOwned, err := EffectiveMcpServers(profileName)
	if err != nil {
		t.Fatalf("EffectiveMcpServers failed: %v", err)
	}
	if sharedOwned["same"] {
		t.Errorf("locally owned 'same' must not be classified as registry-owned")
	}
	if !sharedOwned["shared"] {
		t.Errorf("registry-injected 'shared' must be classified as registry-owned")
	}
	byName := map[string]McpServerEntry{}
	for _, s := range effective {
		byName[s.Name] = s
	}
	if len(effective) != 3 {
		t.Fatalf("expected 3 effective servers, got %d: %v", len(effective), effective)
	}
	// A locally owned entry is never overwritten by a same-named shared one —
	// both the effective view and the launch merge must agree on that.
	if got := byName["same"]; got.Command != "local-cmd" {
		t.Errorf("shared must not shadow same-named locally owned entry: %+v", got)
	}
	if got := byName["mine"]; got.Command != "mine-cmd" {
		t.Errorf("local-only server lost: %+v", got)
	}
	if _, ok := byName["shared"]; !ok {
		t.Errorf("shared-only server missing: %v", effective)
	}

	// After the launch merge, the profile config must match the view.
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("ApplySharedMcpServers failed: %v", err)
	}
	local, err := ReadMcpServers(profileName)
	if err != nil {
		t.Fatalf("ReadMcpServers failed: %v", err)
	}
	byName = map[string]McpServerEntry{}
	for _, s := range local {
		byName[s.Name] = s
	}
	if got := byName["same"]; got.Command != "local-cmd" {
		t.Errorf("launch merge overwrote locally owned server: %+v", got)
	}
	if _, ok := byName["shared"]; !ok {
		t.Errorf("shared server not injected by launch merge: %v", local)
	}
}

func TestApplySharedAdoptsContentMatchingRegistry(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, err := profile.Create(profileName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := AddSharedMcpServer(McpServerEntry{Name: "ctx", URL: "https://ctx.example.com/mcp"}, false); err != nil {
		t.Fatalf("AddSharedMcpServer failed: %v", err)
	}
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("ApplySharedMcpServers failed: %v", err)
	}

	// Simulate a lost/stale state file (e.g. the previous launch wrote the
	// config but crashed before persisting the state): the content already
	// matches the registry, so the next launch must adopt it back into
	// tracking instead of treating it as locally owned.
	statePath, _ := getMcpStatePath()
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("failed to remove state file: %v", err)
	}
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("re-apply after state loss failed: %v", err)
	}

	// Now update the registry: with tracking restored, the change must propagate.
	if err := AddSharedMcpServer(McpServerEntry{Name: "ctx", URL: "https://ctx2.example.com/mcp"}, true); err != nil {
		t.Fatalf("registry update failed: %v", err)
	}
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("apply after registry update failed: %v", err)
	}
	local, err := ReadMcpServers(profileName)
	if err != nil {
		t.Fatalf("ReadMcpServers failed: %v", err)
	}
	for _, s := range local {
		if s.Name == "ctx" && s.URL != "https://ctx2.example.com/mcp" {
			t.Fatalf("registry update did not propagate after adoption: %+v", s)
		}
	}

	state := loadMcpInjectState(statePath)
	ps := state.Profiles[dir]
	if ps == nil || ps.Injected["ctx"] == "" {
		t.Errorf("adopted entry not tracked after re-apply: %+v", state)
	}
}

func TestSyncMcpConfigClearsInjectState(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	src := "src"
	dst := "dst"
	srcDir, _ := profile.Create(src)
	dstDir, _ := profile.Create(dst)

	// Registry + first apply to src (dst untouched).
	_ = AddSharedMcpServer(McpServerEntry{Name: "reg", Command: "npx"}, false)
	if err := ApplySharedMcpServers(srcDir); err != nil {
		t.Fatalf("apply src failed: %v", err)
	}

	// Sync src's config (which contains the injected entry) wholesale to dst.
	if err := SyncMcpConfig(src, dst); err != nil {
		t.Fatalf("SyncMcpConfig failed: %v", err)
	}

	// Update the registry: dst must pick the change up on its next launch
	// instead of classifying the synced copy as locally modified.
	if err := AddSharedMcpServer(McpServerEntry{Name: "reg", Command: "node"}, true); err != nil {
		t.Fatalf("registry update failed: %v", err)
	}
	if err := ApplySharedMcpServers(dstDir); err != nil {
		t.Fatalf("apply dst failed: %v", err)
	}
	local, err := ReadMcpServers(dst)
	if err != nil {
		t.Fatalf("ReadMcpServers failed: %v", err)
	}
	for _, s := range local {
		if s.Name == "reg" && s.Command != "node" {
			t.Fatalf("synced entry stuck as 'locally modified': %+v", s)
		}
	}
}

func TestApplySharedNullConfigDoesNotPanic(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, err := profile.Create(profileName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	cfgDir := filepath.Join(dir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(cfgDir, 0700)

	_ = AddSharedMcpServer(McpServerEntry{Name: "s", Command: "npx"}, false)

	// JSON null in the whole file and in mcpServers previously decoded to nil
	// maps and panicked on the first map write (including at launch).
	for _, content := range []string{"null", `{"mcpServers": null}`} {
		if err := os.WriteFile(GetMcpConfigPath(dir), []byte(content), 0600); err != nil {
			t.Fatalf("seed config failed: %v", err)
		}
		if err := ApplySharedMcpServers(dir); err != nil {
			t.Fatalf("apply with %q config failed: %v", content, err)
		}
		local, err := ReadMcpServers(profileName)
		if err != nil {
			t.Fatalf("ReadMcpServers after %q failed: %v", content, err)
		}
		if len(local) != 1 || local[0].Name != "s" {
			t.Errorf("expected injected server after %q config, got %v", content, local)
		}
	}

	// add/remove must also tolerate null configs.
	if err := os.WriteFile(GetMcpConfigPath(dir), []byte("null"), 0600); err != nil {
		t.Fatalf("seed config failed: %v", err)
	}
	if _, err := AddMcpServer(profileName, McpServerEntry{Name: "local", Command: "npx"}, false); err != nil {
		t.Fatalf("AddMcpServer on null config failed: %v", err)
	}
	if err := RemoveMcpServer(profileName, "local"); err != nil {
		t.Fatalf("RemoveMcpServer on null config failed: %v", err)
	}
}

func TestMcpInjectStateFile(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, _ := profile.Create(profileName)
	_ = AddSharedMcpServer(McpServerEntry{Name: "s1", Command: "npx"}, false)

	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("ApplySharedMcpServers failed: %v", err)
	}

	statePath, _ := getMcpStatePath()
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	var state mcpInjectState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("state file invalid JSON: %v", err)
	}
	ps := state.Profiles[dir]
	if ps == nil || len(ps.Injected) != 1 || ps.Injected["s1"] == "" {
		t.Errorf("unexpected inject state: %+v", state)
	}

	// Removing the shared server and re-applying tidies the state entry away.
	_ = RemoveSharedMcpServer("s1")
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("re-apply failed: %v", err)
	}
	data, _ = os.ReadFile(statePath)
	var state2 mcpInjectState
	_ = json.Unmarshal(data, &state2)
	if _, still := state2.Profiles[dir]; still {
		t.Errorf("empty state entry not cleaned up: %+v", state2)
	}
}
