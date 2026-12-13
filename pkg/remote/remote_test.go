package remote

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/quaywin/agys/pkg/profile"
)

func TestRemoteDaemonMetadata(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("AGYS_DIR", filepath.Join(tempHome, ".agys"))

	profileName := "remote-test"
	profileDir, err := profile.Create(profileName)
	if err != nil {
		t.Fatalf("failed to create test profile: %v", err)
	}

	info, running, err := GetRemoteDaemonInfo(profileName)
	if err != nil {
		t.Fatalf("GetRemoteDaemonInfo failed: %v", err)
	}
	if running || info != nil {
		t.Errorf("expected no daemon running, got %v", info)
	}

	testInfo := &RemoteDaemonInfo{
		Profile: profileName,
		PID:     os.Getpid(),
		Port:    4400,
		Name:    "test-machine",
	}
	err = SaveRemoteDaemonInfo(profileDir, testInfo)
	if err != nil {
		t.Fatalf("SaveRemoteDaemonInfo failed: %v", err)
	}

	info, running, err = GetRemoteDaemonInfo(profileName)
	if err != nil {
		t.Fatalf("GetRemoteDaemonInfo failed: %v", err)
	}
	if !running || info == nil {
		t.Fatalf("expected running daemon info, got nil")
	}
	if info.Profile != profileName || info.Port != 4400 || info.Name != "test-machine" {
		t.Errorf("unexpected daemon info: %+v", info)
	}

	list, err := ListRunningRemoteDaemons()
	if err != nil {
		t.Fatalf("ListRunningRemoteDaemons failed: %v", err)
	}
	if len(list) != 1 || list[0].Profile != profileName {
		t.Errorf("expected 1 running daemon, got %v", list)
	}

	err = RemoveRemoteDaemonInfo(profileDir)
	if err != nil {
		t.Fatalf("RemoveRemoteDaemonInfo failed: %v", err)
	}

	info, running, err = GetRemoteDaemonInfo(profileName)
	if err != nil {
		t.Fatalf("GetRemoteDaemonInfo failed: %v", err)
	}
	if running || info != nil {
		t.Errorf("expected no daemon running after removal, got %v", info)
	}
}
