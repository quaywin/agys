package mcp

import (
	"encoding/json"
	"github.com/quaywin/agys/pkg/profile"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSharedRegistryCrud(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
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
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, err := profile.Create(profileName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Pre-seed the profile with a LOCAL server and an unknown top-level key.
	cfgDir := filepath.Join(dir, ".gemini", "config")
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
	t.Setenv("AGYS_REAL_HOME", tempHome)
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
	t.Setenv("AGYS_REAL_HOME", tempHome)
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
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, _ := profile.Create(profileName)
	cfgDir := filepath.Join(dir, ".gemini", "config")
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
	t.Setenv("AGYS_REAL_HOME", tempHome)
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
	t.Setenv("AGYS_REAL_HOME", tempHome)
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
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "work"
	dir, err := profile.Create(profileName)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	cfgDir := filepath.Join(dir, ".gemini", "config")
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
	t.Setenv("AGYS_REAL_HOME", tempHome)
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
	if len(state2.Suppressed) != 0 {
		t.Errorf("expected suppressed entry pruned after removal, got %+v", state2.Suppressed)
	}
}

func TestAutoPromoteFromProfileAndHost(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1Dir, err := profile.Create("p1")
	if err != nil {
		t.Fatalf("Create p1 failed: %v", err)
	}
	p2Dir, err := profile.Create("p2")
	if err != nil {
		t.Fatalf("Create p2 failed: %v", err)
	}

	// Seed p1 with "alpha" (preserving unknown fields like "disabled") and host with "beta".
	// No mcp_shared.json exists yet.
	p1Cfg := GetMcpConfigPath(p1Dir)
	_ = os.MkdirAll(filepath.Dir(p1Cfg), 0700)
	_ = os.WriteFile(p1Cfg, []byte(`{"mcpServers":{"alpha":{"url":"https://alpha.example.com/mcp","disabled":false}}}`), 0600)

	hostCfg := GetMcpConfigPath(tempHome)
	_ = os.MkdirAll(filepath.Dir(hostCfg), 0700)
	_ = os.WriteFile(hostCfg, []byte(`{"mcpServers":{"beta":{"command":"node","args":["beta.js"]}}}`), 0600)

	// Launching p2 promotes both into mcp_shared.json and injects them into p2.
	if err := ApplySharedMcpServers(p2Dir); err != nil {
		t.Fatalf("ApplySharedMcpServers p2 failed: %v", err)
	}
	shared, err := ReadSharedMcpServers()
	if err != nil {
		t.Fatalf("ReadSharedMcpServers failed: %v", err)
	}
	if len(shared) != 2 {
		t.Fatalf("expected 2 promoted shared servers, got %d: %+v", len(shared), shared)
	}
	p2Servers, err := ReadMcpServers("p2")
	if err != nil || len(p2Servers) != 2 {
		t.Fatalf("expected p2 to receive alpha and beta, got %+v (err=%v)", p2Servers, err)
	}
	sharedPath, _ := GetSharedMcpConfigPath()
	sharedBytes, _ := os.ReadFile(sharedPath)
	if !strings.Contains(string(sharedBytes), `"disabled": false`) {
		t.Errorf("expected unknown field preserved during promotion:\n%s", string(sharedBytes))
	}

	// Removing alpha from shared must NOT resurrect it from p1 even when p1
	// has never launched since alpha was added; promotion recorded p1 as
	// tracking alpha so p1 drops it on its next launch and prunes Suppressed.
	if err := RemoveSharedMcpServer("alpha"); err != nil {
		t.Fatalf("RemoveSharedMcpServer alpha failed: %v", err)
	}
	if err := ApplySharedMcpServers(p2Dir); err != nil {
		t.Fatalf("ApplySharedMcpServers p2 after remove failed: %v", err)
	}
	shared, _ = ReadSharedMcpServers()
	if len(shared) != 1 || shared[0].Name != "beta" {
		t.Fatalf("alpha should stay removed and not resurrect from p1, got %+v", shared)
	}
	if err := ApplySharedMcpServers(p1Dir); err != nil {
		t.Fatalf("ApplySharedMcpServers p1 after remove failed: %v", err)
	}
	p1Servers, _ := ReadMcpServers("p1")
	if len(p1Servers) != 1 || p1Servers[0].Name != "beta" {
		t.Fatalf("expected alpha removed from unlaunched source profile p1 (leaving beta), got %+v", p1Servers)
	}
	statePath, _ := getMcpStatePath()
	state := loadMcpInjectState(statePath)
	if state.isSuppressed("alpha") {
		t.Errorf("expected alpha suppressed flag pruned once gone from all sources, got %+v", state.Suppressed)
	}

	// Removing beta while host still has it keeps beta suppressed.
	if err := RemoveSharedMcpServer("beta"); err != nil {
		t.Fatalf("RemoveSharedMcpServer beta failed: %v", err)
	}
	if err := ApplySharedMcpServers(p2Dir); err != nil {
		t.Fatalf("ApplySharedMcpServers p2 after beta remove failed: %v", err)
	}
	shared, _ = ReadSharedMcpServers()
	if len(shared) != 0 {
		t.Fatalf("beta should stay suppressed while present on host, got %+v", shared)
	}
}

func TestAutoPromoteNewestSourceWins(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	olderDir, _ := profile.Create("older")
	newerDir, _ := profile.Create("newer")
	targetDir, _ := profile.Create("target")

	olderCfg := GetMcpConfigPath(olderDir)
	_ = os.MkdirAll(filepath.Dir(olderCfg), 0700)
	_ = os.WriteFile(olderCfg, []byte(`{"mcpServers":{"srv":{"serverUrl":"https://old.example.com/mcp"}}}`), 0600)
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(olderCfg, oldTime, oldTime)

	newerCfg := GetMcpConfigPath(newerDir)
	_ = os.MkdirAll(filepath.Dir(newerCfg), 0700)
	_ = os.WriteFile(newerCfg, []byte(`{"mcpServers":{"srv":{"url":"https://new.example.com/mcp"}}}`), 0600)

	if err := ApplySharedMcpServers(targetDir); err != nil {
		t.Fatalf("ApplySharedMcpServers failed: %v", err)
	}
	shared, _ := ReadSharedMcpServers()
	if len(shared) != 1 || shared[0].URL != "https://new.example.com/mcp" {
		t.Fatalf("expected newest definition to win promotion, got %+v", shared)
	}
}

func TestLocalOnlyAddNotPromotedAndRemoveClearsFlag(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1Dir, _ := profile.Create("p1")
	p2Dir, _ := profile.Create("p2")

	if _, err := AddMcpServer("p1", McpServerEntry{Name: "private", Command: "uvx"}, false); err != nil {
		t.Fatalf("AddMcpServer failed: %v", err)
	}
	if err := ApplySharedMcpServers(p2Dir); err != nil {
		t.Fatalf("ApplySharedMcpServers p2 failed: %v", err)
	}
	shared, _ := ReadSharedMcpServers()
	if len(shared) != 0 {
		t.Fatalf("expected local-only server not promoted, got %+v", shared)
	}
	p2Servers, _ := ReadMcpServers("p2")
	if len(p2Servers) != 0 {
		t.Fatalf("expected p2 empty, got %+v", p2Servers)
	}

	// Syncing p1 -> p2 keeps private marked local-only on p2.
	if err := SyncMcpConfig("p1", "p2"); err != nil {
		t.Fatalf("SyncMcpConfig failed: %v", err)
	}
	if err := ApplySharedMcpServers(p2Dir); err != nil {
		t.Fatalf("ApplySharedMcpServers p2 after sync failed: %v", err)
	}
	shared, _ = ReadSharedMcpServers()
	if len(shared) != 0 {
		t.Fatalf("expected synced local-only server not promoted, got %+v", shared)
	}

	if err := RemoveMcpServer("p1", "private"); err != nil {
		t.Fatalf("RemoveMcpServer failed: %v", err)
	}
	statePath, _ := getMcpStatePath()
	state := loadMcpInjectState(statePath)
	if state.isLocalOnly(p1Dir, "private") {
		t.Errorf("expected localOnly cleared after RemoveMcpServer, got %+v", state.LocalOnly)
	}
}

func TestLocallyCustomizedSharedServerBecomesLocalOnly(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1Dir, _ := profile.Create("p1")
	p2Dir, _ := profile.Create("p2")

	_ = AddSharedMcpServer(McpServerEntry{Name: "dup", Command: "npx"}, false)
	if err := ApplySharedMcpServers(p1Dir); err != nil {
		t.Fatalf("initial apply failed: %v", err)
	}

	// Edit p1's mcp_config.json directly (bypassing AddMcpServer).
	if err := os.WriteFile(GetMcpConfigPath(p1Dir), []byte(`{"mcpServers":{"dup":{"command":"custom"}}}`), 0600); err != nil {
		t.Fatalf("direct edit failed: %v", err)
	}
	if err := ApplySharedMcpServers(p1Dir); err != nil {
		t.Fatalf("re-apply after direct edit failed: %v", err)
	}

	statePath, _ := getMcpStatePath()
	state := loadMcpInjectState(statePath)
	if !state.isLocalOnly(p1Dir, "dup") {
		t.Fatalf("expected directly edited shared server marked localOnly, got %+v", state.LocalOnly)
	}

	// Removing dup from shared keeps p1's custom version and does not re-promote it to p2.
	if err := RemoveSharedMcpServer("dup"); err != nil {
		t.Fatalf("RemoveSharedMcpServer failed: %v", err)
	}
	if err := ApplySharedMcpServers(p1Dir); err != nil {
		t.Fatalf("apply p1 after remove failed: %v", err)
	}
	if err := ApplySharedMcpServers(p2Dir); err != nil {
		t.Fatalf("apply p2 after remove failed: %v", err)
	}
	p1Servers, _ := ReadMcpServers("p1")
	if len(p1Servers) != 1 || p1Servers[0].Command != "custom" {
		t.Fatalf("expected p1 custom version preserved, got %+v", p1Servers)
	}
	p2Servers, _ := ReadMcpServers("p2")
	if len(p2Servers) != 0 {
		t.Fatalf("expected p2 not to receive re-promoted custom server, got %+v", p2Servers)
	}
}

func TestApplySharedHandlesZeroByteConfig(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	dir, _ := profile.Create("work")
	cfgPath := GetMcpConfigPath(dir)
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0700)
	if err := os.WriteFile(cfgPath, nil, 0600); err != nil {
		t.Fatalf("seed 0-byte config failed: %v", err)
	}

	// No shared servers: 0-byte file stays untouched.
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("apply with 0-byte config and no shared servers failed: %v", err)
	}
	if data, _ := os.ReadFile(cfgPath); len(data) != 0 {
		t.Fatalf("expected 0-byte config left untouched, got %q", string(data))
	}

	// With shared server: 0-byte file gets valid JSON containing the shared server.
	_ = AddSharedMcpServer(McpServerEntry{Name: "s", Command: "npx"}, false)
	if err := ApplySharedMcpServers(dir); err != nil {
		t.Fatalf("apply with 0-byte config and shared server failed: %v", err)
	}
	servers, err := ReadMcpServers("work")
	if err != nil || len(servers) != 1 || servers[0].Name != "s" {
		t.Fatalf("expected injected server s, got %+v (err=%v)", servers, err)
	}
}

func TestSyncMcpConfigPreservesLocalOnlySharedOverride(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	_, _ = profile.Create("src")
	dstDir, _ := profile.Create("dst")

	// Shared server "api" exists; src overrides it with a local-only entry.
	_ = AddSharedMcpServer(McpServerEntry{Name: "api", URL: "https://shared.example.com/mcp", Type: "http"}, false)
	if _, err := AddMcpServer("src", McpServerEntry{Name: "api", URL: "https://custom.example.com/mcp", Type: "http"}, true); err != nil {
		t.Fatalf("AddMcpServer override failed: %v", err)
	}

	if err := SyncMcpConfig("src", "dst"); err != nil {
		t.Fatalf("SyncMcpConfig failed: %v", err)
	}
	if err := ApplySharedMcpServers(dstDir); err != nil {
		t.Fatalf("ApplySharedMcpServers dst failed: %v", err)
	}
	dstServers, err := ReadMcpServers("dst")
	if err != nil || len(dstServers) != 1 || dstServers[0].URL != "https://custom.example.com/mcp" {
		t.Fatalf("expected synced local-only shared override preserved on dst, got %+v (err=%v)", dstServers, err)
	}
}

func TestAutoPromoteIgnoresMalformedOtherProfile(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	brokenDir, _ := profile.Create("broken")
	goodDir, _ := profile.Create("good")
	targetDir, _ := profile.Create("target")

	brokenCfg := GetMcpConfigPath(brokenDir)
	_ = os.MkdirAll(filepath.Dir(brokenCfg), 0700)
	_ = os.WriteFile(brokenCfg, []byte("{not valid json"), 0600)

	goodCfg := GetMcpConfigPath(goodDir)
	_ = os.MkdirAll(filepath.Dir(goodCfg), 0700)
	_ = os.WriteFile(goodCfg, []byte(`{"mcpServers":{"ok":{"command":"npx"}}}`), 0600)

	if err := ApplySharedMcpServers(targetDir); err != nil {
		t.Fatalf("malformed sibling profile must not break launch merge: %v", err)
	}
	targetServers, err := ReadMcpServers("target")
	if err != nil || len(targetServers) != 1 || targetServers[0].Name != "ok" {
		t.Fatalf("expected ok server promoted despite broken sibling, got %+v (err=%v)", targetServers, err)
	}
}
