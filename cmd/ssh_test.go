package cmd

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

func TestStartLocalHTTPProxy_Connect(t *testing.T) {
	// Create dummy target HTTPS server
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "hello from target server")
	}))
	defer ts.Close()

	// Start local HTTP proxy
	proxyPort, cleanup, err := startLocalHTTPProxy()
	if err != nil {
		t.Fatalf("failed to start local proxy: %v", err)
	}
	defer cleanup()

	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", proxyPort))

	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		},
	}

	resp, err := client.Get(ts.URL)
	if err != nil {
		t.Fatalf("failed to make request through HTTP proxy: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}

	if string(body) != "hello from target server\n" {
		t.Errorf("unexpected body: %q", string(body))
	}
}

func TestSSHCommandModelDefaults(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AGYS_DIR", tempDir)
	_ = profile.SaveCachedDiscoveredModels(&profile.DiscoveredModels{
		FetchedAt:   time.Now(),
		LatestFlash: profile.DefaultGeminiModel,
		LatestPro:   "gemini-3.1-pro",
		AllModels:   []string{profile.DefaultGeminiModel, "gemini-3.1-pro"},
	})

	t.Run("Leaves empty agyArgs untouched when no model specified", func(t *testing.T) {
		var agyArgs []string
		res := EnsureDefaultModelAndEffort(agyArgs)
		if len(res) != 0 {
			t.Fatalf("expected empty args, got %v", res)
		}
	})

	t.Run("Custom model preserved for ssh args", func(t *testing.T) {
		agyArgs := []string{"--model", "gemini-2.5-pro"}
		res := EnsureDefaultModelAndEffort(agyArgs)
		if len(res) != 2 || res[1] != "gemini-2.5-pro" {
			t.Errorf("expected custom model to be preserved, got %v", res)
		}
	})

	t.Run("Variant suffixed gemini-4-hydrogen-xhigh preserved without conflicting effort", func(t *testing.T) {
		agyArgs := []string{"--model", "gemini-4-hydrogen-xhigh"}
		res := EnsureDefaultModelAndEffort(agyArgs)
		if len(res) != 2 || res[0] != "--model" || res[1] != "gemini-4-hydrogen-xhigh" {
			t.Errorf("expected variant model without --effort conflict, got %v", res)
		}
	})
}

func TestBuildProfileSyncTar(t *testing.T) {
	profileDir := t.TempDir()
	geminiDir := filepath.Join(profileDir, ".gemini")
	cliDir := filepath.Join(geminiDir, "antigravity-cli")
	agDir := filepath.Join(geminiDir, "antigravity")
	if err := os.MkdirAll(cliDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agDir, 0700); err != nil {
		t.Fatal(err)
	}

	mustWrite := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(filepath.Join(cliDir, "antigravity-oauth-token-unified"), "tok-unified")
	mustWrite(filepath.Join(cliDir, "antigravity_state.pbtxt"), "cli-state")
	mustWrite(filepath.Join(cliDir, "installation_id"), "inst-123\n")
	mustWrite(filepath.Join(cliDir, "antigravity-oauth-token"), "") // empty should be skipped
	mustWrite(filepath.Join(cliDir, "settings.json"), `{"theme":"dark"}`)
	mustWrite(filepath.Join(geminiDir, "jetski_state.pbtxt"), "root-state")
	mustWrite(filepath.Join(agDir, "installation_id"), "ag-inst-456\n")
	mustWrite(filepath.Join(geminiDir, "antigravity-unified-session"), "")

	tmpSettings := "settings.json.agys_tmp_42"
	data, count, hasUnified, err := buildProfileSyncTar(profileDir, tmpSettings)
	if err != nil {
		t.Fatalf("buildProfileSyncTar failed: %v", err)
	}
	if count != 6 {
		t.Fatalf("expected 6 non-empty files in tar, got %d", count)
	}
	if !hasUnified {
		t.Fatalf("expected unified session marker to be detected")
	}

	tr := tar.NewReader(bytes.NewReader(data))
	got := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reading tar failed: %v", err)
		}
		if hdr.Mode != 0600 {
			t.Errorf("expected mode 0600 for %s, got %o", hdr.Name, hdr.Mode)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("reading tar entry %s failed: %v", hdr.Name, err)
		}
		got[hdr.Name] = string(body)
	}

	if got[".gemini/antigravity-cli/antigravity-oauth-token-unified"] != "tok-unified" {
		t.Errorf("missing unified token, got %v", got)
	}
	if got[".gemini/antigravity-cli/antigravity_state.pbtxt"] != "cli-state" {
		t.Errorf("missing cli antigravity_state.pbtxt, got %v", got)
	}
	if got[".gemini/antigravity-cli/installation_id"] != "inst-123\n" {
		t.Errorf("missing installation_id, got %v", got)
	}
	if got[".gemini/jetski_state.pbtxt"] != "root-state" {
		t.Errorf("missing root jetski_state.pbtxt, got %v", got)
	}
	if got[".gemini/antigravity/installation_id"] != "ag-inst-456\n" {
		t.Errorf("missing antigravity installation_id, got %v", got)
	}
	if got[".gemini/antigravity-cli/"+tmpSettings] != `{"theme":"dark"}` {
		t.Errorf("expected staged settings.json, got %v", got)
	}
	if _, exists := got[".gemini/antigravity-cli/antigravity-oauth-token"]; exists {
		t.Errorf("empty token file should not be archived")
	}
}

func TestBuildRemoteSyncCommand_PreservesExistingSettings(t *testing.T) {
	profileDir := t.TempDir()
	cliDir := filepath.Join(profileDir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(cliDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "antigravity-oauth-token-unified"), []byte("tok-new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "settings.json"), []byte(`{"from":"local"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, ".gemini", "antigravity-unified-session"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	tmpSettings := "settings.json.agys_tmp_99"
	tarBytes, count, hasUnified, err := buildProfileSyncTar(profileDir, tmpSettings)
	if err != nil {
		t.Fatal(err)
	}

	fakeHome := t.TempDir()
	remoteCmd := buildRemoteSyncCommand("work", count > 0, tmpSettings, hasUnified)

	runSync := func() {
		t.Helper()
		cmd := exec.Command("sh", "-c", remoteCmd)
		cmd.Env = append(os.Environ(), "HOME="+fakeHome)
		cmd.Stdin = bytes.NewReader(tarBytes)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sync command failed: %v\n%s", err, string(out))
		}
	}

	// First sync should install settings.json and unified markers.
	runSync()
	remoteCliDir := filepath.Join(fakeHome, ".agys", "profiles", "work", ".gemini", "antigravity-cli")
	if b, err := os.ReadFile(filepath.Join(remoteCliDir, "settings.json")); err != nil || string(b) != `{"from":"local"}` {
		t.Fatalf("expected local settings.json installed on first sync, got %q (err=%v)", string(b), err)
	}
	if _, err := os.Stat(filepath.Join(remoteCliDir, tmpSettings)); !os.IsNotExist(err) {
		t.Fatalf("expected staged settings temp file to be cleaned up")
	}
	if _, err := os.Stat(filepath.Join(fakeHome, ".agys", "profiles", "work", ".gemini", "antigravity-unified-session")); err != nil {
		t.Fatalf("expected unified session marker to be created: %v", err)
	}
	if info, err := os.Stat(filepath.Join(remoteCliDir, "antigravity-oauth-token-unified")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("expected token mode 0600, err=%v", err)
	}

	// Second sync should preserve existing remote settings.json while removing temp file.
	if err := os.WriteFile(filepath.Join(remoteCliDir, "settings.json"), []byte(`{"from":"remote"}`), 0600); err != nil {
		t.Fatal(err)
	}
	runSync()
	if b, err := os.ReadFile(filepath.Join(remoteCliDir, "settings.json")); err != nil || string(b) != `{"from":"remote"}` {
		t.Fatalf("expected remote settings.json preserved on second sync, got %q (err=%v)", string(b), err)
	}
	if _, err := os.Stat(filepath.Join(remoteCliDir, tmpSettings)); !os.IsNotExist(err) {
		t.Fatalf("expected staged settings temp file to be removed when remote settings exist")
	}

	// Corrupt tar stream must fail non-zero rather than being masked by chmod || true.
	failCmd := exec.Command("sh", "-c", remoteCmd)
	failCmd.Env = append(os.Environ(), "HOME="+fakeHome)
	failCmd.Stdin = bytes.NewBufferString("not-a-valid-tar-archive")
	if err := failCmd.Run(); err == nil {
		t.Fatalf("expected sync command to fail when tar extraction fails")
	}
}

func TestBuildRemoteSSHCommand_NoRemoteAgysInstallAndInlineSandbox(t *testing.T) {
	remoteCmd := buildRemoteSSHCommand("user@host", "/srv/app", "work", 10842, []string{"--model", "gemini-2.5-pro"})

	if strings.Contains(remoteCmd, "quaywin/agys/main/install.sh") || strings.Contains(remoteCmd, "Auto-installing agys") {
		t.Fatalf("remote command must not auto-install agys: %s", remoteCmd)
	}

	for _, want := range []string{
		`exec agys run work -- --model gemini-2.5-pro`,
		`HOME="$AGYS_PROFILE_DIR"`,
		`GEMINI_DIR="$AGYS_PROFILE_DIR/.gemini"`,
		`GEMINI_CLI_DIR="$AGYS_PROFILE_DIR/.gemini/antigravity-cli"`,
		`ANTIGRAVITY_DIR="$AGYS_PROFILE_DIR/.gemini/antigravity-cli"`,
		`AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true`,
		`unset SSH_CLIENT SSH_CONNECTION SSH_TTY`,
		`TERM_PROGRAM="${TERM_PROGRAM:-agys}"`,
		`exec agy --model gemini-2.5-pro`,
	} {
		if !strings.Contains(remoteCmd, want) {
			t.Errorf("expected remote command to contain %q\ncommand: %s", want, remoteCmd)
		}
	}

	t.Run("Executes agy directly with full inline sandbox and special characters", func(t *testing.T) {
		for _, sysDir := range []string{"/usr/local/bin", "/opt/homebrew/bin"} {
			if _, err := os.Stat(filepath.Join(sysDir, "agys")); err == nil {
				t.Skipf("skipping agy-only fallback execution test because system agys exists in %s", sysDir)
			}
		}

		fakeHome := t.TempDir()
		fakeBin := filepath.Join(fakeHome, ".local", "bin")
		if err := os.MkdirAll(fakeBin, 0755); err != nil {
			t.Fatal(err)
		}
		fakeAgy := filepath.Join(fakeBin, "agy")
		script := "#!/bin/sh\n" +
			"printf 'AGYS_PROFILE=%s\\nAGYS_REAL_HOME=%s\\nHOME=%s\\nUSERPROFILE=%s\\nGEMINI_DIR=%s\\nGEMINI_CLI_DIR=%s\\nANTIGRAVITY_DIR=%s\\nXDG_CONFIG_HOME=%s\\nXDG_DATA_HOME=%s\\nXDG_CACHE_HOME=%s\\nAGY_CLI_FORCE_FILE_TOKEN_STORAGE=%s\\nGOPATH=%s\\nCARGO_HOME=%s\\nRUSTUP_HOME=%s\\nNPM_CONFIG_CACHE=%s\\nGIT_CONFIG_GLOBAL=%s\\nTERM_PROGRAM=%s\\nSSH_CLIENT=%s\\nSSH_CONNECTION=%s\\nSSH_TTY=%s\\nPWD=%s\\nARGS=%s\\n' " +
			"\"$AGYS_PROFILE\" \"$AGYS_REAL_HOME\" \"$HOME\" \"$USERPROFILE\" \"$GEMINI_DIR\" \"$GEMINI_CLI_DIR\" \"$ANTIGRAVITY_DIR\" \"$XDG_CONFIG_HOME\" \"$XDG_DATA_HOME\" \"$XDG_CACHE_HOME\" \"$AGY_CLI_FORCE_FILE_TOKEN_STORAGE\" \"$GOPATH\" \"$CARGO_HOME\" \"$RUSTUP_HOME\" \"$NPM_CONFIG_CACHE\" \"${GIT_CONFIG_GLOBAL:-}\" \"$TERM_PROGRAM\" \"${SSH_CLIENT:-}\" \"${SSH_CONNECTION:-}\" \"${SSH_TTY:-}\" \"$(pwd)\" \"$*\"\n"
		if err := os.WriteFile(fakeAgy, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fakeHome, ".gitconfig"), []byte("[user]\n\tname = test\n"), 0644); err != nil {
			t.Fatal(err)
		}

		profileName := "my work's"
		workDir := filepath.Join(t.TempDir(), "app dir's")
		if err := os.MkdirAll(workDir, 0755); err != nil {
			t.Fatal(err)
		}

		execCmdStr := buildRemoteSSHCommand("user@host", workDir, profileName, 10842, []string{"--model", "gemini-2.5-pro"})
		cmd := exec.Command("sh", "-c", execCmdStr)
		cmd.Env = []string{
			"HOME=" + fakeHome,
			"PATH=/usr/bin:/bin",
			"SSH_CLIENT=1.2.3.4 22 22",
			"SSH_CONNECTION=1.2.3.4 22 5.6.7.8 22",
			"SSH_TTY=/dev/pts/0",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("remote command failed: %v\n%s", err, string(out))
		}

		got := string(out)
		expectedProfileDir := filepath.Join(fakeHome, ".agys", "profiles", profileName)
		for _, want := range []string{
			"AGYS_PROFILE=" + profileName,
			"AGYS_REAL_HOME=" + fakeHome,
			"HOME=" + expectedProfileDir,
			"USERPROFILE=" + expectedProfileDir,
			"GEMINI_DIR=" + filepath.Join(expectedProfileDir, ".gemini"),
			"GEMINI_CLI_DIR=" + filepath.Join(expectedProfileDir, ".gemini", "antigravity-cli"),
			"ANTIGRAVITY_DIR=" + filepath.Join(expectedProfileDir, ".gemini", "antigravity-cli"),
			"XDG_CONFIG_HOME=" + filepath.Join(expectedProfileDir, ".config"),
			"XDG_DATA_HOME=" + filepath.Join(expectedProfileDir, ".local", "share"),
			"XDG_CACHE_HOME=" + filepath.Join(fakeHome, ".cache"),
			"AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true",
			"GOPATH=" + filepath.Join(fakeHome, "go"),
			"CARGO_HOME=" + filepath.Join(fakeHome, ".cargo"),
			"RUSTUP_HOME=" + filepath.Join(fakeHome, ".rustup"),
			"NPM_CONFIG_CACHE=" + filepath.Join(fakeHome, ".npm"),
			"GIT_CONFIG_GLOBAL=" + filepath.Join(fakeHome, ".gitconfig"),
			"TERM_PROGRAM=agys",
			"SSH_CLIENT=\n",
			"SSH_CONNECTION=\n",
			"SSH_TTY=\n",
			"PWD=" + workDir,
			"ARGS=--model gemini-2.5-pro",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("expected output to contain %q\noutput:\n%s", want, got)
			}
		}
	})

	t.Run("Reuses remote agys when already installed", func(t *testing.T) {
		fakeHome := t.TempDir()
		fakeBin := filepath.Join(fakeHome, ".local", "bin")
		if err := os.MkdirAll(fakeBin, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fakeBin, "agy"), []byte("#!/bin/sh\necho DIRECT_AGY\n"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fakeBin, "agys"), []byte("#!/bin/sh\nprintf 'REMOTE_AGYS:%s\\n' \"$*\"\n"), 0755); err != nil {
			t.Fatal(err)
		}
		workDir := t.TempDir()

		execCmdStr := buildRemoteSSHCommand("user@host", workDir, "work", 10842, []string{"--model", "gemini-2.5-pro"})
		cmd := exec.Command("sh", "-c", execCmdStr)
		cmd.Env = []string{
			"HOME=" + fakeHome,
			"PATH=/usr/bin:/bin",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("remote command failed: %v\n%s", err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != "REMOTE_AGYS:run work -- --model gemini-2.5-pro" {
			t.Fatalf("expected remote agys to be reused, got %q", got)
		}
	})
}

func TestBuildSSHExecArgs(t *testing.T) {
	args := buildSSHExecArgs("user@host", 10842, 54321, "sh -c 'exec agy'")
	want := []string{
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"-o", "ExitOnForwardFailure=yes",
		"-R", "10842:127.0.0.1:54321",
		"-t", "user@host", "sh -c 'exec agy'",
	}
	if len(args) != len(want) {
		t.Fatalf("len(args) = %d, want %d: %v", len(args), len(want), args)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Errorf("args[%d] = %q, want %q", i, args[i], want[i])
		}
	}
}

func TestWaitForSSHProcess(t *testing.T) {
	t.Run("Returns normal exit promptly", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", "exit 0")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()

		if err := waitForSSHProcess(context.Background(), cmd.Process, done, 2*time.Second); err != nil {
			t.Fatalf("expected nil error on normal exit, got %v", err)
		}
	})

	t.Run("Escalates to SIGKILL when process ignores SIGTERM", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", "trap '' TERM; echo ready; exec sleep 30")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// Wait until trap '' TERM is actually installed before sending SIGTERM.
		if _, err := bufio.NewReader(stdout).ReadString('\n'); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("failed waiting for ready marker: %v", err)
		}

		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		start := time.Now()
		waitErr := waitForSSHProcess(ctx, cmd.Process, done, 150*time.Millisecond)
		elapsed := time.Since(start)
		if waitErr == nil {
			t.Fatalf("expected non-nil error after SIGKILL")
		}
		if !strings.Contains(waitErr.Error(), "killed") {
			t.Fatalf("expected process to be terminated by SIGKILL, got %v", waitErr)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("expected prompt termination via SIGKILL, took %v", elapsed)
		}
	})
}
