package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

func TestResolveAndRenderProfileListTable(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_SKIP_KEYCHAIN", "1")

	for _, name := range []string{"alpha", "beta", "gamma"} {
		dir, err := profile.Create(name)
		if err != nil {
			t.Fatalf("Create(%s) failed: %v", name, err)
		}
		var tok profile.OAuthToken
		tok.Token.AccessToken = "access-" + name
		tok.Token.RefreshToken = "refresh-" + name
		tok.Token.Expiry = time.Now().Add(1 * time.Hour)
		raw, _ := json.Marshal(tok)
		if err := profile.WriteTokenToProfile(dir, string(raw)); err != nil {
			t.Fatalf("WriteTokenToProfile(%s) failed: %v", name, err)
		}
	}

	if err := profile.SetCurrent("alpha"); err != nil {
		t.Fatalf("SetCurrent(alpha) failed: %v", err)
	}
	if err := profile.SetDisabled("gamma", true); err != nil {
		t.Fatalf("SetDisabled(gamma) failed: %v", err)
	}

	if err := profile.SaveCachedTier("alpha", &profile.ProfileTierInfo{Label: "Pro Trial"}); err != nil {
		t.Fatalf("SaveCachedTier(alpha) failed: %v", err)
	}
	if err := profile.SaveCachedTier("beta", &profile.ProfileTierInfo{Label: "Free"}); err != nil {
		t.Fatalf("SaveCachedTier(beta) failed: %v", err)
	}
	if err := profile.SaveCachedTier("gamma", &profile.ProfileTierInfo{Label: "Ultra"}); err != nil {
		t.Fatalf("SaveCachedTier(gamma) failed: %v", err)
	}
	if err := profile.SaveCachedEmail("alpha", "alpha@example.com"); err != nil {
		t.Fatalf("SaveCachedEmail(alpha) failed: %v", err)
	}
	if err := profile.SaveCachedEmail("beta", "beta@example.com"); err != nil {
		t.Fatalf("SaveCachedEmail(beta) failed: %v", err)
	}
	if err := profile.SaveCachedEmail("gamma", "gamma@example.com"); err != nil {
		t.Fatalf("SaveCachedEmail(gamma) failed: %v", err)
	}

	profiles, _ := profile.List()
	current, _ := profile.GetCurrent()
	priorities, _ := profile.GetAllPriorities()
	disabledMap, _ := profile.GetAllDisabled()
	duplicates, _ := profile.DetectDuplicateTokens()

	rows := resolveProfileListRows(context.Background(), profiles, current, priorities, disabledMap, duplicates)
	var buf bytes.Buffer
	renderProfileListTable(&buf, rows)
	out := buf.String()

	if strings.Contains(out, "PATH") || strings.Contains(out, tempHome) {
		t.Errorf("expected PATH column and profile path to be omitted, got:\n%s", out)
	}
	for _, want := range []string{"PROFILE", "STATUS", "TIER", "PRIO", "EMAIL", "CONFIG", "active (default)", "active", "disabled", "Pro Trial", "Free", "Ultra"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in list output, got:\n%s", want, out)
		}
	}
}
