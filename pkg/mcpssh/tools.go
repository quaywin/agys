package mcpssh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	defaultReadLines   = 800
	maxReadBytes       = 64 * 1024
	defaultListDepth   = 2
	maxListDepth       = 5
	maxListEntries     = 500
	defaultSearchLimit = 100
	maxSearchLimit     = 500
)

// ToolDefinition describes an MCP tool exposed in tools/list.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ToolResult is the MCP tools/call result payload.
type ToolResult struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ToolContent represents a single content block in an MCP tool result.
type ToolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func textResult(text string, isError bool) ToolResult {
	return ToolResult{
		Content: []ToolContent{{Type: "text", Text: text}},
		IsError: isError,
	}
}

// Tools returns the MCP tool definitions tailored to the configured host and default cwd.
func (c *Client) Tools() []ToolDefinition {
	location := c.cfg.Host
	if c.cfg.DefaultCwd != "" {
		location = fmt.Sprintf("%s:%s", c.cfg.Host, c.cfg.DefaultCwd)
	}
	return []ToolDefinition{
		{
			Name:        "ssh_exec",
			Description: fmt.Sprintf("Execute a shell command on remote SSH host %s. Relative paths start from the configured default working directory unless cwd is provided.", location),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":         map[string]any{"type": "string", "description": "Shell command to run on the remote host."},
					"cwd":             map[string]any{"type": "string", "description": "Optional remote working directory (defaults to configured remote path)."},
					"timeout_seconds": map[string]any{"type": "integer", "description": "Optional timeout in seconds (default 60, max 600)."},
				},
				"required": []string{"command"},
			},
		},
		{
			Name:        "ssh_read_file",
			Description: fmt.Sprintf("Read a text file from remote SSH host %s with optional 1-indexed line range (defaults to first %d lines).", location, defaultReadLines),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":       map[string]any{"type": "string", "description": "Remote file path."},
					"start_line": map[string]any{"type": "integer", "description": "First line to read (1-indexed, inclusive)."},
					"end_line":   map[string]any{"type": "integer", "description": "Last line to read (1-indexed, inclusive)."},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "ssh_edit_file",
			Description: fmt.Sprintf("Edit a file on remote SSH host %s using exact string matching and atomic write (preserves file mode).", location),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string", "description": "Remote file path."},
					"target":      map[string]any{"type": "string", "description": "Exact text to match and replace."},
					"replacement": map[string]any{"type": "string", "description": "Replacement text."},
					"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences instead of requiring a unique match."},
				},
				"required": []string{"path", "target", "replacement"},
			},
		},
		{
			Name:        "ssh_write_file",
			Description: fmt.Sprintf("Write or append content to a file on remote SSH host %s (creates parent directories; overwrites atomically).", location),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "description": "Remote file path."},
					"content": map[string]any{"type": "string", "description": "File content to write or append."},
					"append":  map[string]any{"type": "boolean", "description": "Append to existing file instead of overwriting."},
				},
				"required": []string{"path", "content"},
			},
		},
		{
			Name:        "ssh_list_dir",
			Description: fmt.Sprintf("List files and directories on remote SSH host %s (skips .git and node_modules contents, capped at %d entries).", location, maxListEntries),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":      map[string]any{"type": "string", "description": "Remote directory path (defaults to configured remote path or '.')."},
					"max_depth": map[string]any{"type": "integer", "description": "Maximum depth to traverse (default 2, max 5)."},
				},
			},
		},
		{
			Name:        "ssh_search",
			Description: fmt.Sprintf("Search file contents on remote SSH host %s (uses rg when available, otherwise grep -rnI).", location),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern":       map[string]any{"type": "string", "description": "Regex pattern (or literal text when fixed_strings=true)."},
					"path":          map[string]any{"type": "string", "description": "Remote file or directory to search (defaults to configured remote path or '.')."},
					"fixed_strings": map[string]any{"type": "boolean", "description": "Treat pattern as a literal fixed string."},
					"max_results":   map[string]any{"type": "integer", "description": "Maximum matching lines to return (default 100, max 500)."},
				},
				"required": []string{"pattern"},
			},
		},
	}
}

// CallTool dispatches an MCP tools/call request. Unknown tools return ok=false.
func (c *Client) CallTool(ctx context.Context, name string, rawArgs json.RawMessage) (ToolResult, bool, error) {
	switch name {
	case "ssh_exec":
		var args struct {
			Command        string `json:"command"`
			Cwd            string `json:"cwd"`
			TimeoutSeconds int    `json:"timeout_seconds"`
		}
		if err := decodeToolArgs(rawArgs, &args); err != nil {
			return ToolResult{}, true, err
		}
		return c.toolExec(ctx, args.Command, args.Cwd, args.TimeoutSeconds), true, nil
	case "ssh_read_file":
		var args struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
		}
		if err := decodeToolArgs(rawArgs, &args); err != nil {
			return ToolResult{}, true, err
		}
		return c.toolReadFile(ctx, args.Path, args.StartLine, args.EndLine), true, nil
	case "ssh_edit_file":
		var args struct {
			Path        string `json:"path"`
			Target      string `json:"target"`
			Replacement string `json:"replacement"`
			ReplaceAll  bool   `json:"replace_all"`
		}
		if err := decodeToolArgs(rawArgs, &args); err != nil {
			return ToolResult{}, true, err
		}
		return c.toolEditFile(ctx, args.Path, args.Target, args.Replacement, args.ReplaceAll), true, nil
	case "ssh_write_file":
		var args struct {
			Path    string `json:"path"`
			Content string `json:"content"`
			Append  bool   `json:"append"`
		}
		if err := decodeToolArgs(rawArgs, &args); err != nil {
			return ToolResult{}, true, err
		}
		return c.toolWriteFile(ctx, args.Path, args.Content, args.Append), true, nil
	case "ssh_list_dir":
		var args struct {
			Path     string `json:"path"`
			MaxDepth int    `json:"max_depth"`
		}
		if err := decodeToolArgs(rawArgs, &args); err != nil {
			return ToolResult{}, true, err
		}
		return c.toolListDir(ctx, args.Path, args.MaxDepth), true, nil
	case "ssh_search":
		var args struct {
			Pattern      string `json:"pattern"`
			Path         string `json:"path"`
			FixedStrings bool   `json:"fixed_strings"`
			MaxResults   int    `json:"max_results"`
		}
		if err := decodeToolArgs(rawArgs, &args); err != nil {
			return ToolResult{}, true, err
		}
		return c.toolSearch(ctx, args.Pattern, args.Path, args.FixedStrings, args.MaxResults), true, nil
	default:
		return ToolResult{}, false, fmt.Errorf("unknown tool %q", name)
	}
}

func decodeToolArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	return nil
}

func (c *Client) toolExec(ctx context.Context, command, cwd string, timeoutSeconds int) ToolResult {
	if strings.TrimSpace(command) == "" {
		return textResult("command must not be empty", true)
	}
	targetCwd := c.cfg.DefaultCwd
	if strings.TrimSpace(cwd) != "" {
		targetCwd = ResolveRemotePath(cwd, c.cfg.DefaultCwd)
	}

	remoteCmd := command
	if targetCwd != "" {
		// Wrap command in braces with surrounding newlines so trailing comments don't consume '}'
		// and a failed cd prevents the command from running in the wrong directory.
		remoteCmd = fmt.Sprintf("cd -- %s && {\n%s\n}", RemotePathExpr(targetCwd), command)
	}

	timeout := c.cfg.DefaultTimeout
	if timeoutSeconds > 0 {
		timeout = time.Duration(timeoutSeconds) * time.Second
	}

	res, err := c.Exec(ctx, remoteCmd, nil, timeout)
	if err != nil {
		return textResult(formatExecOutput(res, err), true)
	}
	return textResult(formatExecOutput(res, nil), false)
}

func formatExecOutput(res ExecResult, err error) string {
	var b strings.Builder
	if err != nil {
		fmt.Fprintf(&b, "Error: %v\n", err)
	} else if res.ExitCode != 0 {
		fmt.Fprintf(&b, "Exit code: %d\n", res.ExitCode)
	}
	if res.Stdout != "" {
		b.WriteString(res.Stdout)
		if !strings.HasSuffix(res.Stdout, "\n") {
			b.WriteByte('\n')
		}
	}
	if res.Stderr != "" {
		if b.Len() > 0 {
			b.WriteString("\n[stderr]\n")
		}
		b.WriteString(res.Stderr)
		if !strings.HasSuffix(res.Stderr, "\n") {
			b.WriteByte('\n')
		}
	}
	if res.Truncated {
		b.WriteString("\n[output truncated at 4 MiB]\n")
	}
	if b.Len() == 0 {
		return "(no output)"
	}
	return strings.TrimRight(b.String(), "\n")
}

func (c *Client) toolReadFile(ctx context.Context, rawPath string, startLine, endLine int) ToolResult {
	if strings.TrimSpace(rawPath) == "" {
		return textResult("path must not be empty", true)
	}
	resolved := ResolveRemotePath(rawPath, c.cfg.DefaultCwd)
	if startLine <= 0 {
		startLine = 1
	}
	if endLine <= 0 {
		endLine = startLine + defaultReadLines - 1
	}
	if endLine < startLine {
		return textResult("end_line must be greater than or equal to start_line", true)
	}

	// Stream raw file bytes and slice lines in Go so quoting/locale/awk differences cannot corrupt content.
	readScript := fmt.Sprintf("f=%s; [ -e \"$f\" ] || { echo 'file not found' >&2; exit 2; }; [ ! -d \"$f\" ] || { echo 'path is a directory' >&2; exit 3; }; cat -- \"$f\"", RemotePathExpr(resolved))
	res, err := c.Exec(ctx, readScript, nil, c.cfg.DefaultTimeout)
	if err != nil {
		return textResult(formatExecOutput(res, err), true)
	}
	if res.ExitCode != 0 {
		return textResult(fmt.Sprintf("failed to read %s: %s", resolved, strings.TrimSpace(res.Stderr)), true)
	}

	content := res.Stdout
	if content == "" {
		return textResult(fmt.Sprintf("Path: %s (empty file)", resolved), false)
	}
	lines := strings.Split(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	total := len(lines)
	if startLine > total {
		return textResult(fmt.Sprintf("Path: %s (start_line %d exceeds total lines %d)", resolved, startLine, total), false)
	}
	if endLine > total {
		endLine = total
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Path: %s (showing lines %d-%d of %d)\n", resolved, startLine, endLine, total)
	bytesWritten := 0
	lastShown := startLine - 1
	for i := startLine; i <= endLine; i++ {
		line := strconv.Itoa(i) + "\t" + lines[i-1] + "\n"
		if bytesWritten > 0 && bytesWritten+len(line) > maxReadBytes {
			fmt.Fprintf(&b, "... (truncated at %d bytes; pass start_line=%d to continue)", maxReadBytes, i)
			break
		}
		b.WriteString(line)
		bytesWritten += len(line)
		lastShown = i
	}
	if res.Truncated && lastShown == total {
		b.WriteString("... (source file truncated at 4 MiB)")
	}
	return textResult(strings.TrimRight(b.String(), "\n"), false)
}

func (c *Client) toolEditFile(ctx context.Context, rawPath, target, replacement string, replaceAll bool) ToolResult {
	if strings.TrimSpace(rawPath) == "" {
		return textResult("path must not be empty", true)
	}
	if target == "" {
		return textResult("target must not be empty", true)
	}
	resolved := ResolveRemotePath(rawPath, c.cfg.DefaultCwd)

	readScript := fmt.Sprintf("f=%s; [ -f \"$f\" ] || { echo 'file not found or not a regular file' >&2; exit 2; }; cat -- \"$f\"", RemotePathExpr(resolved))
	res, err := c.Exec(ctx, readScript, nil, c.cfg.DefaultTimeout)
	if err != nil {
		return textResult(formatExecOutput(res, err), true)
	}
	if res.ExitCode != 0 {
		return textResult(fmt.Sprintf("failed to read %s: %s", resolved, strings.TrimSpace(res.Stderr)), true)
	}
	if res.Truncated {
		return textResult(fmt.Sprintf("refusing to edit %s: file exceeds 4 MiB safety limit", resolved), true)
	}

	count := strings.Count(res.Stdout, target)
	if count == 0 {
		return textResult(fmt.Sprintf("target not found in %s", resolved), true)
	}
	if count > 1 && !replaceAll {
		return textResult(fmt.Sprintf("target matched %d times in %s; include more surrounding context or set replace_all=true", count, resolved), true)
	}

	var updated string
	if replaceAll {
		updated = strings.ReplaceAll(res.Stdout, target, replacement)
	} else {
		updated = strings.Replace(res.Stdout, target, replacement, 1)
	}

	// Copy existing file first so permissions are preserved, overwrite temp file from stdin, then swap atomically.
	writeScript := fmt.Sprintf(
		`set -e; f=%s; tmp="${f}.agys_edit_$$"; trap 'rm -f -- "$tmp"' EXIT; cp -p -- "$f" "$tmp"; cat > "$tmp"; mv -f -- "$tmp" "$f"; trap - EXIT`,
		RemotePathExpr(resolved),
	)
	writeRes, writeErr := c.Exec(ctx, writeScript, strings.NewReader(updated), c.cfg.DefaultTimeout)
	if writeErr != nil {
		return textResult(formatExecOutput(writeRes, writeErr), true)
	}
	if writeRes.ExitCode != 0 {
		return textResult(fmt.Sprintf("failed to write %s: %s", resolved, strings.TrimSpace(writeRes.Stderr)), true)
	}
	replaced := 1
	if replaceAll {
		replaced = count
	}
	return textResult(fmt.Sprintf("Updated %s (%d replacement(s)).", resolved, replaced), false)
}

func (c *Client) toolWriteFile(ctx context.Context, rawPath, content string, appendMode bool) ToolResult {
	if strings.TrimSpace(rawPath) == "" {
		return textResult("path must not be empty", true)
	}
	resolved := ResolveRemotePath(rawPath, c.cfg.DefaultCwd)
	pathExpr := RemotePathExpr(resolved)

	var script string
	if appendMode {
		script = fmt.Sprintf(`set -e; f=%s; mkdir -p -- "$(dirname -- "$f")"; cat >> "$f"`, pathExpr)
	} else {
		script = fmt.Sprintf(
			`set -e; f=%s; mkdir -p -- "$(dirname -- "$f")"; tmp="${f}.agys_write_$$"; trap 'rm -f -- "$tmp"' EXIT; if [ -f "$f" ]; then cp -p -- "$f" "$tmp"; fi; cat > "$tmp"; mv -f -- "$tmp" "$f"; trap - EXIT`,
			pathExpr,
		)
	}

	res, err := c.Exec(ctx, script, strings.NewReader(content), c.cfg.DefaultTimeout)
	if err != nil {
		return textResult(formatExecOutput(res, err), true)
	}
	if res.ExitCode != 0 {
		return textResult(fmt.Sprintf("failed to write %s: %s", resolved, strings.TrimSpace(res.Stderr)), true)
	}
	action := "Wrote"
	if appendMode {
		action = "Appended"
	}
	return textResult(fmt.Sprintf("%s %d bytes to %s.", action, len(content), resolved), false)
}

func (c *Client) toolListDir(ctx context.Context, rawPath string, maxDepth int) ToolResult {
	resolved := ResolveRemotePath(rawPath, c.cfg.DefaultCwd)
	if maxDepth <= 0 {
		maxDepth = defaultListDepth
	}
	if maxDepth > maxListDepth {
		maxDepth = maxListDepth
	}

	script := fmt.Sprintf(
		`d=%s; case "$d" in -*) d="./$d" ;; esac; [ -d "$d" ] || { echo 'directory not found' >&2; exit 2; }; `+
			`find "$d" -maxdepth %d \( -name .git -o -name node_modules \) -prune -o -print | head -n %d`,
		RemotePathExpr(resolved), maxDepth, maxListEntries+1,
	)
	res, err := c.Exec(ctx, script, nil, c.cfg.DefaultTimeout)
	if err != nil {
		return textResult(formatExecOutput(res, err), true)
	}
	if res.ExitCode != 0 {
		return textResult(fmt.Sprintf("failed to list %s: %s", resolved, strings.TrimSpace(res.Stderr)), true)
	}
	lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return textResult("(empty)", false)
	}
	truncated := len(lines) > maxListEntries
	if truncated {
		lines = lines[:maxListEntries]
	}
	out := strings.Join(lines, "\n")
	if truncated {
		out += fmt.Sprintf("\n... (truncated at %d entries)", maxListEntries)
	}
	return textResult(out, false)
}

func (c *Client) toolSearch(ctx context.Context, pattern, rawPath string, fixedStrings bool, maxResults int) ToolResult {
	if pattern == "" {
		return textResult("pattern must not be empty", true)
	}
	resolved := ResolveRemotePath(rawPath, c.cfg.DefaultCwd)
	if maxResults <= 0 {
		maxResults = defaultSearchLimit
	}
	if maxResults > maxSearchLimit {
		maxResults = maxSearchLimit
	}

	rgFixed := ""
	grepFixed := ""
	if fixedStrings {
		rgFixed = " -F"
		grepFixed = " -F"
	}

	script := fmt.Sprintf(
		`p=%s; d=%s; `+
			`if command -v rg >/dev/null 2>&1; then `+
			`rg -n --no-heading --color=never%s -- "$p" "$d"; `+
			`elif grep --help 2>&1 | grep -q -- '--exclude-dir'; then `+
			`grep -rnI --exclude-dir=.git --exclude-dir=node_modules%s -- "$p" "$d"; `+
			`else `+
			`grep -rnI%s -- "$p" "$d"; `+
			`fi`,
		ShellQuote(pattern), RemotePathExpr(resolved), rgFixed, grepFixed, grepFixed,
	)

	res, err := c.Exec(ctx, script, nil, c.cfg.DefaultTimeout)
	if err != nil {
		return textResult(formatExecOutput(res, err), true)
	}
	if res.ExitCode == 1 && strings.TrimSpace(res.Stderr) == "" {
		return textResult("No matches found.", false)
	}
	if res.ExitCode != 0 {
		return textResult(fmt.Sprintf("search failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr)), true)
	}

	trimmed := strings.TrimRight(res.Stdout, "\n")
	if trimmed == "" {
		return textResult("No matches found.", false)
	}
	lines := strings.Split(trimmed, "\n")
	truncated := len(lines) > maxResults
	if truncated {
		lines = lines[:maxResults]
	}
	out := strings.Join(lines, "\n")
	if truncated {
		out += fmt.Sprintf("\n... (truncated at %d matches)", maxResults)
	}
	return textResult(out, false)
}
