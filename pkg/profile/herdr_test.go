package profile

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSyncHerdrIntegration(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", filepath.Join(tempHome, "herdr.sock"))

	profileName := "test-herdr-profile"
	pDir, err := Create(profileName)
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	if err := SyncHerdrIntegration(pDir); err != nil {
		t.Fatalf("SyncHerdrIntegration error: %v", err)
	}

	hookFile := filepath.Join(pDir, ".gemini", "config", "hooks", "herdr-agent-state.sh")
	info, err := os.Stat(hookFile)
	if err != nil {
		t.Fatalf("Expected hookFile to exist: %v", err)
	}
	if info.Mode()&0111 == 0 {
		t.Errorf("Expected hookFile to be executable, got %v", info.Mode())
	}

	hooksJSON := filepath.Join(pDir, ".gemini", "config", "hooks.json")
	data, err := os.ReadFile(hooksJSON)
	if err != nil {
		t.Fatalf("Expected hooks.json to exist: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("Failed to parse hooks.json: %v", err)
	}

	herdrMap, ok := parsed["herdr"].(map[string]interface{})
	if !ok {
		t.Fatalf("Expected 'herdr' key in hooks.json")
	}

	preInv, ok := herdrMap["PreInvocation"].([]interface{})
	if !ok || len(preInv) == 0 {
		t.Fatalf("Expected 'PreInvocation' array in herdr config")
	}

	hookEntry, ok := preInv[0].(map[string]interface{})
	if !ok {
		t.Fatalf("Expected map in PreInvocation[0]")
	}

	cmdStr, ok := hookEntry["command"].(string)
	if !ok || !strings.Contains(cmdStr, "herdr-agent-state.sh") {
		t.Errorf("Expected command to reference herdr-agent-state.sh, got %q", cmdStr)
	}

	// Verify that PostInvocation and Stop are absent (session-only for PTY stability)
	if postInv, exists := herdrMap["PostInvocation"]; exists && postInv != nil {
		t.Errorf("Expected 'PostInvocation' to be absent or nil, got %v", postInv)
	}

	if stopInv, exists := herdrMap["Stop"]; exists && stopInv != nil {
		t.Errorf("Expected 'Stop' to be absent or nil, got %v", stopInv)
	}
}

func TestIsHerdrSyncDisabled(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"1", true},
		{"true", true},
		{"YES", true},
	} {
		t.Setenv(HerdrSyncDisabledEnvVar, tc.val)
		if got := IsHerdrSyncDisabled(); got != tc.want {
			t.Errorf("IsHerdrSyncDisabled() with %q = %v, want %v", tc.val, got, tc.want)
		}
	}
}

func TestSyncHerdrIntegration_DoesNotTouchStatusLineSettings(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", filepath.Join(tempHome, "herdr.sock"))

	pDir := filepath.Join(tempHome, ".agys", "profiles", "no-sl-touch")
	settingsPath := filepath.Join(pDir, ".gemini", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte(`{"model":"gemini-4-hydrogen-high"}` + "\n")
	if err := os.WriteFile(settingsPath, original, 0600); err != nil {
		t.Fatal(err)
	}

	if err := SyncHerdrIntegration(pDir); err != nil {
		t.Fatalf("SyncHerdrIntegration error: %v", err)
	}

	got, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "statusLine") {
		t.Errorf("expected SyncHerdrIntegration not to inject statusLine, got: %s", string(got))
	}
	if string(got) != string(original) {
		t.Errorf("expected settings.json unchanged, got: %s", string(got))
	}
}

func TestReportHerdrMetadata_SessionKeyAndSyncDisabled(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_sesskey_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to listen on unix socket: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 10)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				resp := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"agy","title":"agys: test","tokens":{"profile":"sesskey-prof","model":"gemini-4-hydrogen"}}]}}`
				_, _ = conn.Write([]byte(resp + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)
	t.Setenv(SessionContextKeyEnvVar, "custom-pane-key")

	pDir, err := Create("sesskey-prof")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveSessionContext(pDir, &SessionContextState{
		ConversationTitle: "From AGYS_SESSION_KEY",
		UsedPercentage:    37.0,
		Cost:              0.12,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. AGYS_NO_HERDR_SYNC=1 suppresses direct ReportHerdrMetadataWithModel calls too.
	t.Setenv(HerdrSyncDisabledEnvVar, "1")
	if err := ReportHerdrMetadataWithModel(context.Background(), "sesskey-prof", "gemini-4-hydrogen"); err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel error: %v", err)
	}
	select {
	case msg := <-received:
		t.Fatalf("expected no metadata RPC when AGYS_NO_HERDR_SYNC=1, got: %s", msg)
	case <-time.After(150 * time.Millisecond):
	}

	// 2. When enabled, Herdr reads current pane state from AGYS_SESSION_KEY instead of HERDR_PANE_ID.
	t.Setenv(HerdrSyncDisabledEnvVar, "")
	if err := ReportHerdrMetadataWithModel(context.Background(), "sesskey-prof", "gemini-4-hydrogen", &ModelQuotaDetails{
		Fraction5H: 0.90,
	}); err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel error: %v", err)
	}
	select {
	case msg := <-received:
		if !strings.Contains(msg, `"conversation_title":"From AGYS_SESSION_KEY"`) {
			t.Errorf("expected conversation_title from AGYS_SESSION_KEY, got: %s", msg)
		}
		if !strings.Contains(msg, `"quota_context":"ctx 37%"`) {
			t.Errorf("expected ctx 37%% from AGYS_SESSION_KEY, got: %s", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for metadata RPC")
	}
}

func TestReportHerdrMetadata_MockSocket(t *testing.T) {
	// macOS limits UNIX domain socket paths to 104 chars, use short path
	sockPath := fmt.Sprintf("/tmp/herdr_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				_, _ = conn.Write([]byte(`{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","tokens":{"profile":"my-test-profile"}}]}}` + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") && strings.Contains(reqStr, "my-test-profile") {
					select {
					case received <- reqStr:
					default:
					}
				}
			}
			_ = conn.Close()
		}
	}()

	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	err = ReportHerdrMetadata(context.Background(), "my-test-profile")
	if err != nil {
		t.Fatalf("ReportHerdrMetadata error: %v", err)
	}

	select {
	case payload := <-received:
		if !strings.Contains(payload, "my-test-profile") {
			t.Errorf("Expected payload to contain 'my-test-profile', got: %s", payload)
		}
		if !strings.Contains(payload, "pane.report_metadata") {
			t.Errorf("Expected payload method to be 'pane.report_metadata', got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received on mock socket within timeout")
	}
}

func TestSetTerminalTitle(t *testing.T) {
	// Should not panic on empty or valid profile name
	SetTerminalTitle("")
	SetTerminalTitle("prod-profile")
}

func TestSanitizeTerminalTitle(t *testing.T) {
	// 1. Control character stripping (OSC injection prevention)
	malicious := "agys: \033]0;evil\007malicious\r\ncommand"
	sanitized := sanitizeTerminalTitle(malicious)
	if strings.ContainsAny(sanitized, "\033\007\r\n") {
		t.Errorf("expected control characters stripped, got: %q", sanitized)
	}
	if !strings.Contains(sanitized, "evil") || !strings.Contains(sanitized, "command") {
		t.Errorf("expected content preserved without control chars, got: %q", sanitized)
	}

	// 2. Whitespace collapsing
	spaced := "agys:    hello   world   "
	if got := sanitizeTerminalTitle(spaced); got != "agys: hello world" {
		t.Errorf("expected whitespace collapsed, got: %q", got)
	}

	// 3. Length capping
	veryLong := "agys: " + strings.Repeat("a", 150)
	gotLong := sanitizeTerminalTitle(veryLong)
	if len(gotLong) > 100 {
		t.Errorf("expected length capped at <= 100, got len=%d: %q", len(gotLong), gotLong)
	}
	if !strings.HasSuffix(gotLong, "...") {
		t.Errorf("expected ellipsis suffix, got: %q", gotLong)
	}
}

func TestStartHerdrQuotaWatcher(t *testing.T) {
	// Test when HERDR_ENV is not set
	t.Setenv("HERDR_ENV", "")
	cleanup := StartHerdrQuotaWatcher(context.Background(), "my-test-profile")
	cleanup()

	// Test when HERDR_ENV is set but cancelled immediately
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/nonexistent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	cleanup2 := StartHerdrQuotaWatcher(ctx, "my-test-profile")
	// Second watcher on same profile should not collide or panic (leader election)
	cleanup3 := StartHerdrQuotaWatcher(ctx, "my-test-profile")
	cleanup3()
	cancel()
	cleanup2()
}

func TestHandleHerdrHook(t *testing.T) {
	// 1. HERDR_ENV not set
	t.Setenv("HERDR_ENV", "")
	if err := HandleHerdrHook(context.Background(), "session", nil); err != nil {
		t.Errorf("HandleHerdrHook session error: %v", err)
	}
	if err := HandleHerdrHook(context.Background(), "quota", nil); err != nil {
		t.Errorf("HandleHerdrHook quota error: %v", err)
	}

	// 2. HERDR_ENV set with mock socket
	sockPath := fmt.Sprintf("/tmp/herdr_hook_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte(`{"id":"test","result":"ok"}` + "\n"))
			_ = conn.Close()
		}
	}()

	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	stdin := strings.NewReader(`{"conversationId":"test-conv-123","transcriptPath":"/tmp/test.jsonl"}`)
	if err := HandleHerdrHook(context.Background(), "session", stdin); err != nil {
		t.Errorf("HandleHerdrHook session with stdin error: %v", err)
	}
}

func TestHandleHerdrHookQuotaIgnoresCodexPane(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_hook_codex_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	cleared := make(chan string, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				_, _ = conn.Write([]byte(`{"id":"test","result":{"panes":[{"pane_id":"w1:p1","agent":"codex","title":"codex"}]}}` + "\n"))
			} else if strings.Contains(reqStr, "pane.report_metadata") || strings.Contains(reqStr, "pane.report_agent_session") {
				cleared <- reqStr
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	if err := HandleHerdrHook(context.Background(), "quota", nil); err != nil {
		t.Fatalf("HandleHerdrHook quota error: %v", err)
	}

	select {
	case payload := <-cleared:
		if !strings.Contains(payload, `"pane_id":"w1:p1"`) {
			t.Errorf("expected clear payload to target Codex pane, got: %s", payload)
		}
		if !strings.Contains(payload, `"clear_display_agent":true`) {
			t.Errorf("expected clear payload to remove display_agent, got: %s", payload)
		}
		if !strings.Contains(payload, `"clear_title":true`) {
			t.Errorf("expected clear payload to remove title, got: %s", payload)
		}
		if !strings.Contains(payload, `"profile":null`) {
			t.Errorf("expected clear payload to remove profile token, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("stale Codex pane metadata was not cleared")
	}
}

func TestHandleHerdrHookQuota_IgnoresClaudeTitleWithoutAgent(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_hook_claude_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	cleared := make(chan string, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				// Pane running Claude Code without agent reported by Herdr
				paneJSON := `{"id":"test","result":{"panes":[{"pane_id":"w1:p1","agent":"","title":"Claude Code"}]}}` + "\n"
				_, _ = conn.Write([]byte(paneJSON))
			} else if strings.Contains(reqStr, "pane.report_metadata") {
				cleared <- reqStr
				_, _ = conn.Write([]byte(`{"id":"test","result":"ok"}` + "\n"))
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	_, err = Create("auto-profile-candidate")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	if err := HandleHerdrHook(context.Background(), "quota", nil); err != nil {
		t.Fatalf("HandleHerdrHook quota error: %v", err)
	}

	select {
	case payload := <-cleared:
		// If metadata is cleared, it must be clear payload, NOT setting a profile
		if strings.Contains(payload, `"profile":"auto-profile-candidate"`) {
			t.Errorf("Random profile was improperly assigned to Claude pane: %s", payload)
		}
		if !strings.Contains(payload, `"clear_display_agent":true`) && !strings.Contains(payload, `"clear_title":true`) {
			t.Errorf("Unexpected metadata payload: %s", payload)
		}
	case <-time.After(300 * time.Millisecond):
		// No metadata report call sent is also completely valid (ignored)
	}
}

func TestFormatModelAbbreviation(t *testing.T) {
	tests := []struct {
		model string
		group string
		want  string
	}{
		{"gemini-2.5-pro", "Gemini Models", "gem"},
		{"gemini-2.5-flash", "Gemini Models", "gem"},
		{"gemini-4-hydrogen-xhigh", "Gemini Models", "gem"},
		{"hydrogen", "", "gem"},
		{"gemini-4-neon", "", "gem"},
		{"Orchestrator", "Gemini Models", "orc"},
		{"Orchestrator (Carbon)", "", "orc"},
		{"claude-3-7-sonnet", "Claude and GPT models", "cld"},
		{"claude-opus-4", "Claude and GPT models", "cld"},
		{"gpt-4o", "Claude and GPT models", "gpt"},
		{"o3-mini", "Claude and GPT models", "gpt"},
		{"deepseek-r1", "DeepSeek", "dsk"},
		{"qwen-2.5-coder", "Qwen", "qwn"},
		{"", "Gemini Models", "gem"},
		{"", "Claude and GPT models", "cld"},
		{"auto", "Gemini Models", "gem"},
	}

	for _, tt := range tests {
		got := FormatModelAbbreviation(tt.model, tt.group)
		if got != tt.want {
			t.Errorf("FormatModelAbbreviation(%q, %q) = %q, want %q", tt.model, tt.group, got, tt.want)
		}
	}
}

func TestNormalizeModelName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		// Display names from UI settings
		{"Claude Opus 4.6 (Thinking)", "claude-opus-4-6-thinking"},
		{"Claude Sonnet 4.6 (Thinking)", "claude-sonnet-4-6"},
		{"Claude Sonnet 4 (Thinking)", "claude-sonnet-4"},
		{"Gemini 2.5 Pro", "gemini-2.5-pro"},
		{"Gemini 2.5 Flash", "gemini-2.5-flash"},
		{"Gemini 3.7 Flash", "gemini-3.7-flash"},
		{"Gemini 3.8 Flash", "gemini-3.8-flash"},
		{"Gemini 3.8 Flash (High)", "gemini-3.8-flash"},
		{"Gemini 3.1 Pro (High)", "gemini-3.1-pro"},
		{"Gemini 4 Hydrogen (XHigh)", "gemini-4-hydrogen"},
		{"gemini-4-hydrogen-xhigh", "gemini-4-hydrogen"},
		{"Orchestrator (Neon)", "orchestrator-neon"},
		{"GPT 4o", "gpt-4o"},
		{"GPT-OSS 120B (Medium)", "gpt-oss-120b"},
		// Already API-style IDs
		{"claude-opus-4-6-thinking", "claude-opus-4-6-thinking"},
		{"claude-sonnet-4-6", "claude-sonnet-4-6"},
		{"claude-opus-4", "claude-opus-4"},
		{"gemini-2.5-pro", "gemini-2.5-pro"},
		{"gpt-4o", "gpt-4o"},
		{"deepseek-r1", "deepseek-r1"},
		// Edge cases
		{"", ""},
		{"auto", "auto"},
		{"  Claude Opus 4.6 (Thinking)  ", "claude-opus-4-6-thinking"},
	}

	for _, tt := range tests {
		got := NormalizeModelName(tt.input)
		if got != tt.want {
			t.Errorf("NormalizeModelName(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestReadSettingsModel(t *testing.T) {
	tmpDir := t.TempDir()

	// No settings file
	if got := ReadSettingsModel(tmpDir); got != "" {
		t.Errorf("Expected empty for missing settings.json, got %q", got)
	}

	// Create settings.json with model
	settingsDir := filepath.Join(tmpDir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(settingsDir, 0700)
	settings := `{"model": "Claude Opus 4.6 (Thinking)", "enableTelemetry": false}`
	_ = os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(settings), 0600)

	got := ReadSettingsModel(tmpDir)
	if got != "Claude Opus 4.6 (Thinking)" {
		t.Errorf("Expected 'Claude Opus 4.6 (Thinking)', got %q", got)
	}
}

func TestResolveActiveModel(t *testing.T) {
	t.Setenv("AGYS_DIR", t.TempDir())
	t.Cleanup(func() {
		modelCacheLock.Lock()
		cachedModels = nil
		cachedModelsPath = ""
		modelCacheLock.Unlock()
	})

	tmpDir := t.TempDir()

	// Ensure cache is populated to avoid network query during test
	if err := SaveCachedDiscoveredModels(&DiscoveredModels{
		SchemaVersion: ModelCacheSchemaVersion,
		FetchedAt:     time.Now(),
		LatestFlash:   DefaultGeminiModel,
		LatestPro:     "gemini-3.1-pro",
		AllModels:     []string{DefaultGeminiModel, "gemini-3.1-pro"},
	}); err != nil {
		t.Fatalf("failed to seed model cache: %v", err)
	}

	// 1. Explicit model takes highest priority
	if got := ResolveActiveModel(tmpDir, "claude-opus-4"); got != "claude-opus-4" {
		t.Errorf("Expected explicit model to take priority, got %q", got)
	}

	// 2. .active_model takes priority over settings.json
	_ = os.WriteFile(filepath.Join(tmpDir, ".active_model"), []byte("gemini-2.5-pro"), 0600)
	settingsDir := filepath.Join(tmpDir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(settingsDir, 0700)
	_ = os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(`{"model": "Claude Opus 4.6 (Thinking)"}`), 0600)

	got := ResolveActiveModel(tmpDir, "")
	if got != "gemini-2.5-pro" {
		t.Errorf("Expected .active_model to take priority over settings.json, got %q", got)
	}

	// 3. Fallback to settings.json when no .active_model
	tmpDir2 := t.TempDir()
	settingsDir2 := filepath.Join(tmpDir2, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(settingsDir2, 0700)
	_ = os.WriteFile(filepath.Join(settingsDir2, "settings.json"), []byte(`{"model": "Claude Opus 4.6 (Thinking)"}`), 0600)

	got = ResolveActiveModel(tmpDir2, "")
	if got != "claude-opus-4-6-thinking" {
		t.Errorf("Expected settings.json model, got %q", got)
	}

	// 4. Fallback to default latest Gemini model when empty or literal "gemini"
	tmpDir3 := t.TempDir()
	got = ResolveActiveModel(tmpDir3, "")
	if got != DefaultGeminiModel {
		t.Errorf("Expected default latest Gemini model %q, got %q", DefaultGeminiModel, got)
	}
	_ = os.WriteFile(filepath.Join(tmpDir3, ".active_model"), []byte("gemini"), 0600)
	got = ResolveActiveModel(tmpDir3, "")
	if got != DefaultGeminiModel {
		t.Errorf("Expected literal 'gemini' cache to resolve to %q, got %q", DefaultGeminiModel, got)
	}

	// 5. "latest" and "auto" resolve to latest Gemini model
	got = ResolveActiveModel(tmpDir3, "latest")
	if got != DefaultGeminiModel {
		t.Errorf("Expected %q for 'latest', got %q", DefaultGeminiModel, got)
	}
	got = ResolveActiveModel(tmpDir3, "auto")
	if got != DefaultGeminiModel {
		t.Errorf("Expected %q for 'auto', got %q", DefaultGeminiModel, got)
	}

	// 6. Explicit "latest" overrides existing .active_model
	got = ResolveActiveModel(tmpDir, "latest")
	if got != DefaultGeminiModel {
		t.Errorf("Expected 'latest' to override .active_model %q, got %q", "gemini-2.5-pro", got)
	}

	// 7. Auto-upgrades older Gemini Flash model (e.g. gemini-3.7-flash) to latest Flash model
	tmpDir4 := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmpDir4, ".active_model"), []byte("Gemini 3.7 Flash (High)"), 0600)
	got = ResolveActiveModel(tmpDir4, "")
	if got != DefaultGeminiModel {
		t.Errorf("Expected older Flash model to auto-upgrade to %q, got %q", DefaultGeminiModel, got)
	}
	upgradedData, _ := os.ReadFile(filepath.Join(tmpDir4, ".active_model"))
	if string(upgradedData) != DefaultGeminiModel {
		t.Errorf("Expected .active_model on disk to be upgraded to %q, got %q", DefaultGeminiModel, string(upgradedData))
	}

	// 8. Preserves Gemini 4 Hydrogen (XHigh) from settings.json even if .active_effort holds stale "high"
	tmpDir5 := t.TempDir()
	settingsDir5 := filepath.Join(tmpDir5, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(settingsDir5, 0700)
	_ = os.WriteFile(filepath.Join(settingsDir5, "settings.json"), []byte(`{"model": "Gemini 4 Hydrogen (XHigh)"}`), 0600)
	_ = os.WriteFile(filepath.Join(tmpDir5, ".active_model"), []byte("Gemini 4 Hydrogen (XHigh)\n"), 0600)
	_ = os.WriteFile(filepath.Join(tmpDir5, ".active_effort"), []byte("high\n"), 0600)
	gotModel5, gotEffort5 := ResolveActiveModelAndEffort(tmpDir5, "", "")
	if gotModel5 != "gemini-4-hydrogen" || gotEffort5 != "xhigh" {
		t.Errorf("Expected ('gemini-4-hydrogen', 'xhigh'), got (%q, %q)", gotModel5, gotEffort5)
	}
}

func TestReportHerdrMetadata_Compact2RowTokens(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_compact_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				_, _ = conn.Write([]byte(`{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","tokens":{"profile":"compact-profile"}}]}}` + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	pDir, err := Create("compact-profile")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	// Seed session context (35%, title, cost)
	_ = SaveSessionContext(pDir, &SessionContextState{
		UsedPercentage:    35.0,
		ModelID:           "claude-3-7-sonnet",
		ConversationTitle: "Optimize DB queries",
		Cost:              0.0042,
	})

	err = ReportHerdrMetadataWithModel(context.Background(), "compact-profile", "claude-3-7-sonnet")
	if err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel error: %v", err)
	}

	select {
	case payload := <-received:
		// Line 1: Identity & Profile (without [ ])
		if !strings.Contains(payload, `"display_agent":"compact-profile"`) {
			t.Errorf("Expected display_agent to be 'compact-profile', got: %s", payload)
		}
		// Line 2: Conversation title on sidebar (replaces context window and cost)
		if !strings.Contains(payload, `"conversation_title":"Optimize DB queries"`) {
			t.Errorf("Expected tokens to contain conversation_title, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_model_context":"Optimize DB queries"`) {
			t.Errorf("Expected payload to contain quota_model_context with conversation title, got: %s", payload)
		}
		// Title is 100% conversation title without ctx or quota
		if !strings.Contains(payload, `"title":"agys: Optimize DB queries"`) {
			t.Errorf("Expected title to be 100%% conversation title, got: %s", payload)
		}
		if !strings.Contains(payload, `"conversation_title":"Optimize DB queries"`) {
			t.Errorf("Expected tokens to contain conversation_title, got: %s", payload)
		}
		if !strings.Contains(payload, `"cost":"$0.0042"`) {
			t.Errorf("Expected tokens to contain cost, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received on mock socket within timeout")
	}
}

func TestReportHerdrQuotaOnly_PreservesExistingContext(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_quotaonly_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				// Pane already has a live 42% context token from inline statusline hook
				_, _ = conn.Write([]byte(`{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","title":"agys: quota-profile [cld] Ctx: 42%","tokens":{"profile":"quota-profile","model":"claude-3-7-sonnet","quota_model_context":"42% ctx · claude-3-7-sonnet","quota_context":"ctx 42%"}}]}}` + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	pDir, err := Create("quota-profile")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	// Seed active session context (42% context and conversation title)
	_ = SaveSessionContext(pDir, &SessionContextState{
		UsedPercentage:    42.0,
		ConversationTitle: "Refactor auth middleware",
		ModelID:           "claude-3-7-sonnet",
	})

	// Call ReportHerdrQuotaOnly (simulating 5m background watcher)
	err = ReportHerdrQuotaOnly(context.Background(), "quota-profile", "claude-3-7-sonnet")
	if err != nil {
		t.Fatalf("ReportHerdrQuotaOnly error: %v", err)
	}

	select {
	case payload := <-received:
		// Verify that active session conversation title and 42% context window tokens were strictly preserved
		if !strings.Contains(payload, `"conversation_title":"Refactor auth middleware"`) {
			t.Errorf("Expected ReportHerdrQuotaOnly to preserve conversation_title, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_model_context":"Refactor auth middleware"`) {
			t.Errorf("Expected ReportHerdrQuotaOnly to preserve quota_model_context, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_context":"ctx 42%"`) {
			t.Errorf("Expected payload to preserve 'ctx 42%%' token, got: %s", payload)
		}
		if !strings.Contains(payload, `"title":"agys: Refactor auth middleware"`) {
			t.Errorf("Expected title in payload to be 'agys: Refactor auth middleware', got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received on mock socket within timeout")
	}
}

func TestReportHerdrQuotaOnly_PreservesTitleWhenContextOldOrMissing(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_quotaonly_old_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 2)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				paneJSON := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","title":"agys: idle-profile","tokens":{"profile":"idle-profile","model":"gemini-2.5-pro","conversation_title":"Persistent Session Title","quota_model_context":"Persistent Session Title"}}]}}` + "\n"
				_, _ = conn.Write([]byte(paneJSON))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	pDir, err := Create("idle-profile")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	// 1. Session context state exists but is older than 2 hours (idle terminal)
	_ = SaveSessionContext(pDir, &SessionContextState{
		UsedPercentage:    25.0,
		ConversationTitle: "Persistent Session Title",
		ModelID:           "gemini-2.5-pro",
		UpdatedAt:         time.Now().Add(-3 * time.Hour),
	})

	err = ReportHerdrQuotaOnly(context.Background(), "idle-profile", "gemini-2.5-pro")
	if err != nil {
		t.Fatalf("ReportHerdrQuotaOnly error: %v", err)
	}

	select {
	case payload := <-received:
		if !strings.Contains(payload, `"conversation_title":"Persistent Session Title"`) {
			t.Errorf("Expected conversation_title to be preserved after 2h idle, got: %s", payload)
		}
		if !strings.Contains(payload, `"title":"agys: Persistent Session Title"`) {
			t.Errorf("Expected window title to be preserved after 2h idle, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received within timeout")
	}

	// 2. Session context file is completely missing (nil)
	_ = ResetSessionContext(pDir)

	err = ReportHerdrQuotaOnly(context.Background(), "idle-profile", "gemini-2.5-pro")
	if err != nil {
		t.Fatalf("ReportHerdrQuotaOnly 2 error: %v", err)
	}

	select {
	case payload := <-received:
		if !strings.Contains(payload, `"conversation_title":"Persistent Session Title"`) {
			t.Errorf("Expected conversation_title from target.Tokens to be preserved when context missing, got: %s", payload)
		}
		if !strings.Contains(payload, `"title":"agys: Persistent Session Title"`) {
			t.Errorf("Expected window title from target.Title to be preserved when context missing, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received within timeout")
	}
}

func TestReportHerdrMetadata_ClearsStaleQuotaTiers(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_tier_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
			if strings.Contains(reqStr, "pane.report_metadata") {
				received <- reqStr
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	_, err = Create("tier-profile")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	err = ReportHerdrMetadataWithModel(context.Background(), "tier-profile", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel error: %v", err)
	}

	select {
	case payload := <-received:
		// Ensure warning and danger tokens are explicitly cleared to null in payload so newer Herdr versions delete stale tokens
		if !strings.Contains(payload, `"quota_5h_warning":null`) {
			t.Errorf("Expected payload to explicitly clear 'quota_5h_warning' to null, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_5h_danger":null`) {
			t.Errorf("Expected payload to explicitly clear 'quota_5h_danger' to null, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_week_warning":null`) {
			t.Errorf("Expected payload to explicitly clear 'quota_week_warning' to null, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_week_danger":null`) {
			t.Errorf("Expected payload to explicitly clear 'quota_week_danger' to null, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received on mock socket within timeout")
	}
}

func TestSyncModelToSettings(t *testing.T) {
	tmpDir := t.TempDir()
	cliDir := filepath.Join(tmpDir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(cliDir, 0700)
	sPath := filepath.Join(cliDir, "settings.json")
	_ = os.WriteFile(sPath, []byte(`{"model":"Claude Opus 4.6 (Thinking)","enableTelemetry":false}`), 0600)

	SyncModelToSettings(tmpDir, "gemini-3.7-flash")

	data, err := os.ReadFile(sPath)
	if err != nil {
		t.Fatalf("Failed to read settings.json: %v", err)
	}
	if !strings.Contains(string(data), `"model": "gemini-3.7-flash"`) {
		t.Errorf("Expected model in settings.json to be updated to gemini-3.7-flash, got: %s", string(data))
	}

	// Should not overwrite display format "Gemini 4 Hydrogen (XHigh)" when incoming matches ("gemini-4-hydrogen", "xhigh")
	_ = os.WriteFile(sPath, []byte(`{"model": "Gemini 4 Hydrogen (XHigh)"}`), 0600)
	SyncModelToSettings(tmpDir, "gemini-4-hydrogen-xhigh")
	data2, _ := os.ReadFile(sPath)
	if !strings.Contains(string(data2), `"Gemini 4 Hydrogen (XHigh)"`) {
		t.Errorf("Expected equivalent (XHigh) display name to be preserved, got: %s", string(data2))
	}

	// Should update when effort changes from XHigh to High
	SyncModelToSettings(tmpDir, "gemini-4-hydrogen-high")
	data3, _ := os.ReadFile(sPath)
	if !strings.Contains(string(data3), `"gemini-4-hydrogen-high"`) {
		t.Errorf("Expected settings.json to update when effort changes to high, got: %s", string(data3))
	}
}

func TestResolveProfileFromPane(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_prof_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				_, _ = conn.Write([]byte(`{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w8:p1","terminal_title":"agys: my-active-profile [gem] Ctx: 15%","tokens":{"profile":"my-active-profile"}}]}}` + "\n"))
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	got := resolveProfileFromPane(context.Background(), sockPath, "w8:p1")
	if got != "my-active-profile" {
		t.Errorf("Expected 'my-active-profile', got %q", got)
	}
}

func TestIsAgysAgent(t *testing.T) {
	tests := []struct {
		agent string
		want  bool
	}{
		{"agy", true},
		{"Agy", true},
		{"agys", true},
		{"Agys", true},
		{"antigravity", true},
		{"Antigravity", true},
		{"herdr:antigravity_cli", true},
		{"herdr:agys", true},
		{"herdr:agy", true},
		{"antigravity-cli", true},
		{"claude", false},
		{"codex", false},
		{"droid", false},
		{"opencode", false},
		{"python", false},
		{"node", false},
		{"fish", false},
		{"zsh", false},
		{"bash", false},
		{"", false},
	}

	for _, tt := range tests {
		got := IsAgysAgent(tt.agent)
		if got != tt.want {
			t.Errorf("IsAgysAgent(%q) = %v, want %v", tt.agent, got, tt.want)
		}
	}
}

func TestIsKnownNonAgysAgent(t *testing.T) {
	tests := []struct {
		agent string
		want  bool
	}{
		{"claude", true},
		{"Claude", true},
		{"codex", true},
		{"droid", true},
		{"aider", true},
		{"opencode", true},
		{"copilot", true},
		{"cursor", true},
		{"herdr:claude", true},
		{"herdr:codex", true},
		{"herdr:droid", true},
		{"zsh", false},
		{"bash", false},
		{"fish", false},
		{"sh", false},
		{"python", false},
		{"git", false},
		{"go", false},
		{"agys", false},
		{"agy", false},
		{"antigravity", false},
		{"", false},
	}

	for _, tt := range tests {
		got := IsKnownNonAgysAgent(tt.agent)
		if got != tt.want {
			t.Errorf("IsKnownNonAgysAgent(%q) = %v, want %v", tt.agent, got, tt.want)
		}
	}
}

func TestIsPaneActiveAgys(t *testing.T) {
	tests := []struct {
		agent    string
		title    string
		term     string
		stripped string
		want     bool
	}{
		// Active agys agents
		{"Antigravity", "", "fish", "", true},
		{"agy", "", "", "", true},
		{"agys", "", "", "", true},
		{"herdr:antigravity_cli", "", "zsh", "", true},
		{"zsh", "agys: khoinguyen [gem]", "", "", true},
		{"bash", "agys [khoinguyen] 5H: 100%", "", "", true},
		{"", "agys: khoinguyen [gem]", "", "", true},
		{"", "", "agys [khoinguyen] 5H: 100%", "", true},
		{"", "", "agys: khoinguyen [gem]", "", true},
		{"", "", "", "agys [prod]", true},
		// Non-agys agents & normal processes
		{"claude", "agys: khoinguyen", "agys [khoinguyen]", "", false}, // foreign agent running in dirty pane
		{"codex", "", "", "", false},
		{"droid", "", "fish", "", false},
		{"", "", "python main.py", "", false},
		{"", "", "node server.js", "", false},
		{"", "", "git status", "", false},
		{"", "", "vim README.md", "", false},
		{"", "fish", "fish", "", false},
		{"", "zsh", "zsh", "", false},
		{"", "bash", "bash", "", false},
		{"", "Claude Code", "", "", false},
		{"", "Claude Code v0.2.29", "", "", false},
		{"", "codex", "", "", false},
		{"", "OpenAI Codex", "", "", false},
		{"zsh", "", "Claude Code", "", false},
		{"bash", "", "", "codex", false},
		{"", "", "", "", false},
	}

	for _, tt := range tests {
		got := isPaneActiveAgys(tt.agent, tt.title, tt.term, tt.stripped)
		if got != tt.want {
			t.Errorf("isPaneActiveAgys(%q, %q, %q, %q) = %v, want %v", tt.agent, tt.title, tt.term, tt.stripped, got, tt.want)
		}
	}
}

func TestGetMatchingHerdrPanes_IgnoresOtherAgents(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_match_ignore_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	cleared := make(chan string, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				// Panes:
				// w1:p1 is running Claude (has stale agys token/title from prior session) -> MUST BE IGNORED
				// w1:p2 is running Antigravity -> MUST BE MATCHED
				// w1:p3 is clean shell with no agent and no tokens -> MUST BE IGNORED
				// w1:p4 is running python server (has stale agys token) -> MUST BE IGNORED
				// w1:p5 is running node.js app -> MUST BE IGNORED
				resp := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"claude","title":"agys: test-profile [gem]","tokens":{"profile":"test-profile"}},{"pane_id":"w1:p2","agent":"Antigravity","title":"agys: test-profile [gem]","tokens":{"profile":"test-profile"}},{"pane_id":"w1:p3","agent":"","title":"fish","tokens":{}},{"pane_id":"w1:p4","agent":"","terminal_title":"python app.py","tokens":{"profile":"test-profile"}},{"pane_id":"w1:p5","agent":"","terminal_title":"node server.js","tokens":{"profile":"test-profile"}}]}}`
				_, _ = conn.Write([]byte(resp + "\n"))
			} else if strings.Contains(reqStr, "pane.report_metadata") {
				_, _ = conn.Write([]byte(`{"id":"agys:clear_meta:1","result":"ok"}` + "\n"))
				cleared <- reqStr
			}
			_ = conn.Close()
		}
	}()

	matches := getMatchingHerdrPanes(context.Background(), sockPath, "", "test-profile", "gemini-2.5-pro")
	if len(matches) != 1 {
		t.Fatalf("Expected exactly 1 matched pane (Antigravity), got %d: %+v", len(matches), matches)
	}
	if matches[0].PaneID != "w1:p2" {
		t.Errorf("Expected matched pane to be 'w1:p2', got %q", matches[0].PaneID)
	}

	select {
	case payload := <-cleared:
		if !strings.Contains(payload, `"pane_id":"w1:p1"`) {
			t.Errorf("expected stale Claude metadata clear to target w1:p1, got: %s", payload)
		}
		if !strings.Contains(payload, `"clear_title":true`) {
			t.Errorf("expected stale Claude title to be cleared, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("stale Claude metadata was not cleared")
	}
}

func TestResolveProfileFromPane_IgnoresOtherAgents(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_prof_ignore_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				// Pane w1:p1 has stale title & tokens, but agent is "claude"
				resp := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"claude","terminal_title":"agys: my-active-profile","tokens":{"profile":"my-active-profile"}}]}}`
				_, _ = conn.Write([]byte(resp + "\n"))
			}
			_ = conn.Close()
		}
	}()

	got := resolveProfileFromPane(context.Background(), sockPath, "w1:p1")
	if got != "" {
		t.Errorf("Expected empty profile for pane running claude, got %q", got)
	}
}

func TestClearHerdrMetadata(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_clear_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			_, _ = conn.Write([]byte(`{"id":"agys:clear_meta:1","result":"ok"}` + "\n"))
			if strings.Contains(reqStr, "pane.report_metadata") {
				received <- reqStr
			}
			_ = conn.Close()
		}
	}()

	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	ResetTerminalTitle()

	err = ClearHerdrMetadata(context.Background())
	if err != nil {
		t.Fatalf("ClearHerdrMetadata error: %v", err)
	}

	select {
	case payload := <-received:
		if !strings.Contains(payload, `"clear_display_agent":true`) {
			t.Errorf("Expected display_agent to be cleared, got: %s", payload)
		}
		if !strings.Contains(payload, `"profile":null`) {
			t.Errorf("Expected profile token to be cleared, got: %s", payload)
		}
		if !strings.Contains(payload, `"conversation_title":null`) {
			t.Errorf("Expected conversation_title token to be cleared, got: %s", payload)
		}
		if !strings.Contains(payload, `"cost":null`) {
			t.Errorf("Expected cost token to be cleared, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received on mock socket within timeout")
	}
}

func TestReportHerdrMetadata_DeduplicatesUnchangedRPC(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_dedup_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	var rpcCount int
	var mu sync.Mutex

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				mu.Lock()
				count := rpcCount
				mu.Unlock()
				if count == 0 {
					// First call: initial state without full tokens
					_, _ = conn.Write([]byte(`{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","tokens":{"profile":"dedup-profile"}}]}}` + "\n"))
				} else {
					// Second call: pane already has the tokens that were reported in the first call
					_, _ = conn.Write([]byte(`{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","display_agent":"dedup-profile","title":"agys: dedup-profile","tokens":{"profile":"dedup-profile","model":"gemini-2.5-flash","conversation_title":"","quota_model_context":"","quota_5h_normal":"","quota_5h_warning":"","quota_5h_danger":"","quota_week_normal":"","quota_week_warning":"","quota_week_danger":""}}]}}` + "\n"))
				}
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					mu.Lock()
					rpcCount++
					mu.Unlock()
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	_, err = Create("dedup-profile")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	// First call: should send RPC
	err = ReportHerdrMetadataWithModel(context.Background(), "dedup-profile", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel error: %v", err)
	}

	time.Sleep(50 * time.Millisecond)

	// Second call with same data: must be deduplicated (no second RPC)
	err = ReportHerdrMetadataWithModel(context.Background(), "dedup-profile", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel 2 error: %v", err)
	}

	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	finalCount := rpcCount
	mu.Unlock()

	if finalCount != 1 {
		t.Errorf("Expected exactly 1 RPC sent due to deduplication, got %d", finalCount)
	}
}

func TestReportHerdrMetadata_PreservesExistingQuotaWhenDetailsUnavailable(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_preserve_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 1)

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				// Pane already has existing quota 85% 2h
				_, _ = conn.Write([]byte(`{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","display_agent":"pres-profile","title":"agys: pres-profile","tokens":{"profile":"pres-profile","quota_5h_normal":"85% 2h","quota_week_normal":"92% 3d"}}]}}` + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	pDir, err := Create("pres-profile")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	// Seed session context (40%) so context window changes and triggers an update
	_ = SaveSessionContext(pDir, &SessionContextState{
		UsedPercentage: 40.0,
		ModelID:        "gemini-2.5-flash",
	})

	// Call without preloaded quota details (simulating statusline update before quota API returns)
	err = ReportHerdrMetadataWithModel(context.Background(), "pres-profile", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel error: %v", err)
	}

	select {
	case payload := <-received:
		// Verify that existing quota 85% 2h was NOT erased to ""
		if !strings.Contains(payload, `"quota_5h_normal":"85% 2h"`) {
			t.Errorf("Expected payload to preserve '85%% 2h', got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_week_normal":"92% 3d"`) {
			t.Errorf("Expected payload to preserve '92%% 3d', got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received on mock socket within timeout")
	}
}

func TestSetTerminalTitle_DoesNotEmitRawEscapeSequences(t *testing.T) {
	t.Setenv("HERDR_ENV", "1")

	// Redirect stderr to buffer
	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Failed to create pipe: %v", err)
	}
	os.Stderr = w
	defer func() {
		os.Stderr = oldStderr
	}()

	ResetTerminalTitle()

	// Calling SetTerminalTitle must NOT write raw OSC escape sequences to stderr
	SetTerminalTitle("agys: my-title")
	SetTerminalTitle("agys: my-title")

	w.Close()
	buf := make([]byte, 1024)
	n, _ := r.Read(buf)
	out := string(buf[:n])

	if len(out) != 0 {
		t.Errorf("Expected 0 bytes written to stderr to prevent PTY stream corruption, got: %q", out)
	}
}

func TestGetMatchingHerdrPanes_DoesNotReAddInactiveCurrentPane(t *testing.T) {
	panes := []HerdrRawPane{
		{
			PaneID: "w1:p1",
			Agent:  "codex",
			Title:  "codex",
		},
	}

	matches := getMatchingHerdrPanesFromList(context.Background(), panes, "", "w1:p1", "my-profile", "gemini-2.5-flash")
	if len(matches) != 0 {
		t.Errorf("Expected 0 matches for inactive current pane running codex, got %d: %+v", len(matches), matches)
	}
}

func TestReportHerdrMetadata_InitialSession_NoStaleTitleLeak(t *testing.T) {
	// macOS limits UNIX domain socket paths to 104 chars, use short path
	sockPath := fmt.Sprintf("/tmp/herdr_test_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				// Herdr pane still has stale title and tokens from a previous session
				paneJSON := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","title":"agys: Stale Old Prompt","tokens":{"profile":"fresh-profile","model":"claude-3-7-sonnet","conversation_title":"Stale Old Prompt","quota_model_context":"Stale Old Prompt","quota_context":"ctx 80%","cost":"$1.50"}}]}}` + "\n"
				_, _ = conn.Write([]byte(paneJSON))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	_, err = Create("fresh-profile")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	// No session context is created (fresh initial session before user enters prompt)
	err = ReportHerdrMetadataWithModel(context.Background(), "fresh-profile", "claude-3-7-sonnet")
	if err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel error: %v", err)
	}

	select {
	case payload := <-received:
		// Stale title must NOT leak into the window title
		if strings.Contains(payload, "Stale Old Prompt") {
			t.Errorf("Stale title leaked into metadata payload: %s", payload)
		}
		if !strings.Contains(payload, `"title":"agys: fresh-profile"`) {
			t.Errorf("Expected window title to reset to 'agys: fresh-profile', got: %s", payload)
		}
		if !strings.Contains(payload, `"conversation_title":null`) {
			t.Errorf("Expected conversation_title token to be null, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_model_context":null`) {
			t.Errorf("Expected quota_model_context token to be null, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_context":null`) {
			t.Errorf("Expected quota_context token to be null, got: %s", payload)
		}
		if !strings.Contains(payload, `"cost":null`) {
			t.Errorf("Expected cost token to be null, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received on mock socket within timeout")
	}
}

func TestReportHerdrMetadata_FreshSessionWithEmptyTitle_ResetsStalePaneTitle(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_test_empty_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 5)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				paneJSON := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","title":"agys: Stale Old Prompt","tokens":{"profile":"fresh-profile-2","model":"gemini-3.8-flash","conversation_title":"Stale Old Prompt","quota_model_context":"Stale Old Prompt"}}]}}` + "\n"
				_, _ = conn.Write([]byte(paneJSON))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	pDir, err := Create("fresh-profile-2")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	// Create an active session context for this pane with an explicit empty title (brand new conversation)
	err = SaveSessionContext(pDir, &SessionContextState{
		ConversationID:    "new-conv-12345",
		ConversationTitle: "",
	})
	if err != nil {
		t.Fatalf("SaveSessionContext error: %v", err)
	}

	err = ReportHerdrMetadataWithModel(context.Background(), "fresh-profile-2", "gemini-3.8-flash")
	if err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel error: %v", err)
	}

	select {
	case payload := <-received:
		if strings.Contains(payload, "Stale Old Prompt") {
			t.Errorf("Stale title leaked into metadata payload for fresh session: %s", payload)
		}
		if !strings.Contains(payload, `"title":"agys: fresh-profile-2"`) {
			t.Errorf("Expected window title to reset to 'agys: fresh-profile-2', got: %s", payload)
		}
		if !strings.Contains(payload, `"conversation_title":null`) {
			t.Errorf("Expected conversation_title token to be null, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("No payload received on mock socket within timeout")
	}
}

func TestReportHerdrMetadata_NeverOverwritesOtherAgentsOrPanes(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_isolate_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	updatedPanes := make(chan string, 10)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				// Panes:
				// w1:p1 is current pane (agys with "Fix auth bug")
				// w1:p2 is another agent (Claude Code)
				// w1:p3 is another agys pane with "Build feature Y"
				resp := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","display_agent":"isolate-prof","title":"agys: isolate-prof","tokens":{"profile":"isolate-prof","conversation_title":"Fix auth bug"}},{"pane_id":"w1:p2","agent":"claude","title":"claude code","tokens":{"conversation_title":"Claude task"}},{"pane_id":"w1:p3","agent":"Antigravity","display_agent":"isolate-prof","title":"agys: Build feature Y","tokens":{"profile":"isolate-prof","conversation_title":"Build feature Y"}}]}}`
				_, _ = conn.Write([]byte(resp + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					updatedPanes <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	pDir, err := Create("isolate-prof")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	_ = SaveSessionContext(pDir, &SessionContextState{
		ConversationTitle: "Fix auth bug",
		ModelID:           "gemini-2.5-flash",
	})

	// Call ReportHerdrMetadataWithModel from w1:p1
	err = ReportHerdrMetadataWithModel(context.Background(), "isolate-prof", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("ReportHerdrMetadataWithModel error: %v", err)
	}

	// Verify that ONLY w1:p1 was updated, and NEVER w1:p2 (Claude) or w1:p3 (other agys pane)
	select {
	case payload := <-updatedPanes:
		if !strings.Contains(payload, `"pane_id":"w1:p1"`) {
			t.Errorf("Expected update for w1:p1, got: %s", payload)
		}
		if strings.Contains(payload, `"pane_id":"w1:p2"`) {
			t.Errorf("CRITICAL: Mistakenly updated w1:p2 (Claude agent)! Payload: %s", payload)
		}
		if strings.Contains(payload, `"pane_id":"w1:p3"`) {
			t.Errorf("CRITICAL: Mistakenly updated w1:p3 (other agys pane)! Payload: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("Timeout waiting for metadata update")
	}

	// Ensure no extra RPCs were sent to other panes
	select {
	case unexpected := <-updatedPanes:
		t.Errorf("CRITICAL: Unexpected extra RPC sent to another pane/agent: %s", unexpected)
	default:
		// No extra RPCs, perfect!
	}
}

func TestHandleHerdrHook_InternalExecSuppression(t *testing.T) {
	t.Setenv("AGYS_INTERNAL_EXEC", "1")
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/nonexistent.sock")
	t.Setenv("HERDR_PANE_ID", "w1:p1")

	// Must return nil and not error or attempt socket operations
	err := HandleHerdrHook(context.Background(), "session", strings.NewReader(`{"conversationId":"test"}`))
	if err != nil {
		t.Errorf("expected nil error for internal exec, got %v", err)
	}

	err = HandleHerdrHook(context.Background(), "quota", nil)
	if err != nil {
		t.Errorf("expected nil error for internal exec quota, got %v", err)
	}
}

func TestCleanPromptSummary_InternalPromptsAndSlashCommands(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"[AGYS_INTERNAL_TITLE_GEN] Summarize into 3 to 5 words: fix bug", "(No prompt summary)"},
		{"[AGYS_INTERNAL_COMMIT_CHECK] You are an expert code reviewer", "(No prompt summary)"},
		{"/clear", "(No prompt summary)"},
		{"/changelog", "(No prompt summary)"},
		{"/help", "(No prompt summary)"},
		{"/ask help me deploy the application", "Help me deploy the application"},
		{"<USER_REQUEST>\nfix database deadlock in transaction\n</USER_REQUEST>", "Fix database deadlock in transaction"},
	}

	for _, tc := range tests {
		got := CleanPromptSummary(tc.input)
		if got != tc.expected {
			t.Errorf("cleanPromptSummary(%q) = %q, expected %q", tc.input, got, tc.expected)
		}
	}
}

func TestResolveConversationTitleFromTranscript_LongLinesAndSlashCommands(t *testing.T) {
	tmpDir := t.TempDir()
	transcriptPath := filepath.Join(tmpDir, "transcript.jsonl")

	// Create transcript with:
	// Line 1: /changelog (standalone slash command, should be skipped)
	// Line 2: Giant tool output (> 600KB) which would break bufio.Scanner
	// Line 3: Real user prompt
	giantToolOutput := strings.Repeat("x", 700*1024)
	content := fmt.Sprintf(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"/changelog"}`+"\n"+
		`{"step_index":1,"source":"MODEL","type":"GENERIC","status":"DONE","content":%q}`+"\n"+
		`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nImplement user authentication with JWT\n</USER_REQUEST>"}`+"\n", giantToolOutput)

	if err := os.WriteFile(transcriptPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test transcript: %v", err)
	}

	title := ResolveConversationTitleFromTranscript(transcriptPath)
	expected := "Implement user authentication with JWT"
	if title != expected {
		t.Errorf("expected title %q, got %q", expected, title)
	}
}

func TestReportHerdrQuotaOnly_UpdatesAllPanesOfProfile(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_multi_pane_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	updatedPanes := make(chan string, 10)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				resp := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","display_agent":"multi-prof","title":"agys: Task 1","tokens":{"profile":"multi-prof","model":"gemini-2.5-flash","conversation_title":"Task 1","quota_5h_normal":"100%"}},{"pane_id":"w1:p2","agent":"claude","title":"claude code","tokens":{}},{"pane_id":"w1:p3","agent":"Antigravity","display_agent":"multi-prof","title":"agys: Task 2","tokens":{"profile":"multi-prof","model":"gemini-2.5-flash","conversation_title":"Task 2","quota_5h_normal":"100%"}}]}}`
				_, _ = conn.Write([]byte(resp + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					updatedPanes <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	pDir, err := Create("multi-prof")
	if err != nil {
		t.Fatalf("Create profile error: %v", err)
	}

	// Save cached quota with 95% remaining
	summary := &QuotaSummary{
		Groups: []QuotaGroup{
			{
				DisplayName: "Gemini Models",
				Buckets: []QuotaBucket{
					{
						BucketID:          "gemini-5h",
						Window:            "5h",
						RemainingFraction: 0.95,
					},
					{
						BucketID:          "gemini-weekly",
						Window:            "weekly",
						RemainingFraction: 0.85,
					},
				},
			},
		},
	}
	if err := SaveCachedQuota("multi-prof", summary); err != nil {
		t.Fatalf("SaveCachedQuota error: %v", err)
	}

	_ = SaveSessionContextForPane(pDir, "w1:p1", &SessionContextState{
		ConversationTitle: "Task 1",
		ModelID:           "gemini-2.5-flash",
	})
	_ = SaveSessionContextForPane(pDir, "w1:p3", &SessionContextState{
		ConversationTitle: "Task 2",
		ModelID:           "gemini-2.5-flash",
	})

	// Call ReportHerdrQuotaOnly from w1:p1 (simulating 5m background watcher)
	err = ReportHerdrQuotaOnly(context.Background(), "multi-prof", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("ReportHerdrQuotaOnly error: %v", err)
	}

	receivedPanes := make(map[string]string)
	for i := 0; i < 2; i++ {
		select {
		case payload := <-updatedPanes:
			if strings.Contains(payload, `"pane_id":"w1:p1"`) {
				receivedPanes["w1:p1"] = payload
			} else if strings.Contains(payload, `"pane_id":"w1:p3"`) {
				receivedPanes["w1:p3"] = payload
			} else if strings.Contains(payload, `"pane_id":"w1:p2"`) {
				t.Errorf("CRITICAL: Mistakenly updated w1:p2 (Claude agent)! Payload: %s", payload)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Timeout waiting for metadata updates; received so far: %v", receivedPanes)
		}
	}

	if _, ok := receivedPanes["w1:p1"]; !ok {
		t.Errorf("Expected quota update for w1:p1")
	}
	p3Payload, ok := receivedPanes["w1:p3"]
	if !ok {
		t.Errorf("Expected quota update for w1:p3")
	} else {
		if !strings.Contains(p3Payload, `"quota_5h_normal":"95%"`) {
			t.Errorf("Expected w1:p3 to receive 95%% quota, got: %s", p3Payload)
		}
		if !strings.Contains(p3Payload, `"conversation_title":"Task 2"`) {
			t.Errorf("Expected w1:p3 to preserve its own conversation title 'Task 2', got: %s", p3Payload)
		}
		if !strings.Contains(p3Payload, `"title":"agys: Task 2"`) {
			t.Errorf("Expected w1:p3 to preserve its own title 'agys: Task 2', got: %s", p3Payload)
		}
	}
}

func TestReportHerdrQuotaOnly_ResetsDangerToNormalWithNullClear(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_reset_null_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 2)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				resp := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","display_agent":"reset-prof","title":"agys: reset-prof","tokens":{"profile":"reset-prof","model":"gemini-4-hydrogen","quota_5h_danger":"0% 1m","quota_week_normal":"90% 5d"}}]}}`
				_, _ = conn.Write([]byte(resp + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	profDir, err := Create("reset-prof")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Write stale (>45s, <4h) cached quota with an expired 5H reset boundary (0.0 -> normalized to 100%)
	cached := CachedProfileQuota{
		UpdatedAt: time.Now().Add(-2 * time.Minute),
		Summary: &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{
							BucketID:          "gemini-5h",
							Window:            "5h",
							RemainingFraction: 0.0,
							ResetTime:         time.Now().Add(-1 * time.Minute),
						},
						{
							BucketID:          "gemini-weekly",
							Window:            "weekly",
							RemainingFraction: 0.90,
							ResetTime:         time.Now().Add(5 * 24 * time.Hour),
						},
					},
				},
			},
		},
	}
	rawCache, _ := json.Marshal(cached)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), rawCache, 0600); err != nil {
		t.Fatalf("failed to write quota cache: %v", err)
	}

	if err := ReportHerdrQuotaOnly(context.Background(), "reset-prof", "gemini-4-hydrogen"); err != nil {
		t.Fatalf("ReportHerdrQuotaOnly failed: %v", err)
	}

	select {
	case payload := <-received:
		if !strings.Contains(payload, `"quota_5h_normal":"100%"`) {
			t.Errorf("expected quota_5h_normal=100%%, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_5h_warning":null`) {
			t.Errorf("expected quota_5h_warning:null, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_5h_danger":null`) {
			t.Errorf("expected quota_5h_danger:null to clear stale red badge, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for Herdr metadata update")
	}
}

func TestReportHerdrQuotaOnly_FetchesFreshQuotaWhenCacheStale(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_fresh_fetch_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 2)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				resp := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","display_agent":"fresh-prof","title":"agys: fresh-prof","tokens":{"profile":"fresh-prof","model":"gemini-4-hydrogen","quota_5h_danger":"0%"}}]}}`
				_, _ = conn.Write([]byte(resp + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	profDir, err := Create("fresh-prof")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	tokJSON := fmt.Sprintf(`{"token":{"access_token":"acc-fresh","refresh_token":"ref-fresh","expiry":%q},"unified":true}`, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}
	if err := SaveCachedProjectID("fresh-prof", "proj-fresh"); err != nil {
		t.Fatalf("SaveCachedProjectID failed: %v", err)
	}

	// Seed a stale cache (>45s, <4h) with 0% and NO resetTime (cannot be normalized by time alone)
	staleCached := CachedProfileQuota{
		UpdatedAt: time.Now().Add(-2 * time.Minute),
		Summary: &QuotaSummary{
			Groups: []QuotaGroup{
				{
					DisplayName: "Gemini Models",
					Buckets: []QuotaBucket{
						{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.0},
					},
				},
			},
		},
	}
	rawCache, _ := json.Marshal(staleCached)
	if err := os.WriteFile(filepath.Join(profDir, quotaCacheFilename), rawCache, 0600); err != nil {
		t.Fatalf("failed to write stale quota cache: %v", err)
	}

	apiCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"groups": [
				{
					"displayName": "Gemini Models",
					"buckets": [
						{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 1.0, "resetTime": "2099-01-01T00:00:00Z"},
						{"bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 1.0, "resetTime": "2099-01-07T00:00:00Z"}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	origQuotaURL := retrieveUserQuotaSummaryURL
	retrieveUserQuotaSummaryURL = srv.URL
	t.Cleanup(func() { retrieveUserQuotaSummaryURL = origQuotaURL })

	if err := ReportHerdrQuotaOnly(context.Background(), "fresh-prof", "gemini-4-hydrogen"); err != nil {
		t.Fatalf("ReportHerdrQuotaOnly failed: %v", err)
	}
	if apiCalls != 1 {
		t.Errorf("expected ReportHerdrQuotaOnly to call retrieveUserQuotaSummary once when cache >45s old, got %d", apiCalls)
	}

	select {
	case payload := <-received:
		if !strings.Contains(payload, `"quota_5h_normal":"100%"`) {
			t.Errorf("expected quota_5h_normal=100%% from live API fetch, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_5h_danger":null`) {
			t.Errorf("expected quota_5h_danger:null, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for Herdr metadata update")
	}
}

func TestReportHerdrQuotaOnly_SingleAPIFetchAcrossMultiplePanesOnClockSkew(t *testing.T) {
	sockPath := fmt.Sprintf("/tmp/herdr_single_fetch_%d.sock", time.Now().UnixNano())
	_ = os.Remove(sockPath)
	defer os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("Failed to create mock unix listener: %v", err)
	}
	defer listener.Close()

	received := make(chan string, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			reqStr := string(buf[:n])
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			if strings.Contains(reqStr, "pane.list") {
				resp := `{"id":"agys:panes:1","result":{"panes":[{"pane_id":"w1:p1","agent":"Antigravity","display_agent":"skew-prof","title":"agys: Pane 1","tokens":{"profile":"skew-prof","model":"gemini-4-hydrogen","conversation_title":"Pane 1"}},{"pane_id":"w1:p2","agent":"Antigravity","display_agent":"skew-prof","title":"agys: Pane 2","tokens":{"profile":"skew-prof","model":"claude-opus-5-5","conversation_title":"Pane 2"}}]}}`
				_, _ = conn.Write([]byte(resp + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"id":"agys:metadata:1","result":"ok"}` + "\n"))
				if strings.Contains(reqStr, "pane.report_metadata") {
					received <- reqStr
				}
			}
			_ = conn.Close()
		}
	}()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	profDir, err := Create("skew-prof")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	tokJSON := fmt.Sprintf(`{"token":{"access_token":"acc-skew","refresh_token":"ref-skew","expiry":%q},"unified":true}`, time.Now().Add(1*time.Hour).Format(time.RFC3339))
	if err := WriteTokenToProfile(profDir, tokJSON); err != nil {
		t.Fatalf("WriteTokenToProfile failed: %v", err)
	}
	if err := SaveCachedProjectID("skew-prof", "proj-skew"); err != nil {
		t.Fatalf("SaveCachedProjectID failed: %v", err)
	}

	pastReset := time.Now().Add(-2 * time.Second).UTC().Format(time.RFC3339)
	futureReset := time.Now().Add(3 * time.Hour).UTC().Format(time.RFC3339)

	apiCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"groups": [
				{
					"displayName": "Gemini Models",
					"buckets": [
						{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.40, "resetTime": %q}
					]
				},
				{
					"displayName": "Claude and GPT models",
					"buckets": [
						{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 0.85, "resetTime": %q}
					]
				}
			]
		}`, pastReset, futureReset)
	}))
	defer srv.Close()

	origQuotaURL := retrieveUserQuotaSummaryURL
	retrieveUserQuotaSummaryURL = srv.URL
	t.Cleanup(func() { retrieveUserQuotaSummaryURL = origQuotaURL })

	if err := ReportHerdrQuotaOnly(context.Background(), "skew-prof", ""); err != nil {
		t.Fatalf("ReportHerdrQuotaOnly failed: %v", err)
	}
	if apiCalls != 1 {
		t.Errorf("expected single API fetch across both panes despite past resetTime, got %d", apiCalls)
	}

	got := make(map[string]string)
	for i := 0; i < 2; i++ {
		select {
		case payload := <-received:
			if strings.Contains(payload, `"pane_id":"w1:p1"`) {
				got["w1:p1"] = payload
			} else if strings.Contains(payload, `"pane_id":"w1:p2"`) {
				got["w1:p2"] = payload
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout waiting for pane updates; received so far: %v", got)
		}
	}

	if p1 := got["w1:p1"]; !strings.Contains(p1, `"quota_5h_normal":"40% due"`) || !strings.Contains(p1, `"group":"Gemini Models"`) {
		t.Errorf("expected w1:p1 to receive Gemini Models 40%% quota, got: %s", p1)
	}
	if p2 := got["w1:p2"]; !strings.Contains(p2, `"quota_5h_normal":"85%`) || !strings.Contains(p2, `"group":"Claude and GPT models"`) {
		t.Errorf("expected w1:p2 to receive Claude and GPT models 85%% quota, got: %s", p2)
	}
}

func TestReportHerdrMetadataImmediate_SwitchesProfileAndClearsStaleQuota(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p9")

	alphaDir, err := Create("alpha")
	if err != nil {
		t.Fatal(err)
	}
	betaDir, err := Create("beta")
	if err != nil {
		t.Fatal(err)
	}

	// Seed session context on alpha and verify MigrateSessionContextForPane copies matching convID only.
	if err := SaveSessionContextForPane(alphaDir, "w1:p9", &SessionContextState{
		ConversationID:    "conv-1",
		ConversationTitle: "Keep this title",
		UsedPercentage:    42,
		Cost:              0.25,
	}); err != nil {
		t.Fatal(err)
	}
	MigrateSessionContextForPane(alphaDir, betaDir, "w1:p9", "conv-other")
	if _, ok := GetSessionContextStateForPane(betaDir, "w1:p9"); ok {
		t.Fatalf("expected mismatched convID not to migrate session context")
	}
	MigrateSessionContextForPane(alphaDir, betaDir, "w1:p9", "conv-1")
	migrated, ok := GetSessionContextStateForPane(betaDir, "w1:p9")
	if !ok || migrated.ConversationTitle != "Keep this title" {
		t.Fatalf("expected migrated title in beta, got (%+v, %v)", migrated, ok)
	}

	sockDir, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "h.sock")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	received := make(chan string, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadString('\n')
				if strings.Contains(line, `"method":"pane.list"`) {
					_, _ = c.Write([]byte(`{"id":"1","result":{"panes":[{"pane_id":"w1:p9","agent":"agy","display_agent":"alpha","title":"agys: Keep this title","tokens":{"profile":"alpha","quota_5h_normal":"88% 1h","quota_week_normal":"90% 2d","group":"Gemini Models","quota_context":"ctx 42%","cost":"$0.25"}}]}}` + "\n"))
					return
				}
				received <- line
				_, _ = c.Write([]byte(`{"id":"2","result":{"ok":true}}` + "\n"))
			}(conn)
		}
	}()

	if err := ReportHerdrMetadataImmediate(context.Background(), "beta", "gemini-4-hydrogen"); err != nil {
		t.Fatalf("ReportHerdrMetadataImmediate failed: %v", err)
	}

	select {
	case payload := <-received:
		if !strings.Contains(payload, `"display_agent":"beta"`) || !strings.Contains(payload, `"profile":"beta"`) {
			t.Errorf("expected Herdr display_agent/profile updated to beta, got: %s", payload)
		}
		if !strings.Contains(payload, `"conversation_title":"Keep this title"`) {
			t.Errorf("expected migrated conversation_title preserved, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_5h_normal":null`) || !strings.Contains(payload, `"quota_week_normal":null`) || !strings.Contains(payload, `"group":null`) {
			t.Errorf("expected stale alpha quota/group tokens cleared to null on switch, got: %s", payload)
		}
		if !strings.Contains(payload, `"quota_context":"ctx 42%"`) || !strings.Contains(payload, `"cost":"$0.25"`) {
			t.Errorf("expected migrated context/cost preserved on switch, got: %s", payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for immediate Herdr metadata update")
	}
}
