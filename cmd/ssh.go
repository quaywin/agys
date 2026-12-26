package cmd

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\r\"'\\$`<>|&;()") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func startLocalHTTPProxy() (int, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, func() {}, err
	}
	port := listener.Addr().(*net.TCPAddr).Port

	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				destConn, err := net.DialTimeout("tcp", r.Host, 10*time.Second)
				if err != nil {
					http.Error(w, err.Error(), http.StatusServiceUnavailable)
					return
				}
				hijacker, ok := w.(http.Hijacker)
				if !ok {
					http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
					destConn.Close()
					return
				}
				clientConn, bufrw, err := hijacker.Hijack()
				if err != nil {
					destConn.Close()
					return
				}
				_, _ = bufrw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
				_ = bufrw.Flush()

				go func() {
					_, _ = io.Copy(destConn, bufrw)
					destConn.Close()
				}()
				go func() {
					_, _ = io.Copy(clientConn, destConn)
					clientConn.Close()
				}()
			} else {
				req, err := http.NewRequest(r.Method, r.URL.String(), r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				req.Header = r.Header
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
					return
				}
				defer resp.Body.Close()
				for k, vv := range resp.Header {
					for _, v := range vv {
						w.Header().Add(k, v)
					}
				}
				w.WriteHeader(resp.StatusCode)
				_, _ = io.Copy(w, resp.Body)
			}
		}),
	}

	go func() {
		_ = server.Serve(listener)
	}()

	cleanup := func() {
		_ = server.Close()
		_ = listener.Close()
	}

	return port, cleanup, nil
}

func remoteProfileDirExpr(profileName string) string {
	return fmt.Sprintf("\"$HOME\"/.agys/profiles/%s", shellQuote(profileName))
}

// buildProfileSyncTar packs local profile auth files, onboarding state across Gemini dirs
// (and settings.json under tmpSettingsName so the remote host only installs it if missing)
// into an uncompressed POSIX tar stream.
func buildProfileSyncTar(localProfileDir, tmpSettingsName string) ([]byte, int, bool, error) {
	localCliDir := filepath.Join(localProfileDir, ".gemini", "antigravity-cli")

	// Tokens & auth state are always synced to keep credentials and identity fresh.
	alwaysSyncFiles := []string{
		"antigravity-oauth-token-unified",
		"antigravity-oauth-token",
		"jetski-standalone-oauth-token",
		"antigravity_state.pbtxt",
		"jetski_state.pbtxt",
		"installation_id",
	}

	// Mirror onboarding state files across the other Gemini dirs so direct `agy`
	// runs (without remote `agys`) skip first-run onboarding consistently.
	onboardingFiles := []string{
		"antigravity_state.pbtxt",
		"jetski_state.pbtxt",
		"installation_id",
	}
	extraOnboardingDirs := []string{
		".gemini",
		".gemini/antigravity",
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	fileCount := 0

	addFile := func(srcPath, archiveName string) error {
		info, err := os.Stat(srcPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return nil
		}
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", srcPath, err)
		}
		hdr := &tar.Header{
			Name:    archiveName,
			Mode:    0600,
			Size:    int64(len(data)),
			ModTime: info.ModTime(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("failed to write tar header for %s: %w", archiveName, err)
		}
		if _, err := tw.Write(data); err != nil {
			return fmt.Errorf("failed to write tar payload for %s: %w", archiveName, err)
		}
		fileCount++
		return nil
	}

	for _, file := range alwaysSyncFiles {
		if err := addFile(filepath.Join(localCliDir, file), ".gemini/antigravity-cli/"+file); err != nil {
			_ = tw.Close()
			return nil, 0, false, err
		}
	}

	for _, relDir := range extraOnboardingDirs {
		for _, file := range onboardingFiles {
			relPath := relDir + "/" + file
			if err := addFile(filepath.Join(localProfileDir, filepath.FromSlash(relPath)), relPath); err != nil {
				_ = tw.Close()
				return nil, 0, false, err
			}
		}
	}

	// Stage settings.json separately so existing remote workspace trust state is preserved.
	if tmpSettingsName != "" {
		if err := addFile(filepath.Join(localCliDir, "settings.json"), ".gemini/antigravity-cli/"+tmpSettingsName); err != nil {
			_ = tw.Close()
			return nil, 0, false, err
		}
	}

	if err := tw.Close(); err != nil {
		return nil, 0, false, fmt.Errorf("failed to finalize tar archive: %w", err)
	}

	hasUnifiedMarker := profile.HasUnifiedSessionMarker(localProfileDir)
	return buf.Bytes(), fileCount, hasUnifiedMarker, nil
}

func buildRemoteSyncCommand(profileName string, hasTar bool, tmpSettingsName string, hasUnifiedMarker bool) string {
	var parts []string
	parts = append(parts,
		"set -e",
		"umask 077",
		fmt.Sprintf("PROFILE_DIR=%s", remoteProfileDirExpr(profileName)),
		`CLI_DIR="$PROFILE_DIR/.gemini/antigravity-cli"`,
		`mkdir -p "$CLI_DIR" "$PROFILE_DIR/.gemini/antigravity"`,
	)
	if hasTar {
		parts = append(parts, `tar -xf - -C "$PROFILE_DIR"`)
		if tmpSettingsName != "" {
			quotedTmp := shellQuote(tmpSettingsName)
			parts = append(parts,
				fmt.Sprintf(`if [ -f "$CLI_DIR/"%s ]; then if [ ! -f "$CLI_DIR/settings.json" ]; then mv "$CLI_DIR/"%s "$CLI_DIR/settings.json"; else rm -f "$CLI_DIR/"%s; fi; fi`, quotedTmp, quotedTmp, quotedTmp),
			)
		}
		parts = append(parts, `chmod 600 "$CLI_DIR"/*token* 2>/dev/null || true`)
	}
	if hasUnifiedMarker {
		parts = append(parts,
			`touch "$PROFILE_DIR/.gemini/antigravity-unified-session" "$CLI_DIR/antigravity-oauth-token-unified-session"`,
			`chmod 600 "$PROFILE_DIR/.gemini/antigravity-unified-session" "$CLI_DIR/antigravity-oauth-token-unified-session"`,
		)
	}
	return fmt.Sprintf("sh -c %s", shellQuote(strings.Join(parts, "; ")))
}

func syncProfileToRemote(ctx context.Context, server string, profileName string) error {
	localProfileDir, err := profile.GetProfileDir(profileName)
	if err != nil {
		return fmt.Errorf("failed to get local profile directory for %q: %w", profileName, err)
	}

	tmpSettingsName := fmt.Sprintf("settings.json.agys_tmp_%d", os.Getpid())
	tarBytes, fileCount, hasUnifiedMarker, err := buildProfileSyncTar(localProfileDir, tmpSettingsName)
	if err != nil {
		return err
	}
	if fileCount == 0 && !hasUnifiedMarker {
		return nil
	}

	remoteCmd := buildRemoteSyncCommand(profileName, fileCount > 0, tmpSettingsName, hasUnifiedMarker)
	sshCmd := exec.CommandContext(ctx, "ssh",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		server, remoteCmd)
	if fileCount > 0 {
		sshCmd.Stdin = bytes.NewReader(tarBytes)
	}
	sshCmd.Stderr = os.Stderr
	if err := sshCmd.Run(); err != nil {
		return fmt.Errorf("failed to sync profile %q to %s: %w", profileName, server, err)
	}

	return nil
}

func buildRemoteSSHCommand(server, remotePath, targetProfile string, remotePort int, agyArgs []string) string {
	var agyArgsStr string
	var directAgyArgsStr string
	if len(agyArgs) > 0 {
		var quoted []string
		for _, arg := range agyArgs {
			quoted = append(quoted, shellQuote(arg))
		}
		joined := strings.Join(quoted, " ")
		agyArgsStr = " -- " + joined
		directAgyArgsStr = " " + joined
	}

	quotedProfile := shellQuote(targetProfile)
	agysRunCmd := fmt.Sprintf("agys run %s", quotedProfile)
	cdPrefix := ""
	if remotePath != "" {
		cdPrefix = fmt.Sprintf("cd %s && ", shellQuote(remotePath))
	}

	proxyEnv := fmt.Sprintf("export HTTP_PROXY=http://127.0.0.1:%d HTTPS_PROXY=http://127.0.0.1:%d http_proxy=http://127.0.0.1:%d https_proxy=http://127.0.0.1:%d ALL_PROXY=http://127.0.0.1:%d all_proxy=http://127.0.0.1:%d;",
		remotePort, remotePort, remotePort, remotePort, remotePort, remotePort)
	sshEnv := fmt.Sprintf("export AGYS_SSH_SERVER=%s; export AGYS_SSH_PATH=%s;", shellQuote(server), shellQuote(remotePath))
	profileDirExpr := remoteProfileDirExpr(targetProfile)

	innerCmd := fmt.Sprintf(
		`export PATH="$HOME/.local/bin:$HOME/bin:$HOME/go/bin:$HOME/.gemini/antigravity-cli/bin:/usr/local/bin:/opt/homebrew/bin:$PATH"; `+
			`%s`+
			`%s`+
			`if ! command -v agy >/dev/null 2>&1; then `+
			`echo "[agys] Auto-installing agy (Antigravity CLI) on %s (downloading ~70MB release package over SSH tunnel, please wait)..." >&2; `+
			`curl -fsSL https://antigravity.google/cli/install.sh | bash || true; `+
			`export PATH="$HOME/.local/bin:$HOME/bin:$HOME/go/bin:$HOME/.gemini/antigravity-cli/bin:/usr/local/bin:/opt/homebrew/bin:$PATH"; `+
			`fi; `+
			`%sif command -v agys >/dev/null 2>&1; then exec %s%s; `+
			`elif command -v agy >/dev/null 2>&1; then `+
			`AGYS_REAL_HOME="$HOME"; `+
			`AGYS_PROFILE_DIR=%s; `+
			`mkdir -p "$AGYS_PROFILE_DIR/.gemini/antigravity-cli" "$AGYS_PROFILE_DIR/.config" "$AGYS_PROFILE_DIR/.local/share"; `+
			`export AGYS_PROFILE=%s AGYS_REAL_HOME="$AGYS_REAL_HOME" HOME="$AGYS_PROFILE_DIR" USERPROFILE="$AGYS_PROFILE_DIR"; `+
			`export GEMINI_DIR="$AGYS_PROFILE_DIR/.gemini" GEMINI_CLI_DIR="$AGYS_PROFILE_DIR/.gemini/antigravity-cli" ANTIGRAVITY_DIR="$AGYS_PROFILE_DIR/.gemini/antigravity-cli"; `+
			`export XDG_CONFIG_HOME="$AGYS_PROFILE_DIR/.config" XDG_DATA_HOME="$AGYS_PROFILE_DIR/.local/share" XDG_CACHE_HOME="${XDG_CACHE_HOME:-$AGYS_REAL_HOME/.cache}"; `+
			`export AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true; `+
			`export GOPATH="${GOPATH:-$AGYS_REAL_HOME/go}" CARGO_HOME="${CARGO_HOME:-$AGYS_REAL_HOME/.cargo}" RUSTUP_HOME="${RUSTUP_HOME:-$AGYS_REAL_HOME/.rustup}"; `+
			`export NPM_CONFIG_CACHE="${NPM_CONFIG_CACHE:-$AGYS_REAL_HOME/.npm}"; `+
			`if [ -z "${GIT_CONFIG_GLOBAL:-}" ] && [ -f "$AGYS_REAL_HOME/.gitconfig" ]; then export GIT_CONFIG_GLOBAL="$AGYS_REAL_HOME/.gitconfig"; fi; `+
			`unset SSH_CLIENT SSH_CONNECTION SSH_TTY; `+
			`export TERM_PROGRAM="${TERM_PROGRAM:-agys}"; `+
			`exec agy%s; `+
			`else `+
			`echo "[agys] Error: Unable to locate agy on %s." >&2; exit 127; `+
			`fi`,
		proxyEnv, sshEnv, server, cdPrefix, agysRunCmd, agyArgsStr, profileDirExpr, quotedProfile, directAgyArgsStr, server,
	)

	return fmt.Sprintf("sh -c %s", shellQuote(innerCmd))
}

func buildSSHExecArgs(server string, remotePort, proxyPort int, remoteCmd string) []string {
	return []string{
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"-o", "ExitOnForwardFailure=yes",
		"-R", fmt.Sprintf("%d:127.0.0.1:%d", remotePort, proxyPort),
		"-t", server, remoteCmd,
	}
}

func waitForSSHProcess(ctx context.Context, proc *os.Process, done <-chan error, killTimeout time.Duration) error {
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		if proc != nil {
			_ = proc.Signal(syscall.SIGTERM)
		}
		timer := time.NewTimer(killTimeout)
		defer timer.Stop()
		select {
		case err := <-done:
			return err
		case <-timer.C:
			if proc != nil {
				_ = proc.Kill()
			}
			return <-done
		}
	}
}

var sshCmd = &cobra.Command{
	Use:               "ssh <server> [remote_path] [profile_name] -- [agy_commands]",
	Short:             "Execute agy natively on a remote server over SSH at a specific path",
	SilenceUsage:      true,
	ValidArgsFunction: CompleteSSHArgs,
	Long: `Connects to a remote host over SSH with pseudo-terminal (PTY) allocation (-t),
syncing local profile credentials in a single SSH tar stream and tunneling API requests through a local proxy.
Only agy is required on the remote host: if agys is already installed remotely it is reused, otherwise agy runs directly with inline profile env sandboxing.

Examples:
  agys ssh user@remote-server
  agys ssh user@remote-server work
  agys ssh user@remote-server /var/www/myproject work
  agys ssh user@remote-server /var/www/myproject work -- --dangerously-skip-permissions
`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		server := args[0]
		var remotePath string
		var profileName string
		var agyArgs []string

		remaining := args[1:]
		if len(remaining) > 0 {
			first := remaining[0]
			if strings.HasPrefix(first, "/") || strings.HasPrefix(first, "~") || strings.HasPrefix(first, "./") || strings.Contains(first, "/") {
				remotePath = first
				remaining = remaining[1:]
			}
		}

		if len(remaining) > 0 {
			first := remaining[0]
			if !strings.HasPrefix(first, "-") {
				exists, _, _ := profile.Exists(first)
				if profile.IsAuto(first) || exists {
					profileName = first
					agyArgs = remaining[1:]
				} else if remotePath == "" {
					remotePath = first
					remaining = remaining[1:]
					if len(remaining) > 0 && !strings.HasPrefix(remaining[0], "-") {
						profileName = remaining[0]
						agyArgs = remaining[1:]
					} else {
						agyArgs = remaining
					}
				} else {
					profileName = first
					agyArgs = remaining[1:]
				}
			} else {
				agyArgs = remaining
			}
		}

		// 1. Start local HTTP proxy and tunnel API requests back to local Mac (bypasses remote IP geo-blocking)
		proxyPort, cleanupProxy, err := startLocalHTTPProxy()
		if err != nil {
			return fmt.Errorf("failed to start local HTTP proxy: %w", err)
		}
		defer cleanupProxy()

		// 2. Resolve profile locally and sync profile credentials to remote
		targetProfile, err := resolveTargetProfile(cmd.Context(), profileName, resolveProfileOpts{
			defaultToAuto: true,
			autoLabel:     "local profile",
			notFoundFmt:   "local profile %q does not exist. Use `agys add %s` to create it first",
		})
		if err != nil {
			return err
		}
		agyArgs = EnsureDefaultModelAndEffort(agyArgs)
		fmt.Fprintf(os.Stderr, "[agys] Syncing local profile %q to %s...\n", targetProfile, server)
		if err := syncProfileToRemote(cmd.Context(), server, targetProfile); err != nil {
			return err
		}

		// 3. Prepare remote execution command with dynamic remote proxy port to support parallel SSH connections
		remotePort := 10800 + (os.Getpid() % 1000)
		remoteCmd := buildRemoteSSHCommand(server, remotePath, targetProfile, remotePort, agyArgs)

		if remotePath != "" {
			fmt.Fprintf(os.Stderr, "[agys] Connecting to %s (%s) over SSH with PTY (API tunnel active)... \n", server, remotePath)
		} else {
			fmt.Fprintf(os.Stderr, "[agys] Connecting to %s over SSH with PTY (API tunnel active)...\n", server)
		}
		if profile.IsInHerdrEnvironment() {
			_ = os.Setenv("AGYS_SSH_SERVER", server)
			_ = profile.ReportHerdrMetadata(cmd.Context(), targetProfile)
			stopWatcher := profile.StartHerdrQuotaWatcher(cmd.Context(), targetProfile)
			defer func() {
				stopWatcher()
				_ = os.Unsetenv("AGYS_SSH_SERVER")
				_ = profile.ClearHerdrMetadata(context.Background())
			}()
		}

		sshExecCmd := exec.CommandContext(cmd.Context(), "ssh", buildSSHExecArgs(server, remotePort, proxyPort, remoteCmd)...)
		sshExecCmd.Stdin = os.Stdin
		sshExecCmd.Stdout = os.Stdout
		sshExecCmd.Stderr = os.Stderr

		sigCtx, stopSignal := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stopSignal()

		if err := sshExecCmd.Start(); err != nil {
			return fmt.Errorf("failed to start SSH connection: %w", err)
		}

		done := make(chan error, 1)
		go func() {
			done <- sshExecCmd.Wait()
		}()

		return waitForSSHProcess(sigCtx, sshExecCmd.Process, done, 2*time.Second)
	},
}

func init() {
	sshCmd.DisableFlagParsing = false
	rootCmd.AddCommand(sshCmd)
}
