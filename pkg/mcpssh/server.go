package mcpssh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"

	"github.com/quaywin/agys/pkg/version"
)

const mcpProtocolVersion = "2024-11-05"

// Server serves the MCP SSH tools over newline-delimited stdio JSON-RPC 2.0.
type Server struct {
	client *Client
	writeM sync.Mutex
}

// NewServer creates an MCP stdio server wrapping client.
func NewServer(client *Client) *Server {
	return &Server{client: client}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Serve processes JSON-RPC requests from in and writes responses to out until EOF or ctx cancellation.
// tools/call requests run concurrently so multiple remote calls multiplex over ControlMaster.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	reader := bufio.NewReader(in)
	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			s.handleLine(ctx, line, out, &wg)
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (s *Server) handleLine(ctx context.Context, line []byte, out io.Writer, wg *sync.WaitGroup) {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		s.writeResponse(out, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: fmt.Sprintf("parse error: %v", err)},
		})
		return
	}

	// Notifications omit "id" and must not receive a response.
	if len(bytes.TrimSpace(req.ID)) == 0 {
		return
	}

	switch req.Method {
	case "initialize":
		instructions := fmt.Sprintf(
			"Connected to remote SSH host %s", s.client.Host(),
		)
		if cwd := s.client.DefaultCwd(); cwd != "" {
			instructions += fmt.Sprintf(" (default remote working directory: %s)", cwd)
		}
		instructions += ". For tasks targeting the remote server, use ssh_exec, ssh_read_file, ssh_edit_file, ssh_write_file, ssh_list_dir, and ssh_search instead of local file or shell tools."

		s.writeResponse(out, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{
					"name":    "agys-mcp-ssh",
					"version": version.GetVersionInfo(),
				},
				"instructions": instructions,
			},
		})
	case "ping":
		s.writeResponse(out, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		})
	case "tools/list":
		s.writeResponse(out, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": s.client.Tools()},
		})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeResponse(out, rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: fmt.Sprintf("invalid params: %v", err)},
			})
			return
		}
		reqID := append(json.RawMessage(nil), req.ID...)
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, known, err := s.client.CallTool(ctx, params.Name, params.Arguments)
			if !known || err != nil {
				s.writeResponse(out, rpcResponse{
					JSONRPC: "2.0",
					ID:      reqID,
					Error:   &rpcError{Code: -32602, Message: err.Error()},
				})
				return
			}
			s.writeResponse(out, rpcResponse{
				JSONRPC: "2.0",
				ID:      reqID,
				Result:  result,
			})
		}()
	default:
		s.writeResponse(out, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		})
	}
}

func (s *Server) writeResponse(out io.Writer, resp rpcResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		return
	}
	data = append(data, '\n')
	s.writeM.Lock()
	defer s.writeM.Unlock()
	_, _ = out.Write(data)
}
