package acpproxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
)

// RPCError represents a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// RPCMessage represents a generic JSON-RPC 2.0 request, notification, or response.
type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// readLine reads the next non-empty NDJSON line from r without a fixed 64KB token limit.
func readLine(r *bufio.Reader) ([]byte, error) {
	for {
		line, err := r.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			// Return the trimmed JSON line even if err == io.EOF (last line without trailing newline).
			if err != nil && errors.Is(err, io.EOF) {
				return trimmed, nil
			}
			return trimmed, err
		}
		if err != nil {
			return nil, err
		}
	}
}

// jsonWriter serializes JSON-RPC frames line-by-line safely across goroutines.
type jsonWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func newJSONWriter(w io.Writer) *jsonWriter {
	return &jsonWriter{w: w}
}

func (jw *jsonWriter) WriteMessage(msg *RPCMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	jw.mu.Lock()
	defer jw.mu.Unlock()
	_, err = jw.w.Write(data)
	return err
}

// canonicalIDKey normalizes a raw JSON-RPC ID into a stable map key.
func canonicalIDKey(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(trimmed)); err == nil {
		return buf.String()
	}
	return trimmed
}

// extractSessionID extracts the top-level "sessionId" string from a JSON object payload,
// streaming top-level keys so it returns immediately once "sessionId" is seen.
func extractSessionID(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return ""
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return ""
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ""
		}
		key, ok := keyTok.(string)
		if !ok {
			return ""
		}
		if key == "sessionId" {
			var sid string
			if err := dec.Decode(&sid); err != nil {
				return ""
			}
			return sid
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return ""
		}
	}
	return ""
}

// rewriteSessionID replaces top-level "sessionId" when it matches `from` (or unconditionally if `from` is empty)
// while preserving all other fields verbatim.
func rewriteSessionID(raw json.RawMessage, from, to string) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 || to == "" || (from != "" && from == to) {
		return raw
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw
	}
	curRaw, exists := m["sessionId"]
	if !exists {
		return raw
	}
	var cur string
	if err := json.Unmarshal(curRaw, &cur); err != nil {
		return raw
	}
	if from != "" && cur != from {
		return raw
	}
	if cur == to {
		return raw
	}
	encoded, err := json.Marshal(to)
	if err != nil {
		return raw
	}
	m["sessionId"] = encoded
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}
