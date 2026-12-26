package mcpssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultTimeout is the default execution timeout for remote SSH commands.
	DefaultTimeout = 60 * time.Second
	// MaxTimeout is the hard upper bound for a single remote command timeout.
	MaxTimeout = 600 * time.Second
	// MaxOutputBytes caps captured stdout/stderr per command to avoid unbounded memory usage.
	MaxOutputBytes = 4 * 1024 * 1024

	maxControlPathLen = 95
)

// Config configures an SSH client backed by system OpenSSH and ControlMaster multiplexing.
type Config struct {
	Host           string
	DefaultCwd     string
	ControlPath    string
	DefaultTimeout time.Duration
}

// ExecResult captures the outcome of a remote shell command.
type ExecResult struct {
	Stdout    string
	Stderr    string
	ExitCode  int
	Truncated bool
}

// Runner executes a remote shell command and returns its result.
type Runner func(ctx context.Context, remoteCmd string, stdin io.Reader, timeout time.Duration) (ExecResult, error)

// Client executes remote commands over SSH with ControlMaster reuse.
type Client struct {
	cfg    Config
	runner Runner
}

// ValidateHost rejects empty or option-like hosts that could be misinterpreted as SSH flags.
func ValidateHost(host string) error {
	host = strings.TrimSpace(host)
	if host == "" {
		return fmt.Errorf("SSH host must not be empty")
	}
	if strings.HasPrefix(host, "-") {
		return fmt.Errorf("invalid SSH host %q: must not start with '-'", host)
	}
	if strings.ContainsAny(host, "\x00\r\n") {
		return fmt.Errorf("invalid SSH host %q: contains control characters", host)
	}
	return nil
}

// NewClient validates cfg and returns a Client using system OpenSSH.
func NewClient(cfg Config) (*Client, error) {
	if err := ValidateHost(cfg.Host); err != nil {
		return nil, err
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = DefaultTimeout
	}
	c := &Client{cfg: cfg}
	c.runner = c.runSSH
	return c, nil
}

// NewClientWithRunner constructs a Client with a custom Runner (primarily for tests).
func NewClientWithRunner(cfg Config, runner Runner) *Client {
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = DefaultTimeout
	}
	return &Client{cfg: cfg, runner: runner}
}

// Host returns the configured SSH target host.
func (c *Client) Host() string { return c.cfg.Host }

// DefaultCwd returns the configured default remote working directory.
func (c *Client) DefaultCwd() string { return c.cfg.DefaultCwd }

// CreateControlDir allocates a private (0700) directory and Unix socket path short enough
// for macOS sun_path limits. Callers own removing controlDir when finished.
func CreateControlDir() (controlDir, controlPath string, err error) {
	dir, err := os.MkdirTemp("", "as-*")
	if err != nil {
		return "", "", fmt.Errorf("failed to create SSH control dir: %w", err)
	}
	ctl := filepath.Join(dir, "c")
	if len(ctl) >= maxControlPathLen {
		_ = os.RemoveAll(dir)
		dir, err = os.MkdirTemp("/tmp", "as-*")
		if err != nil {
			return "", "", fmt.Errorf("failed to create short SSH control dir: %w", err)
		}
		ctl = filepath.Join(dir, "c")
	}
	return dir, ctl, nil
}

// BuildControlMasterArgs returns the OpenSSH flags to start a multiplexed background master.
func BuildControlMasterArgs(host, controlPath string) []string {
	return []string{
		"-M",
		"-N",
		"-f",
		"-o", "ControlPath=" + controlPath,
		// Keep the master alive for the whole session; StopControlMaster closes it explicitly on exit.
		"-o", "ControlPersist=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"--",
		host,
	}
}

// StartControlMaster opens an interactive SSH master connection so passwords, passphrases,
// 2FA prompts, and host-key confirmations run in the user's terminal before agy launches.
func StartControlMaster(ctx context.Context, host, controlPath string) error {
	if err := ValidateHost(host); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "ssh", BuildControlMasterArgs(host, controlPath)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to establish SSH connection to %s: %w", host, err)
	}
	return nil
}

// StopControlMaster gracefully terminates a previously started SSH master socket.
func StopControlMaster(host, controlPath string) {
	if host == "" || controlPath == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "ssh", "-O", "exit", "-o", "ControlPath="+controlPath, "--", host).Run()
}

// BuildSSHCommandArgs constructs non-interactive OpenSSH args that reuse controlPath when set.
func BuildSSHCommandArgs(cfg Config, remoteCmd string) []string {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
	}
	if cfg.ControlPath != "" {
		args = append(args,
			"-o", "ControlMaster=auto",
			"-o", "ControlPersist=10m",
			"-o", "ControlPath="+cfg.ControlPath,
		)
	}
	args = append(args, "--", cfg.Host, remoteCmd)
	return args
}

// Exec runs remoteCmd with optional stdin and timeout.
func (c *Client) Exec(ctx context.Context, remoteCmd string, stdin io.Reader, timeout time.Duration) (ExecResult, error) {
	if timeout <= 0 {
		timeout = c.cfg.DefaultTimeout
	}
	if timeout > MaxTimeout {
		timeout = MaxTimeout
	}
	return c.runner(ctx, remoteCmd, stdin, timeout)
}

// buildSSHEnv restores HOME from AGYS_REAL_HOME so OpenSSH finds the user's real
// ~/.ssh/config, known_hosts, and keys even when agys mcp-ssh runs inside agy's sandboxed HOME.
func buildSSHEnv(baseEnv []string) []string {
	var realHome string
	for _, kv := range baseEnv {
		if v, ok := strings.CutPrefix(kv, "AGYS_REAL_HOME="); ok && v != "" {
			realHome = v
		}
	}
	if realHome == "" {
		return baseEnv
	}
	out := make([]string, 0, len(baseEnv)+1)
	replaced := false
	for _, kv := range baseEnv {
		if strings.HasPrefix(kv, "HOME=") {
			if !replaced {
				out = append(out, "HOME="+realHome)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, "HOME="+realHome)
	}
	return out
}

func (c *Client) runSSH(ctx context.Context, remoteCmd string, stdin io.Reader, timeout time.Duration) (ExecResult, error) {
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, "ssh", BuildSSHCommandArgs(c.cfg, remoteCmd)...)
	cmd.Env = buildSSHEnv(os.Environ())
	cmd.Stdin = stdin

	stdout := newLimitedBuffer(MaxOutputBytes)
	stderr := newLimitedBuffer(MaxOutputBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	res := ExecResult{
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
		Truncated: stdout.truncated || stderr.truncated,
	}

	if err == nil {
		return res, nil
	}
	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		return res, fmt.Errorf("SSH command timed out after %s", timeout)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	return res, fmt.Errorf("SSH command failed: %w", err)
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

// ShellQuote quotes s for safe interpolation in POSIX sh commands.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\r\"'\\$`<>|&;()*?[]#~!") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// RemotePathExpr produces a POSIX shell expression for p, expanding a leading ~ or ~/.
func RemotePathExpr(p string) string {
	if p == "" {
		return "."
	}
	if p == "~" {
		return `"$HOME"`
	}
	if strings.HasPrefix(p, "~/") {
		return `"$HOME"/` + ShellQuote(p[2:])
	}
	return ShellQuote(p)
}

// ResolveRemotePath resolves p against defaultCwd using POSIX path rules.
func ResolveRemotePath(p, defaultCwd string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		if defaultCwd != "" {
			return defaultCwd
		}
		return "."
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") {
		return p
	}
	if defaultCwd != "" {
		if defaultCwd == "~" {
			return "~/" + path.Clean(p)
		}
		if strings.HasPrefix(defaultCwd, "~/") {
			return "~/" + path.Clean(strings.TrimPrefix(defaultCwd, "~/")+"/"+p)
		}
		return path.Join(defaultCwd, p)
	}
	return p
}
