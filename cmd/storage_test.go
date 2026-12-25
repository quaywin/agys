package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quaywin/agys/pkg/profile"
)

func TestStorageCmd_StatusAndIsolate(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_REAL_HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	if _, err := profile.Create("alpha"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	storageStatusCmd.SetOut(&out)
	if err := storageStatusCmd.RunE(storageStatusCmd, nil); err != nil {
		t.Fatalf("storage status failed: %v", err)
	}
	if !strings.Contains(out.String(), "enabled (default)") || !strings.Contains(out.String(), "shared") {
		t.Fatalf("unexpected storage status output: %s", out.String())
	}

	out.Reset()
	storageIsolateCmd.SetOut(&out)
	if err := storageIsolateCmd.RunE(storageIsolateCmd, nil); err != nil {
		t.Fatalf("storage isolate failed: %v", err)
	}
	if profile.IsSharedHistoryEnabled() {
		t.Fatal("expected shared history disabled after storage isolate")
	}

	// New profile created after isolate should not be symlinked.
	betaDir, err := profile.Create("beta")
	if err != nil {
		t.Fatal(err)
	}
	if _, lerr := os.Lstat(filepath.Join(betaDir, ".gemini", "antigravity-cli", "conversations")); !os.IsNotExist(lerr) {
		t.Fatalf("expected isolated beta profile to not auto-symlink conversations, err=%v", lerr)
	}
}
