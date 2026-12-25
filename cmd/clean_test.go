package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

func TestFormatCleanBreakdown(t *testing.T) {
	got := formatCleanBreakdown(1024*1024, 2*1024*1024, 512*1024, 0, 3, 2, 1, 0)
	want := "cache 1.0 MB, toolchains 2.0 MB, scratch 512.0 KB, 3 temp, 2 stale sessions, 1 stale binaries"
	if got != want {
		t.Fatalf("formatCleanBreakdown() = %q, want %q", got, want)
	}

	if empty := formatCleanBreakdown(0, 0, 0, 0, 0, 0, 0, 0); empty != "-" {
		t.Fatalf("expected '-', got %q", empty)
	}
}

func resetCleanFlags(t *testing.T) {
	t.Helper()
	cleanDryRun = false
	cleanIncludeToolchains = false
	cleanIncludeScratch = false
	cleanIncludeHistory = false
	cleanOlderThan = ""
	cleanYes = false
	t.Cleanup(func() {
		cleanDryRun = false
		cleanIncludeToolchains = false
		cleanIncludeScratch = false
		cleanIncludeHistory = false
		cleanOlderThan = ""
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
	t.Setenv("AGYS_ISOLATED_HISTORY", "1")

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

func TestRunCleanWithIO_OlderThanAndScratchValidation(t *testing.T) {
	resetCleanFlags(t)
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_ISOLATED_HISTORY", "1")

	profDir, err := profile.Create("scratchprof")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var out bytes.Buffer
	// 1. --older-than without --include-scratch or --include-history must error.
	cleanOlderThan = "30d"
	if err := runCleanWithIO([]string{"scratchprof"}, strings.NewReader(""), &out); err == nil {
		t.Fatal("expected error when --older-than is used without --include-scratch or --include-history")
	}

	// 2. Invalid duration must error.
	cleanIncludeScratch = true
	cleanOlderThan = "bogus"
	if err := runCleanWithIO([]string{"scratchprof"}, strings.NewReader(""), &out); err == nil {
		t.Fatal("expected error for invalid --older-than value")
	}

	// 3. Valid --include-scratch --older-than 14d prompts for confirmation and deletes only stale scratch.
	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	scratchDir := filepath.Join(profDir, ".gemini", "antigravity-cli", "brain", "c1", "scratch")
	scratchFile := filepath.Join(scratchDir, "artifact.tmp")
	if err := os.MkdirAll(scratchDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scratchFile, []byte("scratch-bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(scratchFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(scratchDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	cleanOlderThan = "14d"
	out.Reset()
	if err := runCleanWithIO([]string{"scratchprof"}, strings.NewReader("n\n"), &out); err != nil {
		t.Fatalf("unexpected error aborting scratch clean: %v", err)
	}
	if !strings.Contains(out.String(), "older than 14d") || !strings.Contains(out.String(), "Aborted.") {
		t.Fatalf("expected scratch confirmation prompt with age label, got: %s", out.String())
	}
	if _, err := os.Stat(scratchFile); err != nil {
		t.Fatalf("scratch file must remain after abort: %v", err)
	}

	cleanYes = true
	out.Reset()
	if err := runCleanWithIO([]string{"scratchprof"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("unexpected error cleaning scratch with --yes: %v", err)
	}
	if !strings.Contains(out.String(), "scratch ") {
		t.Fatalf("expected scratch breakdown in output, got: %s", out.String())
	}
	if _, err := os.Stat(scratchDir); !os.IsNotExist(err) {
		t.Fatalf("expected scratch dir to be removed, err=%v", err)
	}
}

func TestRunCleanWithIO_SingleProfileSharedHint(t *testing.T) {
	resetCleanFlags(t)
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := profile.Create("alpha"); err != nil {
		t.Fatal(err)
	}

	cleanIncludeHistory = true
	cleanDryRun = true
	var out bytes.Buffer
	if err := runCleanWithIO([]string{"alpha"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "use shared history") {
		t.Fatalf("expected shared history hint, got: %s", out.String())
	}
}
