package profile

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanProfiles_DefaultDryRunAndExecute(t *testing.T) {
	tempHome := t.TempDir()
	agysDir := filepath.Join(tempHome, ".agys")
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", agysDir)

	profDir, err := Create("alpha")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	mustWrite := func(path string, content string, mtime time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		if !mtime.IsZero() {
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatalf("chtimes %s: %v", path, err)
			}
		}
	}

	// Cleanable default caches
	mustWrite(filepath.Join(profDir, ".cache", "uv", "pkg.bin"), "1234567890", now)
	mustWrite(filepath.Join(profDir, ".npm", "index.json"), "abcd", now)
	mustWrite(filepath.Join(profDir, "Library", "Caches", "app", "data"), "xyz", now)
	mustWrite(filepath.Join(profDir, ".gemini", "antigravity-cli", "cache", "c.json"), "{}", now)
	mustWrite(filepath.Join(profDir, ".gemini", "antigravity-cli", "log", "l.log"), "log", now)
	mustWrite(filepath.Join(profDir, "ide-data", "logs", "ide.log"), "ide", now)

	// Stale temp & stale session context (should be removed)
	staleGlobalTmp := filepath.Join(agysDir, ".agys-tmp-old")
	freshGlobalTmp := filepath.Join(agysDir, ".agys-tmp-fresh")
	staleProfTmp := filepath.Join(profDir, ".agys-tmp-111")
	staleSess := filepath.Join(profDir, ".session_context_w1_p1.json")
	freshSess := filepath.Join(profDir, ".session_context_w1_p2.json")

	mustWrite(staleGlobalTmp, "old", now.Add(-2*time.Hour))
	mustWrite(freshGlobalTmp, "new", now.Add(-1*time.Minute))
	mustWrite(staleProfTmp, "old", now.Add(-2*time.Hour))
	mustWrite(staleSess, "{}", now.Add(-48*time.Hour))
	mustWrite(freshSess, "{}", now.Add(-1*time.Hour))

	// Must be preserved by default
	tokenFile := filepath.Join(profDir, ".gemini", "antigravity-cli", "oauth_token.json")
	convFile := filepath.Join(profDir, ".gemini", "antigravity-cli", "conversations", "conv1.db")
	rustupFile := filepath.Join(profDir, ".rustup", "toolchains", "stable")
	mustWrite(tokenFile, "secret", now)
	mustWrite(convFile, "history", now)
	mustWrite(rustupFile, "rust", now)

	// Symlinked cache pointing to host dir must NEVER be followed or deleted
	hostCacheDir := filepath.Join(tempHome, "real-host-yarn")
	hostCacheFile := filepath.Join(hostCacheDir, "keep.txt")
	mustWrite(hostCacheFile, "keep-me", now)
	if err := os.Symlink(hostCacheDir, filepath.Join(profDir, ".yarn")); err != nil {
		t.Fatalf("symlink failed: %v", err)
	}

	// 1. Dry-run keeps everything
	dryRes, err := CleanProfiles(CleanOptions{
		DryRun: true,
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("dry run failed: %v", err)
	}
	if dryRes.TotalBytes == 0 || dryRes.RemovedCount != 0 {
		t.Fatalf("unexpected dry run result: %+v", dryRes)
	}
	if _, err := os.Stat(filepath.Join(profDir, ".cache")); err != nil {
		t.Fatalf("dry run must not delete .cache: %v", err)
	}

	// 2. Real clean removes default caches and stale files while protecting opt-in & symlinks
	res, err := CleanProfiles(CleanOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("clean failed: %v", err)
	}
	if res.ErrorCount != 0 || res.RemovedCount == 0 || res.FreedBytes != dryRes.TotalBytes {
		t.Fatalf("unexpected clean result: %+v (dry total=%d)", res, dryRes.TotalBytes)
	}

	for _, removed := range []string{
		filepath.Join(profDir, ".cache"),
		filepath.Join(profDir, ".npm"),
		filepath.Join(profDir, "Library", "Caches"),
		filepath.Join(profDir, ".gemini", "antigravity-cli", "cache"),
		filepath.Join(profDir, ".gemini", "antigravity-cli", "log"),
		filepath.Join(profDir, "ide-data", "logs"),
		staleGlobalTmp,
		staleProfTmp,
		staleSess,
	} {
		if _, err := os.Lstat(removed); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed, stat err=%v", removed, err)
		}
	}

	for _, kept := range []string{
		freshGlobalTmp,
		freshSess,
		tokenFile,
		convFile,
		rustupFile,
		hostCacheFile,
		filepath.Join(profDir, ".yarn"),
	} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("expected %s to be preserved, err=%v", kept, err)
		}
	}
}

func TestCleanProfiles_OptInToolchainsAndHistory(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profDir, err := Create("beta")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	rustFile := filepath.Join(profDir, ".rustup", "tool")
	convFile := filepath.Join(profDir, ".gemini", "antigravity-cli", "conversations", "c1")
	brainFile := filepath.Join(profDir, ".gemini", "antigravity-cli", "brain", "b1", "notes.md")
	for _, f := range []string{rustFile, convFile, brainFile} {
		if err := os.MkdirAll(filepath.Dir(f), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	res, err := CleanProfiles(CleanOptions{
		Profiles:          []string{"beta"},
		IncludeToolchains: true,
		IncludeHistory:    true,
	})
	if err != nil {
		t.Fatalf("CleanProfiles failed: %v", err)
	}
	if res.ErrorCount != 0 {
		t.Fatalf("expected 0 errors, got %d", res.ErrorCount)
	}
	for _, path := range []string{
		filepath.Join(profDir, ".rustup"),
		filepath.Join(profDir, ".gemini", "antigravity-cli", "conversations"),
		filepath.Join(profDir, ".gemini", "antigravity-cli", "brain"),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed with opt-in flags", path)
		}
	}
}

func TestCleanProfiles_UnknownProfile(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := CleanProfiles(CleanOptions{Profiles: []string{"does-not-exist"}}); err == nil {
		t.Fatal("expected error for nonexistent profile")
	}
}

func TestCleanStaleEphemeralFilesAndCacheSize(t *testing.T) {
	tempHome := t.TempDir()
	agysDir := filepath.Join(tempHome, ".agys")
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", agysDir)

	profDir, err := Create("gamma")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	mustWrite := func(path, data string, mtime time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	cacheFile := filepath.Join(profDir, ".cache", "blob")
	staleGlobal := filepath.Join(agysDir, ".agys-tmp-g")
	staleProf := filepath.Join(profDir, ".agys-tmp-p")
	staleSess := filepath.Join(profDir, ".session_context_w9_p1.json")
	freshSess := filepath.Join(profDir, ".session_context_w9_p2.json")

	mustWrite(cacheFile, "12345678", now)
	mustWrite(staleGlobal, "x", now.Add(-time.Hour))
	mustWrite(staleProf, "x", now.Add(-time.Hour))
	mustWrite(staleSess, "{}", now.Add(-48*time.Hour))
	mustWrite(freshSess, "{}", now.Add(-10*time.Minute))

	size, err := GetProfileCacheSize("gamma")
	if err != nil {
		t.Fatalf("GetProfileCacheSize failed: %v", err)
	}
	if size != 8 {
		t.Fatalf("expected cache size 8, got %d", size)
	}

	removed := cleanStaleEphemeralFilesAt(now)
	if removed != 3 {
		t.Fatalf("expected 3 stale ephemeral files removed, got %d", removed)
	}

	for _, gone := range []string{staleGlobal, staleProf, staleSess} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed", gone)
		}
	}
	for _, kept := range []string{cacheFile, freshSess} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("expected %s to be kept, err=%v", kept, err)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{
		{-1, "0 B"},
		{0, "0 B"},
		{512, "512 B"},
		{1536, "1.5 KB"},
		{5 * 1024 * 1024, "5.0 MB"},
		{2 * 1024 * 1024 * 1024, "2.00 GB"},
	}
	for _, tt := range tests {
		if got := FormatBytes(tt.in); got != tt.want {
			t.Errorf("FormatBytes(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
