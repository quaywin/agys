package cmd

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quaywin/agys/pkg/profile"
)

func TestSSHRemoteAgysDirExpr(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"", `"$HOME/.agys"`},
		{"~/.agys", `"$HOME/.agys"`},
		{"~", `"$HOME"`},
		{"~/custom/agys", `"$HOME/"custom/agys`},
		{"/opt/shared/agys", `/opt/shared/agys`},
	}
	for _, tc := range tests {
		got := sshRemoteAgysDirExpr(tc.input)
		if got != tc.want {
			t.Errorf("sshRemoteAgysDirExpr(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestBuildSSHImportRemoteCmd(t *testing.T) {
	allCmd := buildSSHImportRemoteCmd(true, "", "", true)
	if !strings.HasPrefix(allCmd, "sh -c ") {
		t.Fatalf("expected sh -c wrapper for POSIX/fish compatibility, got: %s", allCmd)
	}
	for _, needle := range []string{
		"profiles",
		"shared",
		"mcp_shared.json",
		"priorities.json",
		"disabled.json",
		"current",
		"COPYFILE_DISABLE=1",
		"--exclude=.agys.lock",
		"--exclude=shared",
		"--exclude=profiles/*/.gemini/antigravity-cli/conversations",
		"--exclude=profiles/*/.gemini/antigravity-cli/brain",
		"--exclude=.cache",
	} {
		if !strings.Contains(allCmd, needle) {
			t.Errorf("expected allCmd to contain %q, got: %s", needle, allCmd)
		}
	}
	if strings.Contains(allCmd, "--exclude=*.lock") {
		t.Errorf("did not expect broad *.lock exclude in allCmd: %s", allCmd)
	}
	if strings.Contains(allCmd, "--exclude=brain ") || strings.Contains(allCmd, "--exclude=conversations ") {
		t.Errorf("did not expect bare brain/conversations exclude in allCmd: %s", allCmd)
	}

	singleCmd := buildSSHImportRemoteCmd(false, "work", "~/custom-agys", false)
	if !strings.HasPrefix(singleCmd, "sh -c ") {
		t.Fatalf("expected sh -c wrapper, got: %s", singleCmd)
	}
	if !strings.Contains(singleCmd, "custom-agys") || !strings.Contains(singleCmd, "work") {
		t.Errorf("expected custom-agys and profile name in singleCmd, got: %s", singleCmd)
	}
	if strings.Contains(singleCmd, "antigravity-cli/conversations") {
		t.Errorf("did not expect conversations excluded when noHistory=false")
	}

	singleNoHist := buildSSHImportRemoteCmd(false, "work", "", true)
	if !strings.Contains(singleNoHist, "--exclude=work/.gemini/antigravity-cli/conversations") {
		t.Errorf("expected profile-scoped conversation exclude, got: %s", singleNoHist)
	}
}

func TestRunImportFromSSH_Validation(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	origAll := importAll
	origForce := forceImport
	origNoHistory := importNoHistory
	origMirror := importMirror
	origRemoteDir := importRemoteDir
	defer func() {
		importAll = origAll
		forceImport = origForce
		importNoHistory = origNoHistory
		importMirror = origMirror
		importRemoteDir = origRemoteDir
	}()

	importAll = false
	forceImport = false
	importMirror = false
	if err := runImportFromSSH(context.Background(), "dummy-host", nil); err == nil || !strings.Contains(err.Error(), "must specify a profile name") {
		t.Errorf("expected missing profile name error, got: %v", err)
	}

	importMirror = true
	importAll = false
	forceImport = true
	if err := runImportFromSSH(context.Background(), "dummy-host", []string{"work"}); err == nil || !strings.Contains(err.Error(), "--mirror requires") {
		t.Errorf("expected --mirror error without --all, got: %v", err)
	}

	importAll = true
	forceImport = false
	if err := runImportFromSSH(context.Background(), "dummy-host", nil); err == nil || !strings.Contains(err.Error(), "--mirror requires") {
		t.Errorf("expected --mirror error without --force, got: %v", err)
	}

	importMirror = false
	importAll = true
	if err := runImportFromSSH(context.Background(), "dummy-host", []string{"work"}); err == nil || !strings.Contains(err.Error(), "--all") {
		t.Errorf("expected --all conflict error, got: %v", err)
	}

	importAll = false
	if err := runImportFromSSH(context.Background(), "dummy-host", []string{"bad;name"}); err == nil || !strings.Contains(err.Error(), "invalid remote profile name") {
		t.Errorf("expected invalid remote profile name error, got: %v", err)
	}

	if _, err := profile.Create("existing-prof"); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := runImportFromSSH(context.Background(), "dummy-host", []string{"existing-prof"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("expected already exists error when force=false, got: %v", err)
	}
}

func TestIsBenignRemoteTarWarning(t *testing.T) {
	exit1Err := exec.Command("sh", "-c", "exit 1").Run()
	exit2Err := exec.Command("sh", "-c", "exit 2").Run()

	if !isBenignRemoteTarWarning(exit1Err, "tar: profiles/work/quota_cache.json: file changed as we read it\n") {
		t.Errorf("expected exit code 1 with tar file-changed warning to be benign")
	}
	if isBenignRemoteTarWarning(exit1Err, "Permission denied (publickey).") {
		t.Errorf("expected SSH permission denied not to be treated as benign")
	}
	if isBenignRemoteTarWarning(exit2Err, "tar: fatal error") {
		t.Errorf("expected exit code 2 not to be treated as benign")
	}
	if isBenignRemoteTarWarning(nil, "") {
		t.Errorf("expected nil error to return false")
	}
}
