package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseProfileSwitchPrompt(t *testing.T) {
	tests := []struct {
		prompt  string
		action  string
		target  string
		matched bool
	}{
		{"/profile", "list", "", true},
		{"  /profile  ", "list", "", true},
		{"/profile work", "switch", "work", true},
		{"/profile\twork-2", "switch", "work-2", true},
		{"/profile-work", "switch", "work", true},
		{"/profile-work-2", "switch", "work-2", true},
		{"/profile-personal_alt", "switch", "personal_alt", true},
		{"/profile work extra", "", "", false},
		{"/profile-work extra", "", "", false},
		{"/profile-work\nsecond line", "", "", false},
		{"please run /profile-work", "", "", false},
		{"/profile-", "", "", false},
		{"/profile ../etc", "", "", false},
		{"/profile-../etc", "", "", false},
		{"/model", "", "", false},
		{"hello", "", "", false},
		{"", "", "", false},
	}

	for _, tc := range tests {
		action, target, matched := ParseProfileSwitchPrompt(tc.prompt)
		if matched != tc.matched || action != tc.action || target != tc.target {
			t.Errorf("ParseProfileSwitchPrompt(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.prompt, action, target, matched, tc.action, tc.target, tc.matched)
		}
	}
}

func TestSwitchRequestRoundTrip(t *testing.T) {
	tempDir := t.TempDir()
	path := filepath.Join(tempDir, "switch.json")

	// Missing file returns nil, nil
	req, err := ReadSwitchRequest(path)
	if err != nil || req != nil {
		t.Fatalf("expected (nil, nil) for missing file, got (%+v, %v)", req, err)
	}

	if err := WriteSwitchRequest(path, "work", "conv-123"); err != nil {
		t.Fatalf("WriteSwitchRequest failed: %v", err)
	}

	req, err = ReadSwitchRequest(path)
	if err != nil {
		t.Fatalf("ReadSwitchRequest failed: %v", err)
	}
	if req == nil || req.TargetProfile != "work" || req.SessionID != "conv-123" {
		t.Fatalf("unexpected SwitchRequest: %+v", req)
	}
}

func TestHandleProfileSwitchHook(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")
	t.Setenv("AGYS_INTERNAL_EXEC", "")
	t.Setenv(SwitchPluginDisabledEnvVar, "")

	for _, name := range []string{"alpha", "beta", "gamma", "unauth"} {
		dir, err := Create(name)
		if err != nil {
			t.Fatalf("Create(%s) failed: %v", name, err)
		}
		if name != "unauth" {
			if err := WriteTokenToProfile(dir, `{"token":{"access_token":"tok-`+name+`"}}`); err != nil {
				t.Fatalf("WriteTokenToProfile(%s) failed: %v", name, err)
			}
		}
	}
	if err := SetDisabled("gamma", true); err != nil {
		t.Fatalf("SetDisabled(gamma, true) failed: %v", err)
	}

	t.Setenv("AGYS_PROFILE", "alpha")
	switchFile := filepath.Join(tempHome, "switch.json")
	t.Setenv(SwitchFileEnvVar, switchFile)

	callHook := func(payload map[string]string) string {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := HandleProfileSwitchHook(context.Background(), bytes.NewReader(b), &out); err != nil {
			t.Fatalf("HandleProfileSwitchHook error: %v", err)
		}
		return out.String()
	}

	// 1. Non-matching prompt emits empty stdout (portable hooks 1.1.0 no-opinion)
	if got := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "hello world"}); got != "" {
		t.Errorf("expected empty stdout for normal prompt, got %q", got)
	}

	// 2. /profile lists enabled profiles with current marker
	listOut := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "/profile"})
	if !strings.Contains(listOut, `"decision":"deny"`) || !strings.Contains(listOut, "alpha (current)") || !strings.Contains(listOut, "beta") || strings.Contains(listOut, "gamma") {
		t.Errorf("unexpected /profile output: %s", listOut)
	}

	// 3. Same profile denied without writing switchFile
	sameOut := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "/profile-alpha"})
	if !strings.Contains(sameOut, "already on profile") {
		t.Errorf("expected already on profile error, got: %s", sameOut)
	}
	if req, _ := ReadSwitchRequest(switchFile); req != nil {
		t.Errorf("expected no switch request for same profile, got %+v", req)
	}

	// 4. Disabled profile denied without writing switchFile
	disOut := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "/profile gamma"})
	if !strings.Contains(disOut, "disabled") {
		t.Errorf("expected disabled error, got: %s", disOut)
	}
	if req, _ := ReadSwitchRequest(switchFile); req != nil {
		t.Errorf("expected no switch request for disabled profile, got %+v", req)
	}

	// 5. Missing profile denied without writing switchFile
	missOut := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "/profile-nope"})
	if !strings.Contains(missOut, "does not exist") {
		t.Errorf("expected does not exist error, got: %s", missOut)
	}

	// 5b. Unauthenticated profile denied without writing switchFile
	unauthOut := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "/profile-unauth"})
	if !strings.Contains(unauthOut, "not logged in") {
		t.Errorf("expected not logged in error, got: %s", unauthOut)
	}
	if req, _ := ReadSwitchRequest(switchFile); req != nil {
		t.Errorf("expected no switch request for unauthenticated profile, got %+v", req)
	}

	// 6. Valid /profile-beta writes SwitchRequest with session_id and denies prompt
	okOut := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "sess-xyz", "prompt": "/profile-beta"})
	if !strings.Contains(okOut, `"decision":"deny"`) || !strings.Contains(okOut, "Switching profile") {
		t.Errorf("unexpected valid switch output: %s", okOut)
	}
	req, err := ReadSwitchRequest(switchFile)
	if err != nil || req == nil || req.TargetProfile != "beta" || req.SessionID != "sess-xyz" {
		t.Fatalf("expected SwitchRequest(beta, sess-xyz), got (%+v, %v)", req, err)
	}

	// 7. Outside agys run session (empty AGYS_SWITCH_FILE): normal prompt is empty stdout, /profile-* is denied safely
	t.Setenv(SwitchFileEnvVar, "")
	if got := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "hello world"}); got != "" {
		t.Errorf("expected empty stdout for normal prompt without switch file, got %q", got)
	}
	noSessionOut := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "/profile-beta"})
	if !strings.Contains(noSessionOut, `"decision":"deny"`) || !strings.Contains(noSessionOut, "active agys run CLI session") {
		t.Errorf("expected safe deny outside agys run session, got: %s", noSessionOut)
	}
	t.Setenv(SwitchFileEnvVar, switchFile)

	// 8. AGYS_INTERNAL_EXEC=1 emits empty stdout
	t.Setenv("AGYS_INTERNAL_EXEC", "1")
	if got := callHook(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "s1", "prompt": "/profile-beta"}); got != "" {
		t.Errorf("expected empty stdout when AGYS_INTERNAL_EXEC=1, got %q", got)
	}
}
