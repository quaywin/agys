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
	t.Setenv("AGYS_ISOLATED_HISTORY", "1")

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

func TestParseAgeDuration(t *testing.T) {
	valid := map[string]time.Duration{
		"14d": 14 * 24 * time.Hour,
		"90D": 90 * 24 * time.Hour,
		"2w":  14 * 24 * time.Hour,
		"24h": 24 * time.Hour,
		"30m": 30 * time.Minute,
	}
	for in, want := range valid {
		got, err := ParseAgeDuration(in)
		if err != nil {
			t.Errorf("ParseAgeDuration(%q) unexpected error: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("ParseAgeDuration(%q) = %v, want %v", in, got, want)
		}
	}

	invalid := []string{"", "0d", "-5d", "0h", "abc", "1.5d", "9999999999d"}
	for _, in := range invalid {
		if _, err := ParseAgeDuration(in); err == nil {
			t.Errorf("ParseAgeDuration(%q) expected error, got nil", in)
		}
	}
}

func TestCleanProfiles_ExpandedToolchainsAndSize(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profDir, err := Create("tools")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	mustWrite := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// Shared/redirected toolchains covered by --include-toolchains
	mustWrite(filepath.Join(profDir, ".local", "share", "mise", "installs", "node"), "123456")
	mustWrite(filepath.Join(profDir, ".local", "share", "uv", "python", "py312"), "1234")
	mustWrite(filepath.Join(profDir, ".hex", "packages", "pkg"), "12")
	mustWrite(filepath.Join(profDir, ".mix", "archives", "arc"), "123")
	mustWrite(filepath.Join(profDir, ".rbenv", "shims", "ruby"), "12345")
	mustWrite(filepath.Join(profDir, ".gradle", "caches", "g"), "12")

	// Symlinked toolchain pointing outside profile must be ignored
	hostRustup := filepath.Join(tempHome, "host-rustup")
	mustWrite(filepath.Join(hostRustup, "keep"), "9999999999")
	if err := os.Symlink(hostRustup, filepath.Join(profDir, ".rustup")); err != nil {
		t.Fatal(err)
	}

	// Non-redirected user dirs must NEVER be removed even with --include-toolchains
	nvimFile := filepath.Join(profDir, ".local", "share", "nvim", "lazy", "plugin")
	fontFile := filepath.Join(profDir, "Library", "Fonts", "Custom.ttf")
	mustWrite(nvimFile, "nvim")
	mustWrite(fontFile, "font")

	size, err := GetProfileToolchainSize("tools")
	if err != nil {
		t.Fatalf("GetProfileToolchainSize failed: %v", err)
	}
	if size != 6+4+2+3+5+2 {
		t.Fatalf("expected toolchain size 22, got %d", size)
	}

	// Empty toolchain dir and symlinked dir must be skipped by GetProfileToolchainDirs.
	if err := os.MkdirAll(filepath.Join(profDir, ".pyenv"), 0700); err != nil {
		t.Fatal(err)
	}
	dirs, err := GetProfileToolchainDirs("tools")
	if err != nil {
		t.Fatalf("GetProfileToolchainDirs failed: %v", err)
	}
	wantDirs := []string{".local/share/mise", ".local/share/uv/python", ".hex", ".mix", ".rbenv", ".gradle"}
	if len(dirs) != len(wantDirs) {
		t.Fatalf("expected dirs %v, got %v", wantDirs, dirs)
	}
	for i, w := range wantDirs {
		if dirs[i] != w {
			t.Errorf("dirs[%d] = %q, want %q", i, dirs[i], w)
		}
	}

	// Verify ApplyCleanResult handles nil and executes a dry-run preview without rescanning.
	if empty := ApplyCleanResult(nil); empty.RemovedCount != 0 || empty.ErrorCount != 0 {
		t.Fatalf("expected empty result for nil preview, got %+v", empty)
	}

	preview, err := CleanProfiles(CleanOptions{
		Profiles:          []string{"tools"},
		DryRun:            true,
		IncludeToolchains: true,
	})
	if err != nil {
		t.Fatalf("dry-run CleanProfiles failed: %v", err)
	}
	res := ApplyCleanResult(preview)
	if res.DryRun || res.ErrorCount != 0 || res.FreedBytes != 22 {
		t.Fatalf("unexpected ApplyCleanResult result: %+v", res)
	}

	for _, removed := range []string{
		filepath.Join(profDir, ".local", "share", "mise"),
		filepath.Join(profDir, ".local", "share", "uv", "python"),
		filepath.Join(profDir, ".hex"),
		filepath.Join(profDir, ".mix"),
		filepath.Join(profDir, ".rbenv"),
		filepath.Join(profDir, ".gradle"),
	} {
		if _, err := os.Lstat(removed); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed, err=%v", removed, err)
		}
	}
	for _, kept := range []string{
		nvimFile,
		fontFile,
		filepath.Join(hostRustup, "keep"),
		filepath.Join(profDir, ".rustup"),
	} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("expected %s to be preserved, err=%v", kept, err)
		}
	}
}

func TestCleanProfiles_ScratchAndAgeFilteredHistory(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))
	t.Setenv("AGYS_ISOLATED_HISTORY", "1")

	profDir, err := Create("aging")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	old120 := now.Add(-120 * 24 * time.Hour)
	old20 := now.Add(-20 * 24 * time.Hour)
	recent2 := now.Add(-2 * 24 * time.Hour)

	writeAged := func(path, data string, mtime time.Time) {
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
	chtimesDir := func(dir string, mtime time.Time) {
		t.Helper()
		if err := os.Chtimes(dir, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	cliRoot := filepath.Join(profDir, ".gemini", "antigravity-cli")

	// conv-old: everything > 90d (should be removed by --include-history --older-than 90d, and NOT double-counted by --include-scratch)
	oldDB := filepath.Join(cliRoot, "conversations", "conv-old.db")
	oldWAL := filepath.Join(cliRoot, "conversations", "conv-old.db-wal")
	oldBrain := filepath.Join(cliRoot, "brain", "conv-old")
	oldScratch := filepath.Join(oldBrain, "scratch")
	oldAnn := filepath.Join(cliRoot, "annotations", "conv-old.pbtxt")
	oldLock := filepath.Join(cliRoot, "presence", "conv-old.lock")
	writeAged(oldDB, "old-db", old120)
	writeAged(oldWAL, "old-wal", old120)
	writeAged(filepath.Join(oldScratch, "dump.bin"), "old-scratch", old120)
	writeAged(filepath.Join(oldBrain, "notes.md"), "old-notes", old120)
	writeAged(oldAnn, "ann", old120)
	writeAged(oldLock, "lock", old120)
	chtimesDir(oldScratch, old120)
	chtimesDir(oldBrain, old120)

	// conv-mixed: DB is > 90d, brain transcript is recent (2d), scratch is 20d old.
	// Must KEEP conversation with --older-than 90d, and clean ONLY scratch when --include-scratch is set!
	mixedDB := filepath.Join(cliRoot, "conversations", "conv-mixed.db")
	mixedBrain := filepath.Join(cliRoot, "brain", "conv-mixed")
	mixedTranscript := filepath.Join(mixedBrain, ".system_generated", "logs", "transcript.jsonl")
	mixedScratch := filepath.Join(mixedBrain, "scratch")
	mixedScratchFile := filepath.Join(mixedScratch, "tmp.bin")
	writeAged(mixedDB, "mixed-db", old120)
	writeAged(mixedTranscript, "recent-log", recent2)
	writeAged(mixedScratchFile, "stale-scratch", old20)
	chtimesDir(mixedScratch, old20)
	chtimesDir(filepath.Dir(mixedTranscript), recent2)
	chtimesDir(filepath.Join(mixedBrain, ".system_generated"), recent2)
	chtimesDir(mixedBrain, recent2)

	// conv-recent: scratch is only 2d old (must be preserved by default 14d scratch threshold)
	recentBrain := filepath.Join(cliRoot, "brain", "conv-recent")
	recentScratch := filepath.Join(recentBrain, "scratch")
	recentScratchFile := filepath.Join(recentScratch, "active.bin")
	writeAged(recentScratchFile, "active", recent2)
	chtimesDir(recentScratch, recent2)
	chtimesDir(recentBrain, recent2)

	// conv-sym: symlinked brain directory must be protected completely
	hostConv := filepath.Join(tempHome, "host-conv-sym")
	writeAged(filepath.Join(hostConv, "keep.md"), "keep", old120)
	symDB := filepath.Join(cliRoot, "conversations", "conv-sym.db")
	writeAged(symDB, "sym-db", old120)
	if err := os.Symlink(hostConv, filepath.Join(cliRoot, "brain", "conv-sym")); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run with both flags and 90d threshold:
	//    conv-old is removed as history (no separate scratch item).
	//    conv-mixed's scratch is 20d (< 90d), so NOT matched with OlderThan=90d.
	res90, err := CleanProfiles(CleanOptions{
		Profiles:       []string{"aging"},
		DryRun:         true,
		IncludeHistory: true,
		IncludeScratch: true,
		OlderThan:      90 * 24 * time.Hour,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("dry-run 90d failed: %v", err)
	}
	var histCount, scratchCount int
	for _, item := range res90.Items {
		switch item.Category {
		case "history":
			histCount++
		case "scratch":
			scratchCount++
		}
	}
	if histCount != 5 || scratchCount != 0 {
		t.Fatalf("expected 5 history items (db, wal, brain, ann, lock) and 0 scratch items, got hist=%d scratch=%d items=%+v", histCount, scratchCount, res90.Items)
	}

	// 2. Execute history cleanup (> 90d) first, then scratch cleanup (default 14d).
	execHist, err := CleanProfiles(CleanOptions{
		Profiles:       []string{"aging"},
		IncludeHistory: true,
		OlderThan:      90 * 24 * time.Hour,
		Now:            func() time.Time { return now },
	})
	if err != nil || execHist.ErrorCount != 0 {
		t.Fatalf("history cleanup failed: res=%+v err=%v", execHist, err)
	}

	execScratch, err := CleanProfiles(CleanOptions{
		Profiles:       []string{"aging"},
		IncludeScratch: true,
		Now:            func() time.Time { return now },
	})
	if err != nil || execScratch.ErrorCount != 0 {
		t.Fatalf("scratch cleanup failed: res=%+v err=%v", execScratch, err)
	}

	for _, gone := range []string{oldDB, oldWAL, oldBrain, oldAnn, oldLock, mixedScratch} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed, err=%v", gone, err)
		}
	}
	for _, kept := range []string{mixedDB, mixedTranscript, recentScratchFile, symDB, filepath.Join(hostConv, "keep.md")} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("expected %s to be preserved, err=%v", kept, err)
		}
	}
}
