package profile

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestFakeMcpStdioServer doubles as a minimal MCP stdio server when the test
// binary is spawned as a helper subprocess (AGYS_FAKE_MCP_SERVER=1).
func TestFakeMcpStdioServer(t *testing.T) {
	if os.Getenv("AGYS_FAKE_MCP_SERVER") != "1" {
		t.Skip("helper process only")
	}
	mode := os.Getenv("AGYS_FAKE_MCP_MODE")

	// Some servers print banners/logs before speaking JSON-RPC.
	if mode != "silent" {
		fmt.Fprintln(os.Stderr, "fake-mcp: starting up")
		fmt.Println("banner line that is not JSON")
	}
	if mode == "exit" {
		fmt.Fprintln(os.Stderr, "fatal: cannot bind resource")
		os.Exit(3)
	}

	scanner := bufio.NewScanner(os.Stdin)
	if mode == "linger" {
		// Servers that ignore stdin EOF and keep running (common npx/node
		// behavior) — the probe must kill it without waiting for exit.
		served := make(chan struct{})
		go func() {
			defer close(served)
			for scanner.Scan() {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
					continue
				}
				if req.Method == "initialize" {
					fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"serverInfo":{"name":"linger-server","version":"9"}}}`+"\n", req.ID)
				}
				if req.Method == "tools/list" {
					fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"a"}]}}`+"\n", req.ID)
				}
			}
		}()
		<-served // stdin closed by the probe cleanup — keep running regardless
		select {}
	}
	writer := bufio.NewWriter(os.Stdout)
	defer func() { _ = writer.Flush() }()

	send := func(id any, result map[string]any) {
		payload := map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
		data, _ := json.Marshal(payload)
		fmt.Fprintln(writer, string(data))
		_ = writer.Flush()
	}

	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			if mode == "hang" {
				continue // never respond
			}
			send(json.RawMessage(req.ID), map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "fake-server", "version": "1.2.3"},
			})
		case "notifications/initialized":
			// no response expected
		case "tools/list":
			if os.Getenv("AGYS_FAKE_MCP_TOOLS") == "0" {
				errPayload := map[string]any{
					"jsonrpc": "2.0",
					"id":      json.RawMessage(req.ID),
					"error":   map[string]any{"code": -32601, "message": "method not found"},
				}
				data, _ := json.Marshal(errPayload)
				fmt.Fprintln(writer, string(data))
				_ = writer.Flush()
				continue
			}
			send(json.RawMessage(req.ID), map[string]any{
				"tools": []map[string]any{
					{"name": "tool_a"}, {"name": "tool_b"}, {"name": "tool_c"},
				},
			})
		}
	}
	os.Exit(0)
}

// fakeMcpServerCommand returns the command line for a fake MCP stdio server;
// behavior is selected via AGYS_FAKE_MCP_MODE in the environment.
func fakeMcpServerCommand() (string, []string) {
	return os.Args[0], []string{"-test.run=^TestFakeMcpStdioServer$", "-test.v=false"}
}

func TestCheckMcpStdioHealthy(t *testing.T) {
	t.Setenv("AGYS_FAKE_MCP_SERVER", "1")
	t.Setenv("AGYS_FAKE_MCP_MODE", "normal")

	command, args := fakeMcpServerCommand()
	entry := McpServerEntry{Name: "fake", Command: command, Args: args}

	res := CheckMcpServer(context.Background(), entry, 15*time.Second)
	if !res.OK {
		t.Fatalf("expected healthy, got detail: %s", res.Detail)
	}
	if res.ServerName != "fake-server" || res.Version != "1.2.3" {
		t.Errorf("unexpected serverInfo: %q v%q", res.ServerName, res.Version)
	}
	if res.Tools != 3 {
		t.Errorf("expected 3 tools, got %d", res.Tools)
	}
	if res.LatencyMs < 0 {
		t.Errorf("unexpected negative latency: %d", res.LatencyMs)
	}
}

func TestCheckMcpStdioNoToolsMethod(t *testing.T) {
	t.Setenv("AGYS_FAKE_MCP_SERVER", "1")
	t.Setenv("AGYS_FAKE_MCP_MODE", "normal")
	t.Setenv("AGYS_FAKE_MCP_TOOLS", "0")

	command, args := fakeMcpServerCommand()
	entry := McpServerEntry{Name: "fake", Command: command, Args: args}

	res := CheckMcpServer(context.Background(), entry, 15*time.Second)
	if !res.OK {
		t.Fatalf("expected healthy without tools support, got detail: %s", res.Detail)
	}
	if res.Tools != -1 {
		t.Errorf("expected tools -1 (unknown), got %d", res.Tools)
	}
}

func TestCheckMcpStdioLingeringServerFastShutdown(t *testing.T) {
	t.Setenv("AGYS_FAKE_MCP_SERVER", "1")
	t.Setenv("AGYS_FAKE_MCP_MODE", "linger")

	command, args := fakeMcpServerCommand()
	entry := McpServerEntry{Name: "linger", Command: command, Args: args}

	start := time.Now()
	res := CheckMcpServer(context.Background(), entry, 15*time.Second)
	elapsed := time.Since(start)
	if !res.OK {
		t.Fatalf("expected healthy, got detail: %s", res.Detail)
	}
	if res.ServerName != "linger-server" {
		t.Errorf("unexpected serverInfo: %q", res.ServerName)
	}
	// Healthy probes must not pay the 2s shutdown grace for servers that
	// ignore stdin EOF — the response is already captured, so the cleanup
	// kills immediately.
	if elapsed > 1500*time.Millisecond {
		t.Errorf("healthy probe against a lingering server took too long: %v", elapsed)
	}
}

func TestCheckMcpStdioExitsImmediately(t *testing.T) {
	t.Setenv("AGYS_FAKE_MCP_SERVER", "1")
	t.Setenv("AGYS_FAKE_MCP_MODE", "exit")

	command, args := fakeMcpServerCommand()
	entry := McpServerEntry{Name: "fake", Command: command, Args: args}

	res := CheckMcpServer(context.Background(), entry, 15*time.Second)
	if res.OK {
		t.Fatalf("expected failure for instantly exiting server")
	}
	if !strings.Contains(res.Detail, "fatal: cannot bind resource") {
		t.Errorf("expected stderr in detail, got: %s", res.Detail)
	}
}

func TestCheckMcpStdioHangTimesOut(t *testing.T) {
	t.Setenv("AGYS_FAKE_MCP_SERVER", "1")
	t.Setenv("AGYS_FAKE_MCP_MODE", "hang")

	command, args := fakeMcpServerCommand()
	entry := McpServerEntry{Name: "fake", Command: command, Args: args}

	start := time.Now()
	res := CheckMcpServer(context.Background(), entry, 1*time.Second)
	if res.OK {
		t.Fatalf("expected failure for hanging server")
	}
	if !strings.Contains(res.Detail, "timeout") {
		t.Errorf("expected timeout detail, got: %s", res.Detail)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("timeout probe took too long: %v", elapsed)
	}
}

func TestCheckMcpStdioCommandNotFound(t *testing.T) {
	entry := McpServerEntry{Name: "missing", Command: "agys-nonexistent-binary-xyz", Args: []string{"--version"}}
	res := CheckMcpServer(context.Background(), entry, 5*time.Second)
	if res.OK {
		t.Fatalf("expected failure for missing binary")
	}
	if !strings.Contains(res.Detail, "failed to start") {
		t.Errorf("unexpected detail: %s", res.Detail)
	}
}

func TestCheckMcpServersOrderAndConcurrency(t *testing.T) {
	t.Setenv("AGYS_FAKE_MCP_SERVER", "1")
	t.Setenv("AGYS_FAKE_MCP_MODE", "normal")
	t.Setenv("AGYS_FAKE_MCP_TOOLS", "0")

	command, args := fakeMcpServerCommand()
	entries := []McpServerEntry{
		{Name: "first", Command: command, Args: args},
		{Name: "second", Command: command, Args: args},
		{Name: "third", Command: command, Args: args},
	}
	results := CheckMcpServers(context.Background(), entries, 15*time.Second, 2)
	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}
	for i, want := range []string{"first", "second", "third"} {
		if results[i].Entry.Name != want || !results[i].OK {
			t.Errorf("results[%d] = %+v, want healthy %q", i, results[i], want)
		}
	}
}

// --- remote (HTTP) tests ---

func TestCheckMcpRemoteStreamableHTTP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
			Params *struct {
				Headers map[string]string `json:"-"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcpProtocolVersion,
					"serverInfo":      map[string]any{"name": "remote-fake", "version": "0.9.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{"name": "get"}, {"name": "post"}},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
		}
	}))
	defer server.Close()

	entry := McpServerEntry{Name: "remote", URL: server.URL, Type: "http"}
	res := CheckMcpServer(context.Background(), entry, 10*time.Second)
	if !res.OK {
		t.Fatalf("expected healthy remote server, got detail: %s", res.Detail)
	}
	if res.ServerName != "remote-fake" || res.Version != "0.9.0" {
		t.Errorf("unexpected serverInfo: %q v%q", res.ServerName, res.Version)
	}
	if res.Tools != 2 {
		t.Errorf("expected 2 tools, got %d", res.Tools)
	}
}

func TestCheckMcpRemoteAuthError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer server.Close()

	entry := McpServerEntry{Name: "authed", URL: server.URL}
	res := CheckMcpServer(context.Background(), entry, 10*time.Second)
	if res.OK {
		t.Fatalf("expected failure for 401 server")
	}
	if !strings.Contains(res.Detail, "authentication required") {
		t.Errorf("unexpected detail: %s", res.Detail)
	}
}

func TestCheckMcpRemoteSSEFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, ": keepalive\n\n")
			return
		}
		// SSE-only servers reject POST initialize.
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}))
	defer server.Close()

	entry := McpServerEntry{Name: "sse-only", URL: server.URL}
	res := CheckMcpServer(context.Background(), entry, 10*time.Second)
	if !res.OK {
		t.Fatalf("expected SSE fallback to succeed, got detail: %s", res.Detail)
	}
	if !strings.Contains(res.Detail, "SSE endpoint") {
		t.Errorf("unexpected detail: %s", res.Detail)
	}
}

func TestCheckMcpRemoteHeadersPassed(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"serverInfo": map[string]any{"name": "header-check", "version": "1"},
			},
		})
	}))
	defer server.Close()

	entry := McpServerEntry{
		Name:    "remote",
		URL:     server.URL,
		Type:    "http",
		Headers: map[string]string{"Authorization": "Bearer secret-token"},
	}
	res := CheckMcpServer(context.Background(), entry, 10*time.Second)
	if !res.OK {
		t.Fatalf("expected healthy remote server, got detail: %s", res.Detail)
	}
	if gotAuth != "Bearer secret-token" {
		t.Errorf("Authorization header not forwarded, got %q", gotAuth)
	}
}
