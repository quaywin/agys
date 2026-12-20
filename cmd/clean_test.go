package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quaywin/agys/pkg/profile"
)

func TestFormatCleanBreakdown(t *testing.T) {
	got := formatCleanBreakdown(1024*1024, 2*1024*1024, 0, 3, 2, 1, 0)
	want := "cache 1.0 MB, toolchains 2.0 MB, 3 temp, 2 stale sessions, 1 stale binaries"
	if got != want {
		t.Fatalf("formatCleanBreakdown() = %q, want %q", got, want)
	}

	if empty := formatCleanBreakdown(0, 0, 0, 0, 0, 0, 0); empty != "-" {
		t.Fatalf("expected '-', got %q", empty)
	}
}

func resetCleanFlags(t *testing.T) {
	t.Helper()
	cleanDryRun = false
	cleanIncludeToolchains = false
	cleanIncludeHistory = false
	cleanYes = false
	t.Cleanup(func() {
		cleanDryRun = false
		cleanIncludeToolchains = false
		cleanIncludeHistory = false
		cleanYes = false
	})
}

func TestRunCleanWithIO_DryRunAndUnknownProfile(t *testing.T) {
	resetCleanFlags(t)
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profDir, err := profile.Create("demo")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	cacheFile := filepath.Join(profDir, ".cache", "data")
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cacheFile, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}

	cleanDryRun = true
	var out bytes.Buffer
	if err := runCleanWithIO([]string{"demo"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if !strings.Contains(out.String(), "Dry Run") {
		t.Errorf("expected Dry Run banner, got: %s", out.String())
	}
	if _, err := os.Stat(cacheFile); err != nil {
		t.Fatalf("expected cache file to remain on dry-run: %v", err)
	}

	if err := runCleanWithIO([]string{"missing-prof"}, strings.NewReader(""), &out); err == nil {
		t.Fatal("expected error for unknown profile")
	}
}

func TestRunCleanWithIO_HistoryConfirmation(t *testing.T) {
	resetCleanFlags(t)
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profDir, err := profile.Create("hist")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	convDir := filepath.Join(profDir, ".gemini", "antigravity-cli", "conversations")
	convFile := filepath.Join(convDir, "c1.db")
	if err := os.MkdirAll(convDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(convFile, []byte("conversation"), 0600); err != nil {
		t.Fatal(err)
	}

	cleanIncludeHistory = true

	// 1. Declining prompt (or EOF) aborts without deleting history.
	var out bytes.Buffer
	if err := runCleanWithIO([]string{"hist"}, strings.NewReader("n\n"), &out); err != nil {
		t.Fatalf("runCleanWithIO abort error: %v", err)
	}
	if !strings.Contains(out.String(), "Aborted.") {
		t.Errorf("expected Aborted output, got: %s", out.String())
	}
	if _, err := os.Stat(convFile); err != nil {
		t.Fatalf("history file must be kept when aborted: %v", err)
	}

	// 2. Confirming with "y" proceeds and removes history.
	out.Reset()
	if err := runCleanWithIO([]string{"hist"}, strings.NewReader("y\n"), &out); err != nil {
		t.Fatalf("runCleanWithIO confirm error: %v", err)
	}
	if _, err := os.Stat(convDir); !os.IsNotExist(err) {
		t.Fatalf("expected history dir to be removed after confirming, err=%v", err)
	}

	// 3. --yes skips prompt and deletes history directly.
	if err := os.MkdirAll(convDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(convFile, []byte("again"), 0600); err != nil {
		t.Fatal(err)
	}
	cleanYes = true
	out.Reset()
	if err := runCleanWithIO([]string{"hist"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("runCleanWithIO --yes error: %v", err)
	}
	if strings.Contains(out.String(), "Continue?") {
		t.Errorf("expected --yes to skip confirmation prompt, got: %s", out.String())
	}
	if _, err := os.Stat(convDir); !os.IsNotExist(err) {
		t.Fatalf("expected history dir to be removed with --yes, err=%v", err)
	}
}
