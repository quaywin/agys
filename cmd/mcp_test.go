package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quaywin/agys/pkg/mcp"
	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

func TestMcpCmdRegistration(t *testing.T) {
	if mcpCmd.Name() != "mcp" {
		t.Errorf("expected command name 'mcp', got %q", mcpCmd.Name())
	}
	subcommands := mcpCmd.Commands()
	found := map[string]bool{}
	for _, sub := range subcommands {
		found[sub.Name()] = true
	}
	for _, want := range []string{"list", "sync", "add", "remove", "doctor"} {
		if !found[want] {
			t.Errorf("expected mcpCmd to have %q subcommand, got %v", want, subcommands)
		}
	}
}

// resetMcpCommandFlags clears package-level flag state so tests do not leak
// values into each other (pflag keeps values across Execute calls).
func resetMcpCommandFlags() {
	mcpAddProfile, mcpAddURL, mcpAddType = "", "", ""
	mcpAddAll, mcpAddForce = false, false
	mcpAddEnv, mcpAddHeaders = nil, nil
	mcpRemoveProfile, mcpRemoveAll = "", false
	mcpDoctorAll, mcpDoctorShared, mcpDoctorTimeout = false, false, "10s"
	mcpListAll, mcpListShared = false, false
}

// captureStdout redirects os.Stdout while fn runs and returns what it printed.
func captureStdout(fn func()) string {
	original := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		fn()
		return ""
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	fn()
	_ = w.Close()
	os.Stdout = original
	return <-done
}

// executeMcpCmd parses args into the command's flag set (so ArgsLenAtDash works)
// and invokes RunE directly — cobra's Command.Execute on a child command would
// delegate to root and print help instead of running this command.
func executeMcpCmd(c *cobra.Command, args []string) error {
	if err := c.ParseFlags(args); err != nil {
		return err
	}
	parsed := c.Flags().Args()
	if err := c.ValidateArgs(parsed); err != nil {
		return err
	}
	var runErr error
	_ = captureStdout(func() {
		runErr = c.RunE(c, parsed)
	})
	return runErr
}

// freshMcpAddCmd builds a new add command with a pristine flag set — the shared
// package-level pflag state carries ArgsLenAtDash across parses, which would
// otherwise leak the "--" position from a previous test into the next parse.
func freshMcpAddCmd(t *testing.T) *cobra.Command {
	t.Helper()
	resetMcpCommandFlags()
	c := &cobra.Command{
		Use:  mcpAddCmd.Use,
		Args: mcpAddCmd.Args,
		RunE: mcpAddCmd.RunE,
	}
	registerMcpAddFlags(c)
	return c
}

// freshMcpRemoveCmd builds a new remove command with a pristine flag set.
func freshMcpRemoveCmd(t *testing.T) *cobra.Command {
	t.Helper()
	resetMcpCommandFlags()
	c := &cobra.Command{
		Use:  mcpRemoveCmd.Use,
		Args: mcpRemoveCmd.Args,
		RunE: mcpRemoveCmd.RunE,
	}
	registerMcpRemoveFlags(c)
	return c
}

func TestMcpAddStdioCmd(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := profile.Create("work"); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Default (no -p/-a): goes to the shared registry, NOT the profile.
	if err := executeMcpCmd(freshMcpAddCmd(t), []string{"github", "--", "npx", "-y", "@modelcontextprotocol/server-github"}); err != nil {
		t.Fatalf("mcp add stdio failed: %v", err)
	}
	shared, err := mcp.ReadSharedMcpServers()
	if err != nil || len(shared) != 1 {
		t.Fatalf("expected 1 shared server, got %d (err: %v)", len(shared), err)
	}
	if shared[0].Name != "github" || shared[0].Command != "npx" || len(shared[0].Args) != 2 {
		t.Errorf("unexpected shared entry: %+v", shared[0])
	}
	localServers, err := mcp.ReadMcpServers("work")
	if err != nil || len(localServers) != 0 {
		t.Fatalf("default add must not touch the profile, got %v (err: %v)", localServers, err)
	}

	// Duplicate without --force fails
	if err := executeMcpCmd(freshMcpAddCmd(t), []string{"github", "--", "npx", "-y", "other"}); err == nil {
		t.Errorf("expected duplicate add to fail without --force")
	}

	// Duplicate with --force succeeds
	if err := executeMcpCmd(freshMcpAddCmd(t), []string{"github", "-f", "--", "npx", "-y", "other"}); err != nil {
		t.Fatalf("forced overwrite failed: %v", err)
	}
	shared, _ = mcp.ReadSharedMcpServers()
	if len(shared) != 1 || shared[0].Args[1] != "other" {
		t.Errorf("expected overwritten shared args, got %+v", shared)
	}

	// -p writes straight into the profile, bypassing the registry.
	if err := executeMcpCmd(freshMcpAddCmd(t), []string{"sqlite", "-p", "work", "--", "uvx", "mcp-server-sqlite"}); err != nil {
		t.Fatalf("mcp add -p failed: %v", err)
	}
	localServers, err = mcp.ReadMcpServers("work")
	if err != nil || len(localServers) != 1 || localServers[0].Name != "sqlite" {
		t.Fatalf("expected sqlite in profile work, got %v (err: %v)", localServers, err)
	}
	shared, _ = mcp.ReadSharedMcpServers()
	if len(shared) != 1 {
		t.Errorf("-p add must not touch the shared registry, got %+v", shared)
	}

	// Missing command and --url fails
	if err := executeMcpCmd(freshMcpAddCmd(t), []string{"lonely"}); err == nil {
		t.Errorf("expected add without command or --url to fail")
	}

	// Extra positional before "--" fails
	if err := executeMcpCmd(freshMcpAddCmd(t), []string{"name", "extra", "--", "npx"}); err == nil {
		t.Errorf("expected extra positional before \"--\" to fail")
	}
}

func TestMcpAddAllForceReportsPerProfile(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	// "work" already has the server locally; "other" does not.
	workDir, err := profile.Create("work")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	workCfg := filepath.Join(workDir, ".gemini", "config")
	_ = os.MkdirAll(workCfg, 0700)
	_ = os.WriteFile(filepath.Join(workCfg, "mcp_config.json"), []byte(
		`{"mcpServers": {"dup": {"command": "old-cmd"}}}`), 0600)
	if _, err := profile.Create("other"); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	addCmd := freshMcpAddCmd(t)
	if err := addCmd.ParseFlags([]string{"dup", "-a", "-f", "--", "npx", "-y", "x"}); err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	var runErr error
	out := captureStdout(func() {
		runErr = addCmd.RunE(addCmd, addCmd.Flags().Args())
	})
	if runErr != nil {
		t.Fatalf("mcp add -a -f failed: %v", err)
	}
	// The "Updated" line must only appear for the profile that actually had
	// the entry; "other" must be reported as "Added". (The ✓ glyph is wrapped
	// in ANSI codes, so count the words, not the glyph prefixes.)
	if added := strings.Count(out, "Added MCP server"); added != 1 {
		t.Errorf("expected exactly 1 'Added' line (for other), got %d:\n%s", added, out)
	}
	if updated := strings.Count(out, "Updated"); updated != 1 {
		t.Errorf("expected exactly 1 'Updated' line (for work), got %d:\n%s", updated, out)
	}
}

func TestMcpAddRemoteCmd(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := profile.Create("work"); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := executeMcpCmd(freshMcpAddCmd(t), []string{
		"linear", "--url", "https://mcp.linear.app/sse",
		"--header", "Authorization: Bearer tok", "-p", "work",
	}); err != nil {
		t.Fatalf("mcp add remote failed: %v", err)
	}

	servers, err := mcp.ReadMcpServers("work")
	if err != nil || len(servers) != 1 {
		t.Fatalf("expected 1 server, got %d (err: %v)", len(servers), err)
	}
	s := servers[0]
	if s.URL != "https://mcp.linear.app/sse" || s.Transport() != "sse" || s.Headers["Authorization"] != "Bearer tok" {
		t.Errorf("unexpected remote entry: %+v", s)
	}

	// --type http entry
	if err := executeMcpCmd(freshMcpAddCmd(t), []string{"fetch", "--url", "https://f.example.com/mcp", "--type", "http", "-p", "work"}); err != nil {
		t.Fatalf("mcp add http failed: %v", err)
	}

	// Invalid --type fails
	if err := executeMcpCmd(freshMcpAddCmd(t), []string{"bad", "--url", "https://x", "--type", "ws", "-p", "work"}); err == nil {
		t.Errorf("expected invalid --type to fail")
	}

	// Bad --env format fails (flags must appear before "--")
	if err := executeMcpCmd(freshMcpAddCmd(t), []string{"badenv", "--env", "NOSEPARATOR", "--", "npx"}); err == nil {
		t.Errorf("expected invalid --env to fail")
	}
}

func TestMcpRemoveCmd(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	dir1, err := profile.Create("work")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	cfgDir := filepath.Join(dir1, ".gemini", "config")
	_ = os.MkdirAll(cfgDir, 0700)
	configJSON := `{"mcpServers": {"github": {"command": "npx"}, "sqlite": {"command": "uvx"}}}`
	_ = os.WriteFile(filepath.Join(cfgDir, "mcp_config.json"), []byte(configJSON), 0600)

	if err := executeMcpCmd(freshMcpRemoveCmd(t), []string{"github", "-p", "work"}); err != nil {
		t.Fatalf("mcp remove failed: %v", err)
	}

	servers, err := mcp.ReadMcpServers("work")
	if err != nil || len(servers) != 1 || servers[0].Name != "sqlite" {
		t.Fatalf("expected only sqlite left, got %v (err: %v)", servers, err)
	}

	// Removing again fails
	if err := executeMcpCmd(freshMcpRemoveCmd(t), []string{"github", "-p", "work"}); err == nil {
		t.Errorf("expected removing missing server to fail")
	}

	// Default (no -p/-a): removes from the shared registry only.
	if err := mcp.AddSharedMcpServer(mcp.McpServerEntry{Name: "shared-one", Command: "npx"}, false); err != nil {
		t.Fatalf("AddSharedMcpServer failed: %v", err)
	}
	if err := executeMcpCmd(freshMcpRemoveCmd(t), []string{"shared-one"}); err != nil {
		t.Fatalf("shared remove failed: %v", err)
	}
	shared, err := mcp.ReadSharedMcpServers()
	if err != nil || len(shared) != 0 {
		t.Errorf("expected empty shared registry, got %v (err: %v)", shared, err)
	}
	servers, _ = mcp.ReadMcpServers("work")
	if len(servers) != 1 {
		t.Errorf("shared remove must not touch profile servers, got %v", servers)
	}

	// Removing a missing shared server fails
	if err := executeMcpCmd(freshMcpRemoveCmd(t), []string{"shared-one"}); err == nil {
		t.Errorf("expected removing missing shared server to fail")
	}
}

func TestMcpListDefaultShowsSharedAndEffective(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	dir1, err := profile.Create("work")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	cfgDir := filepath.Join(dir1, ".gemini", "config")
	_ = os.MkdirAll(cfgDir, 0700)
	_ = os.WriteFile(filepath.Join(cfgDir, "mcp_config.json"), []byte(
		`{"mcpServers": {"local-one": {"command": "uvx"}}}`), 0600)

	if err := mcp.AddSharedMcpServer(mcp.McpServerEntry{
		Name:    "shared-one",
		URL:     "https://shared.example.com/sse",
		Headers: map[string]string{"Authorization": "Bearer t"},
	}, false); err != nil {
		t.Fatalf("AddSharedMcpServer failed: %v", err)
	}

	resetMcpCommandFlags()
	out := captureStdout(func() {
		if err := mcpListCmd.RunE(mcpListCmd, []string{"work"}); err != nil {
			t.Errorf("mcp list failed: %v", err)
		}
	})
	for _, want := range []string{"Shared registry", "shared-one", "local-one", "shared", "local"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}

	// --shared lists only the registry
	resetMcpCommandFlags()
	mcpListShared = true
	out = captureStdout(func() {
		if err := mcpListCmd.RunE(mcpListCmd, nil); err != nil {
			t.Errorf("mcp list --shared failed: %v", err)
		}
	})
	if !strings.Contains(out, "shared-one") || strings.Contains(out, "local-one") {
		t.Errorf("--shared view should list registry only, got:\n%s", out)
	}
}

// TestHelperMcpServerCmd acts as a minimal MCP stdio server when the cmd test
// binary is spawned as a helper subprocess (AGYS_CMD_MCP_HELPER=1).
func TestHelperMcpServerCmd(t *testing.T) {
	if os.Getenv("AGYS_CMD_MCP_HELPER") != "1" {
		t.Skip("helper process only")
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		if req.Method == "initialize" {
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"serverInfo":{"name":"cmd-fake","version":"2.0"}}}`+"\n", req.ID)
		}
		if req.Method == "tools/list" {
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"echo"}]}}`+"\n", req.ID)
		}
	}
	os.Exit(0)
}

func TestMcpDoctorCmd(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_CMD_MCP_HELPER", "1")

	dir1, err := profile.Create("work")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	cfgDir := filepath.Join(dir1, ".gemini", "config")
	_ = os.MkdirAll(cfgDir, 0700)
	helperCmd := os.Args[0]
	configJSON := fmt.Sprintf(`{
  "mcpServers": {
    "good": {"command": %q, "args": ["-test.run=^TestHelperMcpServerCmd$", "-test.v=false"]},
    "broken": {"command": "agys-nonexistent-binary-xyz"}
  }
}`, helperCmd)
	_ = os.WriteFile(filepath.Join(cfgDir, "mcp_config.json"), []byte(configJSON), 0600)

	resetMcpCommandFlags()
	if err := mcpDoctorCmd.RunE(mcpDoctorCmd, []string{"work"}); err != nil {
		t.Fatalf("mcp doctor failed: %v", err)
	}

	// Invalid timeout fails
	resetMcpCommandFlags()
	mcpDoctorTimeout = "abc"
	if err := mcpDoctorCmd.RunE(mcpDoctorCmd, []string{"work"}); err == nil {
		t.Errorf("expected invalid --timeout to fail")
	}
}

func TestMcpPrintProfileServersRemote(t *testing.T) {
	// Smoke-test the list printer against stdio and remote entries.
	servers := []mcp.McpServerEntry{
		{Name: "local", Command: "npx", Args: []string{"-y", "x"}},
		{Name: "remote", URL: "https://mcp.example.com/sse", Headers: map[string]string{"Authorization": "Bearer tok"}},
	}
	out := captureStdout(func() {
		printProfileServers("smoke", servers)
	})
	if !strings.Contains(out, "stdio") || !strings.Contains(out, "sse") || !strings.Contains(out, "1 header(s)") {
		t.Errorf("expected transport and header info in list output, got:\n%s", out)
	}
}
