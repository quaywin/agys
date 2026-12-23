package mcp

import (
	"github.com/quaywin/agys/pkg/profile"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadMcpServers(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1 := "work"
	dir1, err := profile.Create(p1)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Case 1: Missing config returns nil, nil
	servers, err := ReadMcpServers(p1)
	if err != nil {
		t.Fatalf("ReadMcpServers on missing config failed: %v", err)
	}
	if len(servers) != 0 {
		t.Errorf("expected 0 servers, got %d", len(servers))
	}

	// Case 2: Config with servers
	cfgDir := filepath.Join(dir1, ".gemini", "config")
	_ = os.MkdirAll(cfgDir, 0700)
	configJSON := `{
  "mcpServers": {
    "chrome-devtools": {
      "command": "npx",
      "args": ["-y", "chrome-devtools-mcp@latest"]
    }
  }
}`
	_ = os.WriteFile(filepath.Join(cfgDir, "mcp_config.json"), []byte(configJSON), 0600)

	servers, err = ReadMcpServers(p1)
	if err != nil {
		t.Fatalf("ReadMcpServers failed: %v", err)
	}
	if len(servers) != 1 {
		t.Fatalf("expected 1 server, got %d", len(servers))
	}
	if servers[0].Name != "chrome-devtools" || servers[0].Command != "npx" {
		t.Errorf("unexpected server details: %+v", servers[0])
	}
}

func TestSyncMcpConfig(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1 := "src"
	p2 := "target1"
	p3 := "target2"
	dir1, _ := profile.Create(p1)
	_, _ = profile.Create(p2)
	_, _ = profile.Create(p3)

	cfgDir := filepath.Join(dir1, ".gemini", "config")
	_ = os.MkdirAll(cfgDir, 0700)
	configJSON := `{"mcpServers": {"sqlite": {"command": "uvx", "args": ["mcp-server-sqlite"]}}}`
	_ = os.WriteFile(filepath.Join(cfgDir, "mcp_config.json"), []byte(configJSON), 0600)

	// Sync to single target
	if err := SyncMcpConfig(p1, p2); err != nil {
		t.Fatalf("SyncMcpConfig failed: %v", err)
	}

	servers2, err := ReadMcpServers(p2)
	if err != nil || len(servers2) != 1 || servers2[0].Name != "sqlite" {
		t.Errorf("expected sqlite server synced to target1, got %v (err: %v)", servers2, err)
	}

	// Sync to all
	synced, err := SyncMcpConfigToAll(p1)
	if err != nil {
		t.Fatalf("SyncMcpConfigToAll failed: %v", err)
	}
	if len(synced) != 2 {
		t.Errorf("expected 2 profiles synced, got %d (%v)", len(synced), synced)
	}

	servers3, err := ReadMcpServers(p3)
	if err != nil || len(servers3) != 1 || servers3[0].Name != "sqlite" {
		t.Errorf("expected sqlite server synced to target2, got %v (err: %v)", servers3, err)
	}
}

func TestAddAndRemoveMcpServer(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1 := "work"
	dir1, err := profile.Create(p1)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Pre-existing config with unknown top-level keys and unknown server fields.
	cfgDir := filepath.Join(dir1, ".gemini", "config")
	_ = os.MkdirAll(cfgDir, 0700)
	configJSON := `{
  "customTopLevel": {"keep": true},
  "mcpServers": {
    "existing": {
      "command": "uvx",
      "customField": {"preserve": "me"},
      "args": ["mcp-server-existing"]
    }
  }
}`
	_ = os.WriteFile(filepath.Join(cfgDir, "mcp_config.json"), []byte(configJSON), 0600)

	// Add stdio server with env
	_, err = AddMcpServer(p1, McpServerEntry{
		Name:    "chrome-devtools",
		Command: "npx",
		Args:    []string{"-y", "chrome-devtools-mcp@latest"},
		Env:     map[string]string{"DEBUG": "1"},
	}, false)
	if err != nil {
		t.Fatalf("AddMcpServer stdio failed: %v", err)
	}

	// Add remote SSE server with headers
	_, err = AddMcpServer(p1, McpServerEntry{
		Name:    "linear",
		URL:     "https://mcp.linear.app/sse",
		Headers: map[string]string{"Authorization": "Bearer tok"},
	}, false)
	if err != nil {
		t.Fatalf("AddMcpServer remote failed: %v", err)
	}

	// Add streamable HTTP server (--type http)
	_, err = AddMcpServer(p1, McpServerEntry{
		Name: "fetch",
		URL:  "https://fetch.example.com/mcp",
		Type: "http",
	}, false)
	if err != nil {
		t.Fatalf("AddMcpServer http failed: %v", err)
	}

	// Duplicate without overwrite must fail
	if _, err := AddMcpServer(p1, McpServerEntry{Name: "linear", URL: "https://other/sse"}, false); err == nil {
		t.Errorf("expected duplicate add to fail without --force")
	}
	// Duplicate with overwrite must succeed
	if _, err := AddMcpServer(p1, McpServerEntry{Name: "linear", URL: "https://other/sse"}, true); err != nil {
		t.Fatalf("AddMcpServer overwrite failed: %v", err)
	}

	servers, err := ReadMcpServers(p1)
	if err != nil {
		t.Fatalf("ReadMcpServers failed: %v", err)
	}
	if len(servers) != 4 {
		t.Fatalf("expected 4 servers, got %d: %+v", len(servers), servers)
	}

	byName := map[string]McpServerEntry{}
	for _, s := range servers {
		byName[s.Name] = s
	}

	// stdio entry preserved with env
	if got := byName["chrome-devtools"]; got.Command != "npx" || len(got.Args) != 2 || got.Env["DEBUG"] != "1" || got.Transport() != "stdio" {
		t.Errorf("unexpected chrome-devtools entry: %+v", got)
	}
	// remote SSE entry: --force replaced the whole entry (no headers carried over)
	if got := byName["linear"]; got.URL != "https://other/sse" || len(got.Headers) != 0 || got.Transport() != "sse" {
		t.Errorf("unexpected linear entry after overwrite: %+v", got)
	}
	// http entry
	if got := byName["fetch"]; got.URL != "https://fetch.example.com/mcp" || got.Transport() != "http" {
		t.Errorf("unexpected fetch entry: %+v", got)
	}

	// Round-trip: unknown top-level keys and unknown server fields survive.
	data, _ := os.ReadFile(filepath.Join(cfgDir, "mcp_config.json"))
	content := string(data)
	if !strings.Contains(content, `"customTopLevel"`) || !strings.Contains(content, `"keep": true`) {
		t.Errorf("unknown top-level key lost after add:\n%s", content)
	}
	if !strings.Contains(content, `"customField"`) || !strings.Contains(content, `"preserve": "me"`) {
		t.Errorf("unknown server field lost after add:\n%s", content)
	}

	// Remove a server; others survive.
	if err := RemoveMcpServer(p1, "linear"); err != nil {
		t.Fatalf("RemoveMcpServer failed: %v", err)
	}
	servers, err = ReadMcpServers(p1)
	if err != nil || len(servers) != 3 {
		t.Fatalf("expected 3 servers after remove, got %d (err: %v)", len(servers), err)
	}
	data, _ = os.ReadFile(filepath.Join(cfgDir, "mcp_config.json"))
	if !strings.Contains(string(data), `"customField"`) {
		t.Errorf("unknown server field lost after remove:\n%s", string(data))
	}

	// Removing unknown server fails
	if err := RemoveMcpServer(p1, "nonexistent"); err == nil {
		t.Errorf("expected removing unknown server to fail")
	}

	// Validation errors
	if _, err := AddMcpServer(p1, McpServerEntry{Name: "bad name"}, false); err == nil {
		t.Errorf("expected invalid name to fail")
	}
	if _, err := AddMcpServer(p1, McpServerEntry{Name: "no-transport"}, false); err == nil {
		t.Errorf("expected missing command+url to fail")
	}
	if _, err := AddMcpServer(p1, McpServerEntry{Name: "both", Command: "npx", URL: "https://x"}, false); err == nil {
		t.Errorf("expected command+url conflict to fail")
	}
}

func TestMcpServerTransport(t *testing.T) {
	cases := []struct {
		entry McpServerEntry
		want  string
	}{
		{McpServerEntry{Command: "npx"}, "stdio"},
		{McpServerEntry{URL: "https://x/sse"}, "sse"},
		{McpServerEntry{URL: "https://x/mcp", Type: "http"}, "http"},
		{McpServerEntry{URL: "https://x", Type: "streamable-http"}, "http"},
		{McpServerEntry{Command: "npx", Type: "stdio"}, "stdio"},
		{McpServerEntry{}, "unknown"},
	}
	for _, c := range cases {
		if got := c.entry.Transport(); got != c.want {
			t.Errorf("Transport(%+v) = %q, want %q", c.entry, got, c.want)
		}
	}
}

func TestReadMcpServersHttpUrlField(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1 := "gemini-style"
	dir1, err := profile.Create(p1)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	cfgDir := filepath.Join(dir1, ".gemini", "config")
	_ = os.MkdirAll(cfgDir, 0700)
	// Gemini CLI style: httpUrl for streamable HTTP.
	configJSON := `{"mcpServers": {"remote": {"httpUrl": "https://mcp.example.com/mcp", "headers": {"X-Key": "k"}}}}`
	_ = os.WriteFile(filepath.Join(cfgDir, "mcp_config.json"), []byte(configJSON), 0600)

	servers, err := ReadMcpServers(p1)
	if err != nil {
		t.Fatalf("ReadMcpServers failed: %v", err)
	}
	if len(servers) != 1 {
		t.Fatalf("expected 1 server, got %d", len(servers))
	}
	s := servers[0]
	if s.URL != "https://mcp.example.com/mcp" || s.Transport() != "http" || s.Headers["X-Key"] != "k" {
		t.Errorf("unexpected httpUrl server entry: %+v", s)
	}
}

func TestReadMcpServersEmptyAndServerUrl(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	p1 := "empty-prof"
	dir1, err := profile.Create(p1)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	cfgPath := GetMcpConfigPath(dir1)
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0700)

	for _, empty := range []string{"", "   \n\t "} {
		if err := os.WriteFile(cfgPath, []byte(empty), 0600); err != nil {
			t.Fatalf("write empty config failed: %v", err)
		}
		servers, err := ReadMcpServers(p1)
		if err != nil {
			t.Fatalf("ReadMcpServers on %q failed: %v", empty, err)
		}
		if len(servers) != 0 {
			t.Errorf("expected 0 servers for %q, got %v", empty, servers)
		}
	}

	// Legacy agy serverUrl decodes as streamable HTTP.
	configJSON := `{"mcpServers": {"trading": {"serverUrl": "https://trading.example.com/api/mcp", "headers": {"Authorization": "Bearer tok"}, "disabled": false}}}`
	if err := os.WriteFile(cfgPath, []byte(configJSON), 0600); err != nil {
		t.Fatalf("write serverUrl config failed: %v", err)
	}
	servers, err := ReadMcpServers(p1)
	if err != nil {
		t.Fatalf("ReadMcpServers serverUrl failed: %v", err)
	}
	if len(servers) != 1 || servers[0].URL != "https://trading.example.com/api/mcp" || servers[0].Transport() != "http" || servers[0].Headers["Authorization"] != "Bearer tok" {
		t.Errorf("unexpected serverUrl entry: %+v", servers)
	}

	// Writing an http server emits canonical "url" (not Gemini CLI "httpUrl").
	if _, err := AddMcpServer(p1, McpServerEntry{Name: "fetch", URL: "https://fetch.example.com/mcp", Type: "http"}, false); err != nil {
		t.Fatalf("AddMcpServer http failed: %v", err)
	}
	data, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(data), `"url": "https://fetch.example.com/mcp"`) && !strings.Contains(string(data), `"url":"https://fetch.example.com/mcp"`) {
		t.Errorf("expected canonical url field in config:\n%s", string(data))
	}
	if strings.Contains(string(data), `"httpUrl"`) {
		t.Errorf("did not expect httpUrl field for agy config:\n%s", string(data))
	}
}
