package mcpssh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func newLocalShellClient(t *testing.T, defaultCwd string) *Client {
	t.Helper()
	runner := func(ctx context.Context, remoteCmd string, stdin io.Reader, timeout time.Duration) (ExecResult, error) {
		execCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(execCtx, "sh", "-c", remoteCmd)
		cmd.Stdin = stdin
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		res := ExecResult{Stdout: stdout.String(), Stderr: stderr.String()}
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				res.ExitCode = exitErr.ExitCode()
				return res, nil
			}
			return res, err
		}
		return res, nil
	}
	return NewClientWithRunner(Config{
		Host:           "test@remote",
		DefaultCwd:     defaultCwd,
		DefaultTimeout: 10 * time.Second,
	}, runner)
}

func TestValidateHostAndArgs(t *testing.T) {
	if err := ValidateHost(""); err == nil {
		t.Errorf("expected error for empty host")
	}
	if err := ValidateHost("-oProxyCommand=bad"); err == nil {
		t.Errorf("expected error for option-like host")
	}
	if err := ValidateHost("host\nname"); err == nil {
		t.Errorf("expected error for newline in host")
	}
	if err := ValidateHost("user@example.com"); err != nil {
		t.Errorf("unexpected error for valid host: %v", err)
	}

	args := BuildSSHCommandArgs(Config{Host: "user@host", ControlPath: "/tmp/as-1/c"}, "echo hi")
	want := []string{
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=10m",
		"-o", "ControlPath=/tmp/as-1/c",
		"--", "user@host", "echo hi",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("BuildSSHCommandArgs = %v, want %v", args, want)
	}

	masterArgs := BuildControlMasterArgs("user@host", "/tmp/as-1/c")
	wantMaster := []string{
		"-M", "-N", "-f",
		"-o", "ControlPath=/tmp/as-1/c",
		"-o", "ControlPersist=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"--", "user@host",
	}
	if !reflect.DeepEqual(masterArgs, wantMaster) {
		t.Fatalf("BuildControlMasterArgs = %v, want %v", masterArgs, wantMaster)
	}

	gotEnv := buildSSHEnv([]string{"HOME=/tmp/profile", "AGYS_REAL_HOME=/Users/real", "PATH=/usr/bin", "HOME=/tmp/dup"})
	wantEnv := []string{"HOME=/Users/real", "AGYS_REAL_HOME=/Users/real", "PATH=/usr/bin"}
	if !reflect.DeepEqual(gotEnv, wantEnv) {
		t.Fatalf("buildSSHEnv = %v, want %v", gotEnv, wantEnv)
	}
	untouched := []string{"HOME=/Users/real", "PATH=/usr/bin"}
	if got := buildSSHEnv(untouched); !reflect.DeepEqual(got, untouched) {
		t.Fatalf("buildSSHEnv(no AGYS_REAL_HOME) = %v, want %v", got, untouched)
	}
}

func TestToolsEndToEndWithLocalShell(t *testing.T) {
	root := t.TempDir()
	client := newLocalShellClient(t, root)
	ctx := context.Background()

	// Write a file with special shell characters in both path and content.
	relPath := "sub dir/it's $file.txt"
	content := "alpha 'single' \"double\" $HOME `cmd`\nbeta\ngamma\nbeta\n"
	writeRes, known, err := client.CallTool(ctx, "ssh_write_file", mustJSON(t, map[string]any{
		"path":    relPath,
		"content": content,
	}))
	if !known || err != nil || writeRes.IsError {
		t.Fatalf("ssh_write_file failed: known=%v err=%v res=%+v", known, err, writeRes)
	}

	fullPath := filepath.Join(root, relPath)
	if err := os.Chmod(fullPath, 0640); err != nil {
		t.Fatal(err)
	}

	// Read line range.
	readRes, _, _ := client.CallTool(ctx, "ssh_read_file", mustJSON(t, map[string]any{
		"path":       relPath,
		"start_line": 1,
		"end_line":   2,
	}))
	if readRes.IsError || !strings.Contains(readRes.Content[0].Text, "1\talpha 'single' \"double\" $HOME `cmd`") || !strings.Contains(readRes.Content[0].Text, "2\tbeta") {
		t.Fatalf("unexpected read output: %+v", readRes)
	}

	// Edit ambiguous target without replace_all must fail without mutating file.
	ambRes, _, _ := client.CallTool(ctx, "ssh_edit_file", mustJSON(t, map[string]any{
		"path":        relPath,
		"target":      "beta",
		"replacement": "BETA",
	}))
	if !ambRes.IsError || !strings.Contains(ambRes.Content[0].Text, "matched 2 times") {
		t.Fatalf("expected ambiguity error, got %+v", ambRes)
	}

	// Exact unique edit preserves file mode and special characters.
	editRes, _, _ := client.CallTool(ctx, "ssh_edit_file", mustJSON(t, map[string]any{
		"path":        relPath,
		"target":      "gamma",
		"replacement": "GAMMA $USER 'ok'",
	}))
	if editRes.IsError {
		t.Fatalf("ssh_edit_file failed: %+v", editRes)
	}
	info, err := os.Stat(fullPath)
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("expected mode 0640 preserved after edit, info=%v err=%v", info, err)
	}
	updated, err := os.ReadFile(fullPath)
	if err != nil || !strings.Contains(string(updated), "GAMMA $USER 'ok'") {
		t.Fatalf("unexpected updated file content: %q (err=%v)", string(updated), err)
	}

	// Append works.
	appRes, _, _ := client.CallTool(ctx, "ssh_write_file", mustJSON(t, map[string]any{
		"path":    relPath,
		"content": "delta\n",
		"append":  true,
	}))
	if appRes.IsError {
		t.Fatalf("ssh_write_file append failed: %+v", appRes)
	}

	// Exec respects default cwd and trailing comments inside braced command.
	execRes, _, _ := client.CallTool(ctx, "ssh_exec", mustJSON(t, map[string]any{
		"command": "pwd # trailing comment",
	}))
	if execRes.IsError || !strings.Contains(execRes.Content[0].Text, root) {
		t.Fatalf("unexpected exec output: %+v", execRes)
	}

	// List dir excludes .git contents.
	if err := os.MkdirAll(filepath.Join(root, ".git", "objects"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "objects", "abc"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	listRes, _, _ := client.CallTool(ctx, "ssh_list_dir", mustJSON(t, map[string]any{"max_depth": 4}))
	if listRes.IsError || strings.Contains(listRes.Content[0].Text, ".git/objects") || !strings.Contains(listRes.Content[0].Text, "it's $file.txt") {
		t.Fatalf("unexpected list output: %+v", listRes)
	}

	// Search finds exact fixed string and handles no-match cleanly.
	searchRes, _, _ := client.CallTool(ctx, "ssh_search", mustJSON(t, map[string]any{
		"pattern":       "GAMMA $USER 'ok'",
		"fixed_strings": true,
	}))
	if searchRes.IsError || !strings.Contains(searchRes.Content[0].Text, "GAMMA $USER 'ok'") {
		t.Fatalf("unexpected search output: %+v", searchRes)
	}
	noMatchRes, _, _ := client.CallTool(ctx, "ssh_search", mustJSON(t, map[string]any{
		"pattern": "definitely_absent_xyz_999",
	}))
	if noMatchRes.IsError || !strings.Contains(noMatchRes.Content[0].Text, "No matches found.") {
		t.Fatalf("expected clean no-match output, got %+v", noMatchRes)
	}
}

func TestServerJSONRPCProtocol(t *testing.T) {
	client := newLocalShellClient(t, t.TempDir())
	srv := NewServer(client)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ssh_exec","arguments":{"command":"echo pong"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"unknown/method"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}

	byID := map[int]string{}
	for _, line := range lines {
		var envelope struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal([]byte(line), &envelope); err != nil {
			t.Fatalf("failed to decode response %s: %v", line, err)
		}
		byID[envelope.ID] = line
	}

	var initResp struct {
		Result struct {
			Instructions string `json:"instructions"`
			ServerInfo   struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(byID[1]), &initResp); err != nil {
		t.Fatal(err)
	}
	if initResp.Result.ServerInfo.Name != "agys-mcp-ssh" || !strings.Contains(initResp.Result.Instructions, "test@remote") {
		t.Fatalf("unexpected initialize response: %s", byID[1])
	}

	var listResp struct {
		Result struct {
			Tools []ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(byID[2]), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Result.Tools) != 6 {
		t.Fatalf("expected 6 tools, got %d", len(listResp.Result.Tools))
	}

	if !strings.Contains(byID[3], "pong") {
		t.Fatalf("expected pong in tools/call response, got %s", byID[3])
	}
	if !strings.Contains(byID[4], "-32601") {
		t.Fatalf("expected method not found error (-32601), got %s", byID[4])
	}
}

func TestServerConcurrentToolCalls(t *testing.T) {
	client := newLocalShellClient(t, t.TempDir())
	srv := NewServer(client)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ssh_exec","arguments":{"command":"sleep 0.15; echo slow"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ssh_exec","arguments":{"command":"echo fast"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses, got %d:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], "fast") || !strings.Contains(lines[1], "slow") {
		t.Fatalf("expected fast call (id=2) to finish before slow call (id=1), got:\n%s", out.String())
	}
}

func TestListDirDashPrefixedName(t *testing.T) {
	root := t.TempDir()
	dashDir := filepath.Join(root, "-weird")
	if err := os.MkdirAll(dashDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dashDir, "hello.txt"), []byte("hi"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	client := newLocalShellClient(t, "")
	res, _, err := client.CallTool(context.Background(), "ssh_list_dir", mustJSON(t, map[string]any{"path": "-weird"}))
	if err != nil || res.IsError || !strings.Contains(res.Content[0].Text, "hello.txt") {
		t.Fatalf("expected dash-prefixed dir listing to succeed, err=%v res=%+v", err, res)
	}
}

func TestRemotePathExprAndResolve(t *testing.T) {
	if got := ResolveRemotePath("src/main.go", "/srv/app"); got != "/srv/app/src/main.go" {
		t.Errorf("got %q", got)
	}
	if got := ResolveRemotePath("src/main.go", "~/app"); got != "~/app/src/main.go" {
		t.Errorf("got %q", got)
	}
	if got := RemotePathExpr("~/my app"); got != `"$HOME"/'my app'` {
		t.Errorf("got %q", got)
	}
	if got := RemotePathExpr("~"); got != `"$HOME"` {
		t.Errorf("got %q", got)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
