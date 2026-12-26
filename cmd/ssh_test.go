package cmd

import (
	"reflect"
	"testing"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

func TestSSHCommandModelDefaults(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AGYS_DIR", tempDir)
	_ = profile.SaveCachedDiscoveredModels(&profile.DiscoveredModels{
		FetchedAt:   time.Now(),
		LatestFlash: profile.DefaultGeminiModel,
		LatestPro:   "gemini-3.1-pro",
		AllModels:   []string{profile.DefaultGeminiModel, "gemini-3.1-pro"},
	})

	t.Run("Leaves empty agyArgs untouched when no model specified", func(t *testing.T) {
		var agyArgs []string
		res := EnsureDefaultModelAndEffort(agyArgs)
		if len(res) != 0 {
			t.Fatalf("expected empty args, got %v", res)
		}
	})

	t.Run("Custom model preserved for ssh args", func(t *testing.T) {
		agyArgs := []string{"--model", "gemini-2.5-pro"}
		res := EnsureDefaultModelAndEffort(agyArgs)
		if len(res) != 2 || res[1] != "gemini-2.5-pro" {
			t.Errorf("expected custom model to be preserved, got %v", res)
		}
	})

	t.Run("Variant suffixed gemini-4-hydrogen-xhigh preserved without conflicting effort", func(t *testing.T) {
		agyArgs := []string{"--model", "gemini-4-hydrogen-xhigh"}
		res := EnsureDefaultModelAndEffort(agyArgs)
		if len(res) != 2 || res[0] != "--model" || res[1] != "gemini-4-hydrogen-xhigh" {
			t.Errorf("expected variant model without --effort conflict, got %v", res)
		}
	})
}

func TestParseSSHArgs(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AGYS_DIR", tempDir)
	if _, err := profile.Create("work"); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		args     []string
		wantHost string
		wantPath string
		wantProf string
		wantAgy  []string
	}{
		{
			name:     "host only",
			args:     []string{"user@host"},
			wantHost: "user@host",
		},
		{
			name:     "host and profile",
			args:     []string{"user@host", "work"},
			wantHost: "user@host",
			wantProf: "work",
		},
		{
			name:     "host path profile and args",
			args:     []string{"user@host", "/var/www/app", "work", "--model", "gemini-2.5-pro"},
			wantHost: "user@host",
			wantPath: "/var/www/app",
			wantProf: "work",
			wantAgy:  []string{"--model", "gemini-2.5-pro"},
		},
		{
			name:     "host tilde path and flags",
			args:     []string{"user@host", "~/app", "--dangerously-skip-permissions"},
			wantHost: "user@host",
			wantPath: "~/app",
			wantAgy:  []string{"--dangerously-skip-permissions"},
		},
		{
			name:     "host relative-like unknown word treated as path",
			args:     []string{"user@host", "myproj", "work"},
			wantHost: "user@host",
			wantPath: "myproj",
			wantProf: "work",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, path, prof, agy := parseSSHArgs(tc.args)
			agyEqual := (len(agy) == 0 && len(tc.wantAgy) == 0) || reflect.DeepEqual(agy, tc.wantAgy)
			if host != tc.wantHost || path != tc.wantPath || prof != tc.wantProf || !agyEqual {
				t.Errorf("parseSSHArgs(%v) = (%q, %q, %q, %v), want (%q, %q, %q, %v)",
					tc.args, host, path, prof, agy, tc.wantHost, tc.wantPath, tc.wantProf, tc.wantAgy)
			}
		})
	}
}

func TestEnsureNoServerFlag(t *testing.T) {
	if got := ensureNoServerFlag([]string{"--model", "x"}); !reflect.DeepEqual(got, []string{"--no-server", "--model", "x"}) {
		t.Fatalf("expected --no-server prepended, got %v", got)
	}
	if got := ensureNoServerFlag([]string{"--no-server", "--model", "x"}); !reflect.DeepEqual(got, []string{"--no-server", "--model", "x"}) {
		t.Fatalf("expected single --no-server, got %v", got)
	}
	if got := ensureNoServerFlag([]string{"--", "--no-server"}); !reflect.DeepEqual(got, []string{"--no-server", "--", "--no-server"}) {
		t.Fatalf("expected --no-server before '--', got %v", got)
	}
}

func TestBuildSSHMcpServerEntry(t *testing.T) {
	entry := buildSSHMcpServerEntry("agys-ssh-123-abcd", "/opt/agys", "user@host", "~/app", "/tmp/as-1/c")
	if entry.Name != "agys-ssh-123-abcd" || entry.Command != "/opt/agys" {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	wantArgs := []string{"mcp-ssh", "--host", "user@host", "--control-path", "/tmp/as-1/c", "--cwd", "~/app"}
	if !reflect.DeepEqual(entry.Args, wantArgs) {
		t.Fatalf("entry.Args = %v, want %v", entry.Args, wantArgs)
	}
}
