package profile

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCreate_DefaultsToSharedHistoryAndDeletePreservesShared(t *testing.T) {
	tempHome := t.TempDir()
	agysDir := filepath.Join(tempHome, ".agys")
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", agysDir)

	if !IsSharedHistoryEnabled() {
		t.Fatal("expected shared history to be enabled by default")
	}

	sharedDir, err := GetSharedHistoryDir()
	if err != nil {
		t.Fatalf("GetSharedHistoryDir failed: %v", err)
	}

	p1Dir, err := Create("alpha")
	if err != nil {
		t.Fatalf("Create(alpha) failed: %v", err)
	}
	p2Dir, err := Create("beta")
	if err != nil {
		t.Fatalf("Create(beta) failed: %v", err)
	}

	for _, sub := range SharedHistorySubdirs {
		want := filepath.Join(sharedDir, sub)
		for _, pDir := range []string{p1Dir, p2Dir} {
			linkPath := filepath.Join(pDir, ".gemini", "antigravity-cli", sub)
			info, lerr := os.Lstat(linkPath)
			if lerr != nil {
				t.Fatalf("expected %s to exist: %v", linkPath, lerr)
			}
			if info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("expected %s to be a symlink", linkPath)
			}
			target, rerr := os.Readlink(linkPath)
			if rerr != nil || filepath.Clean(target) != filepath.Clean(want) {
				t.Fatalf("expected %s -> %s, got %s (err=%v)", linkPath, want, target, rerr)
			}
		}
	}

	// Writing a conversation via alpha is immediately visible via beta and survives Delete(alpha).
	convFile := filepath.Join(p1Dir, ".gemini", "antigravity-cli", "conversations", "c-shared.db")
	if err := os.WriteFile(convFile, []byte("shared-db-data"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(p2Dir, ".gemini", "antigravity-cli", "conversations", "c-shared.db")); err != nil || string(data) != "shared-db-data" {
		t.Fatalf("expected beta to see shared conversation, got %q err=%v", string(data), err)
	}

	if err := Delete("alpha"); err != nil {
		t.Fatalf("Delete(alpha) failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(sharedDir, "conversations", "c-shared.db")); err != nil || string(data) != "shared-db-data" {
		t.Fatalf("Delete(alpha) must preserve shared conversation, got %q err=%v", string(data), err)
	}
	if !IsProfileUsingSharedHistory("beta") {
		t.Errorf("expected IsProfileUsingSharedHistory(beta)=true")
	}
}

func TestMigrateProfileToSharedHistory_MergesAndKeepsNewer(t *testing.T) {
	tempHome := t.TempDir()
	agysDir := filepath.Join(tempHome, ".agys")
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", agysDir)

	// Start with isolated local profiles.
	t.Setenv(IsolatedHistoryEnvVar, "1")
	p1Dir, err := Create("one")
	if err != nil {
		t.Fatal(err)
	}
	p2Dir, err := Create("two")
	if err != nil {
		t.Fatal(err)
	}

	oldTime := time.Now().Add(-2 * time.Hour)
	newTime := time.Now().Add(-1 * time.Hour)

	writeFile := func(path, data string, mt time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(filepath.Join(p1Dir, ".gemini", "antigravity-cli", "conversations", "c1.db"), "one-only", oldTime)
	writeFile(filepath.Join(p1Dir, ".gemini", "antigravity-cli", "brain", "dup", "note.md"), "older", oldTime)
	writeFile(filepath.Join(p2Dir, ".gemini", "antigravity-cli", "conversations", "c2.db"), "two-only", oldTime)
	writeFile(filepath.Join(p2Dir, ".gemini", "antigravity-cli", "brain", "dup", "note.md"), "newer", newTime)

	// Re-enable shared history and migrate both profiles.
	t.Setenv(IsolatedHistoryEnvVar, "")

	stBefore, err := GetProfileStorageStatus("one")
	if err != nil {
		t.Fatal(err)
	}
	if len(stBefore.LocalDirs) != 2 {
		t.Fatalf("expected 2 local dirs before migration, got %+v", stBefore)
	}

	if _, err := MigrateProfileToSharedHistory("one", false, false); err != nil {
		t.Fatalf("migrate one failed: %v", err)
	}
	if _, err := MigrateProfileToSharedHistory("two", false, false); err != nil {
		t.Fatalf("migrate two failed: %v", err)
	}

	sharedDir, _ := GetSharedHistoryDir()
	for _, check := range []struct {
		path string
		want string
	}{
		{filepath.Join(sharedDir, "conversations", "c1.db"), "one-only"},
		{filepath.Join(sharedDir, "conversations", "c2.db"), "two-only"},
		{filepath.Join(sharedDir, "brain", "dup", "note.md"), "newer"},
	} {
		data, err := os.ReadFile(check.path)
		if err != nil || string(data) != check.want {
			t.Errorf("expected %s=%q, got %q (err=%v)", check.path, check.want, string(data), err)
		}
	}

	stAfter, err := GetProfileStorageStatus("one")
	if err != nil || stAfter.SharedCount != len(SharedHistorySubdirs) || len(stAfter.LocalDirs) != 0 {
		t.Fatalf("expected profile one fully linked, got %+v (err=%v)", stAfter, err)
	}
}

func TestMoveSharedHistoryDir_RelinksProfilesAndValidates(t *testing.T) {
	tempHome := t.TempDir()
	agysDir := filepath.Join(tempHome, ".agys")
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", agysDir)

	pDir, err := Create("mover")
	if err != nil {
		t.Fatal(err)
	}
	convFile := filepath.Join(pDir, ".gemini", "antigravity-cli", "conversations", "mv1.db")
	if err := os.WriteFile(convFile, []byte("move-payload"), 0600); err != nil {
		t.Fatal(err)
	}

	// Reject destination with missing parent (e.g., unmounted volume).
	if _, err := MoveSharedHistoryDir(filepath.Join(tempHome, "missing-vol", "shared"), false, false); err == nil {
		t.Fatal("expected error for missing parent directory")
	}

	// Reject destination inside profiles/.
	if _, err := MoveSharedHistoryDir(filepath.Join(agysDir, "profiles", "shared"), false, false); err == nil {
		t.Fatal("expected error for destination inside profiles directory")
	}

	// Reject non-empty destination.
	nonEmpty := filepath.Join(tempHome, "non-empty")
	if err := os.MkdirAll(nonEmpty, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "keep"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := MoveSharedHistoryDir(nonEmpty, false, false); err == nil {
		t.Fatal("expected error for non-empty destination")
	}

	// Valid move updates config and relinks profile.
	destDir := filepath.Join(tempHome, "external", "agys-shared")
	if err := os.MkdirAll(filepath.Dir(destDir), 0700); err != nil {
		t.Fatal(err)
	}
	res, err := MoveSharedHistoryDir(destDir, false, false)
	if err != nil {
		t.Fatalf("MoveSharedHistoryDir failed: %v", err)
	}
	if res.RelinkedCount != len(SharedHistorySubdirs) || res.FilesMoved != 1 {
		t.Fatalf("unexpected move result: %+v", res)
	}

	if gotShared, _ := GetSharedHistoryDir(); filepath.Clean(gotShared) != filepath.Clean(destDir) {
		t.Fatalf("expected active shared dir %s, got %s", destDir, gotShared)
	}
	if data, err := os.ReadFile(convFile); err != nil || string(data) != "move-payload" {
		t.Fatalf("expected profile symlink to still read moved conversation, got %q (err=%v)", string(data), err)
	}
}

func TestCleanProfiles_CleansSharedStoreOnAllProfilesOnly(t *testing.T) {
	tempHome := t.TempDir()
	agysDir := filepath.Join(tempHome, ".agys")
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", agysDir)

	if _, err := Create("p1"); err != nil {
		t.Fatal(err)
	}
	sharedDir, _ := GetSharedHistoryDir()
	old := time.Now().Add(-120 * 24 * time.Hour)

	dbPath := filepath.Join(sharedDir, "conversations", "old-shared.db")
	brainDir := filepath.Join(sharedDir, "brain", "old-shared")
	if err := os.MkdirAll(brainDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dbPath, old, old)
	_ = os.Chtimes(brainDir, old, old)

	// Cleaning a single profile must NOT wipe shared history belonging to everyone.
	if _, err := CleanProfiles(CleanOptions{
		Profiles:       []string{"p1"},
		IncludeHistory: true,
		OlderThan:      90 * 24 * time.Hour,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("single-profile clean must not delete shared history: %v", err)
	}

	// Cleaning all profiles DOES prune old shared conversations.
	res, err := CleanProfiles(CleanOptions{
		IncludeHistory: true,
		OlderThan:      90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ErrorCount != 0 || res.RemovedCount != 2 {
		t.Fatalf("expected 2 shared items removed, got %+v", res)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("expected old shared db to be removed, err=%v", err)
	}

	// Full history clean (no OlderThan) must clear contents while keeping shared subdir roots intact.
	if err := os.WriteFile(filepath.Join(sharedDir, "conversations", "c2.db"), []byte("db"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "annotations", "c2.pbtxt"), []byte("ann"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "media_cas", "blob"), []byte("m"), 0600); err != nil {
		t.Fatal(err)
	}
	fullRes, err := CleanProfiles(CleanOptions{IncludeHistory: true})
	if err != nil || fullRes.ErrorCount != 0 {
		t.Fatalf("full shared clean failed: res=%+v err=%v", fullRes, err)
	}
	for _, sub := range SharedHistorySubdirs {
		subDir := filepath.Join(sharedDir, sub)
		if info, serr := os.Stat(subDir); serr != nil || !info.IsDir() {
			t.Fatalf("expected shared subdir %s to remain intact after full clean, err=%v", subDir, serr)
		}
		entries, _ := os.ReadDir(subDir)
		if len(entries) != 0 {
			t.Fatalf("expected shared subdir %s to be empty, got %v", subDir, entries)
		}
	}
}

func TestMigrateProfileToSharedHistory_AtomicDBGroupCollision(t *testing.T) {
	tempHome := t.TempDir()
	agysDir := filepath.Join(tempHome, ".agys")
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", agysDir)

	t.Setenv(IsolatedHistoryEnvVar, "1")
	p1Dir, err := Create("g1")
	if err != nil {
		t.Fatal(err)
	}
	p2Dir, err := Create("g2")
	if err != nil {
		t.Fatal(err)
	}

	t1 := time.Now().Add(-3 * time.Hour)
	t2 := time.Now().Add(-2 * time.Hour)
	t3 := time.Now().Add(-1 * time.Hour)

	writeFile := func(path, data string, mt time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	// g1 has older .db (t1) and newest .db-wal (t3); g2 has middle .db (t2) and older .db-wal (t1).
	// Whole group from g1 must win (maxMod = t3 > t2) so .db and .db-wal are never mixed.
	writeFile(filepath.Join(p1Dir, ".gemini", "antigravity-cli", "conversations", "dup.db"), "g1-db", t1)
	writeFile(filepath.Join(p1Dir, ".gemini", "antigravity-cli", "conversations", "dup.db-wal"), "g1-wal", t3)
	writeFile(filepath.Join(p2Dir, ".gemini", "antigravity-cli", "conversations", "dup.db"), "g2-db", t2)
	writeFile(filepath.Join(p2Dir, ".gemini", "antigravity-cli", "conversations", "dup.db-wal"), "g2-wal", t1)

	t.Setenv(IsolatedHistoryEnvVar, "")
	if _, err := MigrateProfileToSharedHistory("g2", false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateProfileToSharedHistory("g1", false, false); err != nil {
		t.Fatal(err)
	}

	sharedDir, _ := GetSharedHistoryDir()
	dbData, err := os.ReadFile(filepath.Join(sharedDir, "conversations", "dup.db"))
	if err != nil || string(dbData) != "g1-db" {
		t.Fatalf("expected dup.db from winning group g1, got %q (err=%v)", string(dbData), err)
	}
	walData, err := os.ReadFile(filepath.Join(sharedDir, "conversations", "dup.db-wal"))
	if err != nil || string(walData) != "g1-wal" {
		t.Fatalf("expected dup.db-wal from winning group g1, got %q (err=%v)", string(walData), err)
	}
}
