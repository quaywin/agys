package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/quaywin/agys/pkg/version"
)

// McpHealthResult is the outcome of a single MCP server health probe.
type McpHealthResult struct {
	Entry      McpServerEntry
	OK         bool
	Detail     string // human-readable error or supplementary info
	ServerName string // serverInfo.name reported by the server
	Version    string // serverInfo.version reported by the server
	Tools      int    // number of tools from tools/list; -1 when unknown
	LatencyMs  int64
}

const (
	mcpProtocolVersion  = "2024-11-05"
	mcpProbeTimeout     = 10 * time.Second
	mcpToolsListTimeout = 3 * time.Second
	mcpShutdownGrace    = 500 * time.Millisecond
	mcpWaitAfterKill    = 500 * time.Millisecond
	mcpDrainTimeout     = 250 * time.Millisecond
)

// CheckMcpServers probes all entries concurrently (bounded by concurrency) and
// returns results in the same order as the input slice.
func CheckMcpServers(ctx context.Context, entries []McpServerEntry, timeout time.Duration, concurrency int) []McpHealthResult {
	results := make([]McpHealthResult, len(entries))
	if len(entries) == 0 {
		return results
	}
	if concurrency < 1 {
		concurrency = 1
	}

	indexes := make(chan int)
	var wg sync.WaitGroup
	worker := func() {
		defer wg.Done()
		for i := range indexes {
			results[i] = CheckMcpServer(ctx, entries[i], timeout)
		}
	}
	for w := 0; w < concurrency && w < len(entries); w++ {
		wg.Add(1)
		go worker()
	}
	for i := range entries {
		indexes <- i
	}
	close(indexes)
	wg.Wait()

	return results
}

// CheckMcpServer performs a minimal MCP handshake against one server:
// spawn/connect, initialize, and (when supported) count tools via tools/list.
func CheckMcpServer(ctx context.Context, entry McpServerEntry, timeout time.Duration) McpHealthResult {
	if timeout <= 0 {
		timeout = mcpProbeTimeout
	}
	if entry.Transport() == "stdio" {
		return checkMcpStdioServer(ctx, entry, timeout)
	}
	return checkMcpRemoteServer(ctx, entry, timeout)
}

// --- JSON-RPC helpers ---

type mcpRPCRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      int64          `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params,omitempty"`
}

type mcpRPCResponse struct {
	Result *struct {
		ServerInfo *struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Tools []json.RawMessage `json:"tools"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func mcpInitializeRequest(id int64) mcpRPCRequest {
	return mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  "initialize",
		Params: map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "agys", "version": version.GetVersionInfo()},
		},
	}
}

func mcpToolsListRequest(id int64) mcpRPCRequest {
	return mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  "tools/list",
		Params:  map[string]any{},
	}
}

func marshalRPC(req mcpRPCRequest) []byte {
	data, _ := json.Marshal(req)
	return data
}

// parseRPCResponse decodes a JSON-RPC payload and reports serverInfo/tools.
func parseRPCResponse(payload []byte) (serverName, ver string, tools int, rpcErr string, ok bool) {
	var resp mcpRPCResponse
	if err := json.Unmarshal(payload, &resp); err != nil {
		return "", "", -1, fmt.Sprintf("invalid JSON-RPC response: %v", err), false
	}
	if resp.Error != nil {
		return "", "", -1, fmt.Sprintf("JSON-RPC error %d: %s", resp.Error.Code, resp.Error.Message), false
	}
	if resp.Result == nil {
		return "", "", -1, "response has neither result nor error", false
	}
	if resp.Result.ServerInfo != nil {
		serverName = resp.Result.ServerInfo.Name
		ver = resp.Result.ServerInfo.Version
	}
	tools = -1
	if resp.Result.Tools != nil {
		tools = len(resp.Result.Tools)
	}
	return serverName, ver, tools, "", true
}

// --- stdio transport ---

func checkMcpStdioServer(ctx context.Context, entry McpServerEntry, timeout time.Duration) McpHealthResult {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res := McpHealthResult{Entry: entry, Tools: -1}
	start := time.Now()

	cmd := newMcpCommand(probeCtx, entry.Command, entry.Args...)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		res.Detail = fmt.Sprintf("failed to open stdin pipe: %v", err)
		return res
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		res.Detail = fmt.Sprintf("failed to open stdout pipe: %v", err)
		return res
	}
	var stderrBuf syncBuffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		res.Detail = fmt.Sprintf("failed to start %q: %v", entry.Command, err)
		return res
	}

	// Set once the initialize response is captured; drives the fast shutdown
	// path in the cleanup below.
	probeSucceeded := false

	// Read stdout lines in the background; the probe never blocks past the deadline.
	// The buffer absorbs lines emitted after the consumer has moved on, and the
	// cleanup drains whatever remains so this goroutine can always finish.
	lines := make(chan string, 256)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer close(lines) // signal EOF to the consumer
		scanner := bufio.NewScanner(stdoutPipe)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()

	// Ensure the process (and its children, where supported) is gone on return,
	// and every wait below is bounded so nothing can hang the probe.
	defer func() {
		_ = stdinPipe.Close()
		finished := make(chan struct{})
		go func() {
			// cmd.Wait reaps the child AND releases exec-managed pipe fds —
			// a raw Process.Wait would leak one fd per probe.
			_ = cmd.Wait()
			close(finished)
		}()
		if probeSucceeded {
			// The response is already captured — stop the server right away
			// instead of burning the shutdown grace on servers that ignore
			// stdin EOF (the common npx/node kind).
			killMcpProcess(cmd)
		} else {
			// Failure path: give the child a moment to flush stderr first.
			select {
			case <-finished:
			case <-time.After(mcpShutdownGrace):
				killMcpProcess(cmd)
			}
		}
		select {
		case <-finished:
		case <-time.After(mcpWaitAfterKill):
		}
		// Drain pending stdout lines until EOF, bounded so a grandchild holding
		// the pipe write end cannot hang the cleanup.
		drainTimer := time.After(mcpDrainTimeout)
		for {
			select {
			case _, open := <-lines:
				if !open {
					return
				}
			case <-readDone:
				return
			case <-drainTimer:
				_ = stdoutPipe.Close()
				return
			}
		}
	}()

	writeLine := func(payload []byte) error {
		if _, err := stdinPipe.Write(append(payload, '\n')); err != nil {
			return err
		}
		return nil
	}

	// 1. initialize handshake
	if err := writeLine(marshalRPC(mcpInitializeRequest(1))); err != nil {
		res.Detail = fmt.Sprintf("failed to send initialize: %v", err)
		return res
	}
	payload, err := waitForRPCResponse(lines, probeCtx, 1, &stderrBuf, timeout, readDone)
	if err != nil {
		res.Detail = err.Error()
		return res
	}
	name, ver, _, rpcErr, ok := parseRPCResponse(payload)
	if !ok {
		res.Detail = rpcErr
		return res
	}
	res.ServerName, res.Version = name, ver
	probeSucceeded = true

	// Latency reflects the handshake, not the optional tools/list round trip.
	res.LatencyMs = time.Since(start).Milliseconds()

	// 2. notifications/initialized (no response expected)
	initNotification, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	_ = writeLine(initNotification)

	// 3. tools/list (best effort — a server without tools is still healthy).
	// Capped at its own short deadline so servers without tool support are
	// reported quickly instead of burning the whole probe timeout.
	if err := writeLine(marshalRPC(mcpToolsListRequest(2))); err == nil {
		toolsCtx, toolsCancel := context.WithTimeout(probeCtx, mcpToolsListTimeout)
		if toolsPayload, toolsErr := waitForRPCResponse(lines, toolsCtx, 2, &stderrBuf, mcpToolsListTimeout, readDone); toolsErr == nil {
			if _, _, tools, _, toolsOK := parseRPCResponse(toolsPayload); toolsOK && tools >= 0 {
				res.Tools = tools
			}
		}
		toolsCancel()
	}

	res.OK = true
	if res.ServerName == "" {
		res.Detail = "handshake succeeded but serverInfo was omitted"
	}
	return res
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitForRPCResponse drains stdout lines until the JSON-RPC response with the
// wanted id arrives, the context expires, or the stream ends. readDone lets the
// EOF path wait briefly for the child's stderr to finish copying before it is
// included in the failure detail.
func waitForRPCResponse(lines <-chan string, probeCtx context.Context, wantID int64, stderrBuf *syncBuffer, timeout time.Duration, readDone <-chan struct{}) ([]byte, error) {
	waitForStderr := func() string {
		select {
		case <-readDone:
		case <-time.After(mcpDrainTimeout):
		}
		return strings.TrimSpace(stderrBuf.String())
	}
	for {
		select {
		case <-probeCtx.Done():
			remaining := waitForStderr()
			if remaining != "" {
				return nil, fmt.Errorf("timeout after %s (server stderr: %s)", timeout, oneLine(remaining, 300))
			}
			return nil, fmt.Errorf("timeout waiting for response to request id %d", wantID)
		case line, open := <-lines:
			if !open {
				remaining := waitForStderr()
				if remaining != "" {
					return nil, fmt.Errorf("server exited before responding (stderr: %s)", oneLine(remaining, 300))
				}
				return nil, fmt.Errorf("server closed stdout before responding to request id %d", wantID)
			}
			payload, id, isResponse := decodeRPCLine(line)
			if !isResponse || id != wantID {
				continue
			}
			return payload, nil
		}
	}
}

// decodeRPCLine extracts a JSON-RPC response (id + raw payload) from one stdout
// line, tolerating servers that print banners or logs before/after messages.
func decodeRPCLine(line string) (payload []byte, id int64, isResponse bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "{") {
		return nil, 0, false
	}
	var probe struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
		Method  string          `json:"method"`
	}
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return nil, 0, false
	}
	// Responses carry an id and either result or error; skip notifications/requests.
	if len(probe.ID) == 0 || probe.Method != "" || (len(probe.Result) == 0 && len(probe.Error) == 0) {
		return nil, 0, false
	}
	if err := json.Unmarshal(probe.ID, &id); err != nil {
		return nil, 0, false
	}
	return []byte(trimmed), id, true
}

func oneLine(s string, max int) string {
	// Rune-safe truncation via the shared helper instead of byte slicing
	// (which can cut a multi-byte rune mid-sequence).
	return profile.TruncateTitle(strings.ReplaceAll(s, "\n", " · "), max)
}

// --- remote transports (streamable HTTP + SSE fallback) ---

type mcpHTTPClient struct {
	client  *http.Client
	url     string
	headers map[string]string
}

func newMcpHTTPClient(entry McpServerEntry, timeout time.Duration) *mcpHTTPClient {
	return &mcpHTTPClient{
		client:  &http.Client{Timeout: timeout},
		url:     entry.URL,
		headers: entry.Headers,
	}
}

// callRPC posts one JSON-RPC request and extracts the response payload,
// transparently handling both JSON and SSE (text/event-stream) replies.
func (c *mcpHTTPClient) callRPC(ctx context.Context, req mcpRPCRequest) ([]byte, error) {
	body, contentType, err := c.postRPC(ctx, req)
	if err != nil {
		return nil, err
	}
	return decodeHTTPRPCResponse(body, contentType, req.ID)
}

func (c *mcpHTTPClient) postRPC(ctx context.Context, req mcpRPCRequest) ([]byte, string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(marshalRPC(req)))
	if err != nil {
		return nil, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}
	httpResp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = httpResp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, 4*1024*1024))
	if err != nil {
		return nil, "", fmt.Errorf("failed reading response body: %w", err)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		detail := oneLine(strings.TrimSpace(string(body)), 200)
		if detail == "" {
			detail = httpResp.Status
		}
		switch httpResp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, "", fmt.Errorf("HTTP %d: authentication required — check headers/credentials (%s)", httpResp.StatusCode, detail)
		case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotAcceptable:
			return nil, "", &mcpSSEFallbackError{statusCode: httpResp.StatusCode}
		default:
			return nil, "", fmt.Errorf("HTTP %d: %s", httpResp.StatusCode, detail)
		}
	}
	return body, httpResp.Header.Get("Content-Type"), nil
}

// mcpSSEFallbackError signals that the endpoint rejected POST and may be an SSE-only server.
type mcpSSEFallbackError struct {
	statusCode int
}

func (e *mcpSSEFallbackError) Error() string {
	return fmt.Sprintf("HTTP %d (POST rejected)", e.statusCode)
}

func decodeHTTPRPCResponse(body []byte, contentType string, wantID int64) ([]byte, error) {
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if mediaType == "text/event-stream" {
		for _, rawEvent := range strings.Split(string(body), "\n\n") {
			for _, line := range strings.Split(rawEvent, "\n") {
				if data, ok := strings.CutPrefix(line, "data:"); ok {
					if payload, id, isResponse := decodeRPCLine(strings.TrimSpace(data)); isResponse && id == wantID {
						return payload, nil
					}
				}
			}
		}
		return nil, fmt.Errorf("no JSON-RPC response with id %d found in SSE stream", wantID)
	}
	payload, id, isResponse := decodeRPCLine(string(body))
	if !isResponse {
		return nil, fmt.Errorf("unexpected non-JSON-RPC response body")
	}
	if id != wantID {
		return nil, fmt.Errorf("response id %d does not match request id %d", id, wantID)
	}
	return payload, nil
}

// probeSSEEndpoint performs the legacy SSE handshake fallback: a GET on the
// endpoint must return an event stream (HTTP 200) to be considered reachable.
func (c *mcpHTTPClient) probeSSEEndpoint(ctx context.Context) error {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}
	httpResp, err := c.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("unreachable: %v", err)
	}
	defer func() { _ = httpResp.Body.Close() }()
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d on SSE GET", httpResp.StatusCode)
	}
	return nil
}

func checkMcpRemoteServer(ctx context.Context, entry McpServerEntry, timeout time.Duration) McpHealthResult {
	res := McpHealthResult{Entry: entry, Tools: -1}
	start := time.Now()
	client := newMcpHTTPClient(entry, timeout)

	payload, err := client.callRPC(ctx, mcpInitializeRequest(1))
	if err != nil {
		var sseErr *mcpSSEFallbackError
		if errors.As(err, &sseErr) {
			sseProbeErr := client.probeSSEEndpoint(ctx)
			if sseProbeErr == nil {
				res.OK = true
				res.Detail = "reachable (SSE endpoint)"
				res.LatencyMs = time.Since(start).Milliseconds()
				return res
			}
			res.Detail = fmt.Sprintf("initialize failed: %v; SSE probe: %v", err, sseProbeErr)
			return res
		}
		res.Detail = fmt.Sprintf("initialize failed: %v", err)
		return res
	}

	name, ver, _, rpcErr, ok := parseRPCResponse(payload)
	if !ok {
		res.Detail = rpcErr
		return res
	}
	res.ServerName, res.Version = name, ver

	if toolsPayload, toolsErr := client.callRPC(ctx, mcpToolsListRequest(2)); toolsErr == nil {
		if _, _, tools, _, toolsOK := parseRPCResponse(toolsPayload); toolsOK && tools >= 0 {
			res.Tools = tools
		}
	}

	res.LatencyMs = time.Since(start).Milliseconds()
	res.OK = true
	return res
}
