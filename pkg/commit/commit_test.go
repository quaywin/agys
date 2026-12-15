package commit

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quaywin/agys/pkg/profile"
)

func TestIsIgnoredOrLockFile(t *testing.T) {
	tests := []struct {
		filename string
		expected bool
	}{
		{"package-lock.json", true},
		{"go.sum", true},
		{"yarn.lock", true},
		{"pnpm-lock.yaml", true},
		{"vendor/modules.txt", true},
		{"dist/bundle.min.js", true},
		{"logo.png", true},
		{"main.go", false},
		{"pkg/commit/commit.go", false},
		{"cmd/root.go", false},
	}

	for _, tt := range tests {
		got := IsIgnoredOrLockFile(tt.filename)
		if got != tt.expected {
			t.Errorf("IsIgnoredOrLockFile(%q) = %v, expected %v", tt.filename, got, tt.expected)
		}
	}
}

func TestFormatCompactDiffForPrompt(t *testing.T) {
	stagedFiles := []string{"main.go", "go.sum", "pkg/commit/commit.go"}
	nameStatus := map[string]string{
		"main.go":              "Modified",
		"go.sum":               "Added",
		"pkg/commit/commit.go": "Modified",
	}
	diffContent := "diff --git a/main.go b/main.go\n+ func main() {}\n\ndiff --git a/go.sum b/go.sum\n+ github.com/foo v1.0.0 h1:123=\n\ndiff --git a/pkg/commit/commit.go b/pkg/commit/commit.go\n+ func RunCheck() {}\n"
	diffStat := " main.go              | 1 +\n go.sum               | 1 +\n pkg/commit/commit.go | 1 +\n 3 files changed, 3 insertions(+)"

	formatted := FormatCompactDiffForPrompt(stagedFiles, nameStatus, diffStat, diffContent)
	if !strings.Contains(formatted, "main.go") || !strings.Contains(formatted, "pkg/commit/commit.go") {
		t.Errorf("expected formatted prompt to contain staged file names, got: %s", formatted)
	}
	if !strings.Contains(formatted, "[Modified] main.go") {
		t.Errorf("expected staged action '[Modified] main.go' in prompt, got: %s", formatted)
	}
	if !strings.Contains(formatted, "Git Diff Stat:") {
		t.Errorf("expected formatted prompt to contain Git Diff Stat section, got: %s", formatted)
	}
	if !strings.Contains(formatted, "Lockfile / asset diff omitted") {
		t.Errorf("expected go.sum diff to be omitted in formatted prompt, got: %s", formatted)
	}
	if !strings.Contains(formatted, "func main()") || !strings.Contains(formatted, "func RunCheck()") {
		t.Errorf("expected code diffs to be present in formatted prompt, got: %s", formatted)
	}
}

func TestDefaultCommitConstants(t *testing.T) {
	if DefaultCommitModel != "gpt-oss-120b-medium" {
		t.Errorf("expected DefaultCommitModel to be 'gpt-oss-120b-medium', got %q", DefaultCommitModel)
	}
	if DefaultCommitEffort != "low" {
		t.Errorf("expected DefaultCommitEffort to be 'low', got %q", DefaultCommitEffort)
	}
}

func TestBuildCommitCheckArgs(t *testing.T) {
	t.Setenv("AGYS_DIR", t.TempDir())
	t.Cleanup(profile.ResetDiscoveredModelsCacheForTest)

	if err := profile.SaveCachedDiscoveredModels(&profile.DiscoveredModels{
		SchemaVersion:  profile.ModelCacheSchemaVersion,
		FetchedAt:      time.Now(),
		LatestFlash:    "gemini-3.8-flash",
		LatestHydrogen: "gemini-4-hydrogen",
		AllModels:      []string{"gemini-4-hydrogen", "gemini-3.8-flash", "gpt-oss-120b"},
		ModelEfforts: map[string][]string{
			"gemini-4-hydrogen": {"low", "medium", "high", "xhigh"},
			"gemini-3.8-flash":  {"low", "medium", "high"},
			"gpt-oss-120b":      {"medium"},
		},
	}); err != nil {
		t.Fatalf("failed to seed model cache: %v", err)
	}

	tests := []struct {
		name   string
		model  string
		effort string
		want   []string
	}{
		{"default gpt-oss-120b-medium when discovered omits effort", "", "", []string{"--model", "gpt-oss-120b-medium"}},
		{"auto alias resolves flash and low", "auto", "", []string{"--model", "gemini-3.8-flash", "--effort", "low"}},
		{"flash alias defaults to low", "flash", "", []string{"--model", "gemini-3.8-flash", "--effort", "low"}},
		{"hydrogen alias defaults to low", "hydrogen", "", []string{"--model", "gemini-4-hydrogen", "--effort", "low"}},
		{"hydrogen with xhigh", "gemini-4-hydrogen", "xhigh", []string{"--model", "gemini-4-hydrogen", "--effort", "xhigh"}},
		{"variant suffixed avoids conflict", "gemini-4-hydrogen-xhigh", "", []string{"--model", "gemini-4-hydrogen-xhigh"}},
		{"claude omits effort", "claude-sonnet-4-6", "", []string{"--model", "claude-sonnet-4-6"}},
		{"gpt-oss ignores effort flag", "gpt-oss-120b", "low", []string{"--model", "gpt-oss-120b"}},
		{"specialized hydrogen variant omits effort", "gemini-4-hydrogen-sonar", "", []string{"--model", "gemini-4-hydrogen-sonar"}},
		{"specialized hydrogen variant ignores effort", "gemini-4-hydrogen-sonar", "low", []string{"--model", "gemini-4-hydrogen-sonar"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildCommitCheckArgs(tc.model, tc.effort)
			if len(got) != len(tc.want) {
				t.Fatalf("BuildCommitCheckArgs(%q, %q) = %v, want %v", tc.model, tc.effort, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("arg[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}

	t.Run("default skips gpt-oss-120b-medium when absent from discovered models", func(t *testing.T) {
		if err := profile.SaveCachedDiscoveredModels(&profile.DiscoveredModels{
			SchemaVersion:  profile.ModelCacheSchemaVersion,
			FetchedAt:      time.Now(),
			LatestFlash:    profile.DefaultGeminiModel,
			LatestHydrogen: "gemini-4-hydrogen",
			AllModels:      []string{"gemini-4-hydrogen"},
			ModelEfforts: map[string][]string{
				"gemini-4-hydrogen": {"low", "medium", "high", "xhigh"},
			},
		}); err != nil {
			t.Fatalf("failed to seed hydrogen-only cache: %v", err)
		}
		got := BuildCommitCheckArgs("", "")
		want := []string{"--model", "gemini-4-hydrogen", "--effort", "low"}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] {
			t.Fatalf("BuildCommitCheckArgs(\"\", \"\") = %v, want %v", got, want)
		}
	})
}

func TestCleanTerminalMarkdown(t *testing.T) {
	input := `- **Event-driven Architecture**: Transitioned pipeline (` + "`Indicators`" + ` $\rightarrow$ ` + "`Conditions`" + ` $\rightarrow$ ` + "`StrategyHandler`" + `), eliminating latency.
- **Cache Resilience**: Added explicit ` + "`init_table/0`" + ` and ` + "`:ets.whereis/1`" + ` checks across ` + "`QuaywinTrading.Cache`" + `.
- **Clean**: No lint issues detected.`

	expected := `- Event-driven Architecture: Transitioned pipeline (Indicators -> Conditions -> StrategyHandler), eliminating latency.
- Cache Resilience: Added explicit init_table/0 and :ets.whereis/1 checks across QuaywinTrading.Cache.
- Clean: No lint issues detected.`

	got := CleanTerminalMarkdown(input)
	if got != expected {
		t.Errorf("CleanTerminalMarkdown mismatch.\nGot:\n%s\nExpected:\n%s", got, expected)
	}
}

func TestParseCommitCheckResult(t *testing.T) {
	t.Run("Standard structured output with generated message", func(t *testing.T) {
		output := `
CHECK_SUMMARY:
- Clean - No issues found.
- Proper error handling implemented.

COMMIT_MESSAGE:
feat(commit): add stage commit feature
`
		res := ParseCommitCheckResult(output, "")
		if !strings.Contains(res.CheckSummary, "Clean - No issues found") {
			t.Errorf("unexpected check summary: %q", res.CheckSummary)
		}
		if res.CommitMessage != "feat(commit): add stage commit feature" {
			t.Errorf("unexpected commit message: %q", res.CommitMessage)
		}
	})

	t.Run("Multi-line commit message with bullet point description and clean markdown", func(t *testing.T) {
		output := `
CHECK_SUMMARY:
- **Event-driven Architecture**: Pipeline transitioned (` + "`A`" + ` $\rightarrow$ ` + "`B`" + `).
- **Clean**: No issues found.

COMMIT_MESSAGE:
feat(pipeline): transition to event-driven cascade

- **PubSub**: Transition pipeline from timer delays to pubsub (` + "`A`" + ` $\rightarrow$ ` + "`B`" + `)
- **Cache**: Added ` + "`init_table/0`" + ` checks to prevent race conditions
`
		res := ParseCommitCheckResult(output, "")
		if !strings.Contains(res.CheckSummary, "Pipeline transitioned (A -> B)") {
			t.Errorf("unexpected check summary: %q", res.CheckSummary)
		}
		if !strings.HasPrefix(res.CommitMessage, "feat(pipeline): transition to event-driven cascade") {
			t.Errorf("expected multi-line title, got: %q", res.CommitMessage)
		}
		if !strings.Contains(res.CommitMessage, "- PubSub: Transition pipeline from timer delays to pubsub (A -> B)") {
			t.Errorf("expected cleaned bullet point in commit message, got: %q", res.CommitMessage)
		}
		if !strings.Contains(res.CommitMessage, "- Cache: Added init_table/0 checks to prevent race conditions") {
			t.Errorf("expected second cleaned bullet point in commit message, got: %q", res.CommitMessage)
		}
	})

	t.Run("User provided message override", func(t *testing.T) {
		output := `
CHECK_SUMMARY:
- Found 1 minor warning.

COMMIT_MESSAGE:
feat: ignore this
`
		userMsg := "fix(core): explicit user commit message"
		res := ParseCommitCheckResult(output, userMsg)
		if res.CommitMessage != userMsg {
			t.Errorf("expected user provided message %q, got: %q", userMsg, res.CommitMessage)
		}
		if !strings.Contains(res.CheckSummary, "Found 1 minor warning") {
			t.Errorf("unexpected check summary: %q", res.CheckSummary)
		}
	})

	t.Run("Fallback parsing for conventional commit without headers", func(t *testing.T) {
		output := `Some analysis notes here.
refactor(auth): simplify token refresh logic
`
		res := ParseCommitCheckResult(output, "")
		if res.CommitMessage != "refactor(auth): simplify token refresh logic" {
			t.Errorf("expected fallback conventional commit message, got: %q", res.CommitMessage)
		}
	})

	t.Run("Markdown bold headers and code blocks", func(t *testing.T) {
		output := `**CHECK_SUMMARY:**
- Clean - No issues found.

**COMMIT_MESSAGE:**
` + "```" + `
fix(auth): persist refreshed OAuth token to disk
` + "```" + `
`
		res := ParseCommitCheckResult(output, "")
		if !strings.Contains(res.CheckSummary, "Clean - No issues found") {
			t.Errorf("unexpected check summary: %q", res.CheckSummary)
		}
		if res.CommitMessage != "fix(auth): persist refreshed OAuth token to disk" {
			t.Errorf("expected commit message 'fix(auth): persist refreshed OAuth token to disk', got: %q", res.CommitMessage)
		}
	})
}

func TestGitRepositoryChecks(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "agys-test-repo-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	if IsGitRepository(tmpDir) {
		t.Errorf("expected non-git temp dir to return false for IsGitRepository")
	}

	gitInitCmd := execCommandInDir(tmpDir, "git", "init")
	if err := gitInitCmd.Run(); err != nil {
		t.Skipf("git command not available or failed: %v", err)
	}

	if !IsGitRepository(tmpDir) {
		t.Errorf("expected initialized temp git repo to return true for IsGitRepository")
	}

	staged, err := GetStagedFiles(tmpDir)
	if err != nil {
		t.Fatalf("unexpected error getting staged files: %v", err)
	}
	if len(staged) != 0 {
		t.Errorf("expected 0 staged files, got %d", len(staged))
	}

	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("hello world"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	gitAddCmd := execCommandInDir(tmpDir, "git", "add", "test.txt")
	if err := gitAddCmd.Run(); err != nil {
		t.Fatalf("git add failed: %v", err)
	}

	staged, err = GetStagedFiles(tmpDir)
	if err != nil {
		t.Fatalf("failed to get staged files: %v", err)
	}
	if len(staged) != 1 || staged[0] != "test.txt" {
		t.Errorf("expected staged file ['test.txt'], got: %v", staged)
	}

	diff, err := GetStagedDiff(tmpDir)
	if err != nil {
		t.Fatalf("failed to get staged diff: %v", err)
	}
	if !strings.Contains(diff, "hello world") {
		t.Errorf("expected diff to contain 'hello world', got: %s", diff)
	}
}

func TestContainsSecurityRisk(t *testing.T) {
	tests := []struct {
		summary  string
		expected bool
	}{
		{"Clean - No issues found.", false},
		{"Clean - No issues reported.", false},
		{"No issues found in staged changes.", false},
		{"", false},
		{"Found exposed API key: sk-proj-12345 in main.go", true},
		{"Hardcoded secret token detected in config.json", true},
		{"Potential password leak in auth.go", true},
		{"Security risk: SQL injection vulnerability in query", true},
		{"Private key file committed", true},
		{"Refactored error handling and types.", false},
	}

	for _, tc := range tests {
		got := ContainsSecurityRisk(tc.summary)
		if got != tc.expected {
			t.Errorf("ContainsSecurityRisk(%q) = %v, expected %v", tc.summary, got, tc.expected)
		}
	}
}

func TestStageAllFiles(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "agys-test-stage-all-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	gitInitCmd := execCommandInDir(tmpDir, "git", "init")
	if err := gitInitCmd.Run(); err != nil {
		t.Skipf("git command not available: %v", err)
	}

	untracked := filepath.Join(tmpDir, "untracked.txt")
	if err := os.WriteFile(untracked, []byte("new file"), 0644); err != nil {
		t.Fatalf("failed to write untracked file: %v", err)
	}

	_ = StageTrackedFiles(tmpDir)
	staged, _ := GetStagedFiles(tmpDir)
	if len(staged) != 0 {
		t.Errorf("expected StageTrackedFiles to not stage untracked files, got %d", len(staged))
	}

	if err := StageAllFiles(tmpDir); err != nil {
		t.Fatalf("StageAllFiles failed: %v", err)
	}
	staged, _ = GetStagedFiles(tmpDir)
	if len(staged) != 1 || staged[0] != "untracked.txt" {
		t.Errorf("expected StageAllFiles to stage 'untracked.txt', got %v", staged)
	}
}

func TestCleanInternalCommitSessions(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "agys-test-clean-sessions-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	internalBrain := filepath.Join(tmpDir, ".gemini", "antigravity-cli", "brain", "internal-conv")
	_ = os.MkdirAll(filepath.Join(internalBrain, ".system_generated", "logs"), 0700)
	internalTranscript := filepath.Join(internalBrain, ".system_generated", "logs", "transcript.jsonl")
	_ = os.WriteFile(internalTranscript, []byte(`{"step_index":0,"content":"[AGYS_INTERNAL_COMMIT_CHECK] You are an expert"}`+"\n"), 0644)

	userBrain := filepath.Join(tmpDir, ".gemini", "antigravity-cli", "brain", "user-conv")
	_ = os.MkdirAll(filepath.Join(userBrain, ".system_generated", "logs"), 0700)
	userTranscript := filepath.Join(userBrain, ".system_generated", "logs", "transcript.jsonl")
	_ = os.WriteFile(userTranscript, []byte(`{"step_index":0,"content":"<USER_REQUEST>Real user task</USER_REQUEST>"}`+"\n"), 0644)

	hPath := filepath.Join(tmpDir, ".gemini", "antigravity-cli", "history.jsonl")
	historyContent := `{"display":"[AGYS_INTERNAL_COMMIT_CHECK] prompt","conversationId":"internal-conv"}` + "\n" +
		`{"display":"Real user task","conversationId":"user-conv"}` + "\n"
	_ = os.WriteFile(hPath, []byte(historyContent), 0644)

	CleanInternalCommitSessions(tmpDir)

	if _, err := os.Stat(internalBrain); !os.IsNotExist(err) {
		t.Errorf("expected internal brain folder to be deleted")
	}
	if _, err := os.Stat(userBrain); err != nil {
		t.Errorf("expected user brain folder to be preserved, got error: %v", err)
	}

	data, _ := os.ReadFile(hPath)
	hStr := string(data)
	if strings.Contains(hStr, "[AGYS_INTERNAL_COMMIT_CHECK]") {
		t.Errorf("expected history.jsonl to have internal entry removed, got: %s", hStr)
	}
	if !strings.Contains(hStr, "Real user task") {
		t.Errorf("expected history.jsonl to preserve real user task, got: %s", hStr)
	}
}

func execCommandInDir(dir string, name string, args ...string) *exec.Cmd {
	cmd := execCommand(name, args...)
	cmd.Dir = dir
	return cmd
}

var execCommand = func(name string, args ...string) *exec.Cmd {
	return exec.Command(name, args...)
}

func TestRunAgyCommitCheck_EffortFallbackAndModelFallback(t *testing.T) {
	t.Setenv("AGYS_DIR", t.TempDir())
	t.Cleanup(profile.ResetDiscoveredModelsCacheForTest)

	if err := profile.SaveCachedDiscoveredModels(&profile.DiscoveredModels{
		SchemaVersion:  profile.ModelCacheSchemaVersion,
		FetchedAt:      time.Now(),
		LatestFlash:    profile.DefaultGeminiModel,
		LatestHydrogen: "gemini-4-hydrogen",
		AllModels:      []string{"gemini-4-hydrogen"},
		ModelEfforts: map[string][]string{
			"gemini-4-hydrogen": {"low", "medium", "high", "xhigh"},
		},
	}); err != nil {
		t.Fatalf("failed to seed model cache: %v", err)
	}

	origExec := execAgyPromptFunc
	origDiscover := discoverCommitModelsFunc
	discoverCommitModelsFunc = func() (*profile.DiscoveredModels, error) {
		return nil, fmt.Errorf("discovery disabled in unit test")
	}
	t.Cleanup(func() {
		execAgyPromptFunc = origExec
		discoverCommitModelsFunc = origDiscover
	})

	t.Run("retries without --effort when agy rejects auto-injected effort", func(t *testing.T) {
		var calls [][]string
		execAgyPromptFunc = func(ctx context.Context, profileDir string, prompt string, extraArgs ...string) (string, error) {
			cp := append([]string(nil), extraArgs...)
			calls = append(calls, cp)
			for _, a := range extraArgs {
				if a == "--effort" || strings.HasPrefix(a, "--effort=") {
					return "", fmt.Errorf(`agy execution failed: exit status 1 (error: invalid model selection (--model "gemini-4-hydrogen" --effort "low"): --effort is not supported for model "gemini-4-hydrogen")`)
				}
			}
			return "CHECK_SUMMARY:\n- Clean\n\nCOMMIT_MESSAGE:\nfeat: retry without effort\n", nil
		}

		res, err := RunAgyCommitCheck(context.Background(), t.TempDir(), []string{"a.go"}, "diff", "1 file", "", false, "gemini-4-hydrogen", "", "")
		if err != nil {
			t.Fatalf("expected retry without effort to succeed, got error: %v", err)
		}
		if res.CommitMessage != "feat: retry without effort" {
			t.Errorf("unexpected commit message: %q", res.CommitMessage)
		}
		if len(calls) != 2 {
			t.Fatalf("expected 2 calls (with effort, then without), got %d: %v", len(calls), calls)
		}
	})

	t.Run("default model goes directly to discovered hydrogen when gpt-oss-120b is absent", func(t *testing.T) {
		var seenModels []string
		execAgyPromptFunc = func(ctx context.Context, profileDir string, prompt string, extraArgs ...string) (string, error) {
			modelVal := ""
			for i := 0; i < len(extraArgs); i++ {
				if extraArgs[i] == "--model" && i+1 < len(extraArgs) {
					modelVal = extraArgs[i+1]
				}
			}
			seenModels = append(seenModels, modelVal)
			return "CHECK_SUMMARY:\n- Clean\n\nCOMMIT_MESSAGE:\nchore: direct hydrogen\n", nil
		}

		res, err := RunAgyCommitCheck(context.Background(), t.TempDir(), []string{"a.go"}, "diff", "1 file", "", false, "", "", "")
		if err != nil {
			t.Fatalf("expected direct hydrogen run to succeed, got error: %v", err)
		}
		if res.CommitMessage != "chore: direct hydrogen" {
			t.Errorf("unexpected commit message: %q", res.CommitMessage)
		}
		if len(seenModels) != 1 || seenModels[0] != "gemini-4-hydrogen" {
			t.Errorf("expected single call [gemini-4-hydrogen], got %v", seenModels)
		}
	})

	t.Run("default model falls back to discovered hydrogen if gpt-oss-120b-medium fails", func(t *testing.T) {
		if err := profile.SaveCachedDiscoveredModels(&profile.DiscoveredModels{
			SchemaVersion:  profile.ModelCacheSchemaVersion,
			FetchedAt:      time.Now(),
			LatestFlash:    profile.DefaultGeminiModel,
			LatestHydrogen: "gemini-4-hydrogen",
			AllModels:      []string{"gpt-oss-120b", "gemini-4-hydrogen"},
			ModelEfforts: map[string][]string{
				"gpt-oss-120b":      {"medium"},
				"gemini-4-hydrogen": {"low", "medium", "high", "xhigh"},
			},
		}); err != nil {
			t.Fatalf("failed to seed model cache: %v", err)
		}

		var seenModels []string
		execAgyPromptFunc = func(ctx context.Context, profileDir string, prompt string, extraArgs ...string) (string, error) {
			modelVal := ""
			for i := 0; i < len(extraArgs); i++ {
				if extraArgs[i] == "--model" && i+1 < len(extraArgs) {
					modelVal = extraArgs[i+1]
				}
			}
			seenModels = append(seenModels, modelVal)
			if modelVal == DefaultCommitModel {
				return "", fmt.Errorf("agy execution failed: exit status 1 (error: invalid model selection)")
			}
			return "CHECK_SUMMARY:\n- Clean\n\nCOMMIT_MESSAGE:\nchore: fallback hydrogen\n", nil
		}

		res, err := RunAgyCommitCheck(context.Background(), t.TempDir(), []string{"a.go"}, "diff", "1 file", "", false, "", "", "")
		if err != nil {
			t.Fatalf("expected fallback to succeed, got error: %v", err)
		}
		if res.CommitMessage != "chore: fallback hydrogen" {
			t.Errorf("unexpected commit message: %q", res.CommitMessage)
		}
		if len(seenModels) != 2 || seenModels[0] != DefaultCommitModel || seenModels[1] != "gemini-4-hydrogen" {
			t.Errorf("expected calls [%s, gemini-4-hydrogen], got %v", DefaultCommitModel, seenModels)
		}
	})

	t.Run("falls back from low to medium effort on 503 capacity timeout", func(t *testing.T) {
		if err := profile.SaveCachedDiscoveredModels(&profile.DiscoveredModels{
			SchemaVersion:  profile.ModelCacheSchemaVersion,
			FetchedAt:      time.Now(),
			LatestFlash:    profile.DefaultGeminiModel,
			LatestHydrogen: "gemini-4-hydrogen",
			AllModels:      []string{"gemini-4-hydrogen"},
			ModelEfforts: map[string][]string{
				"gemini-4-hydrogen": {"low", "medium", "high", "xhigh"},
			},
		}); err != nil {
			t.Fatalf("failed to seed model cache: %v", err)
		}

		var seenEfforts []string
		execAgyPromptFunc = func(ctx context.Context, profileDir string, prompt string, extraArgs ...string) (string, error) {
			effortVal := ""
			for i := 0; i < len(extraArgs)-1; i++ {
				if extraArgs[i] == "--effort" {
					effortVal = extraArgs[i+1]
				}
			}
			seenEfforts = append(seenEfforts, effortVal)
			if effortVal == "low" {
				return "", fmt.Errorf("agy execution failed: exit status 3 (error: print timeout after 30s; No capacity available for model gemini-4-hydrogen-low on the server)")
			}
			return "CHECK_SUMMARY:\n- Clean\n\nCOMMIT_MESSAGE:\nfix: fallback effort medium\n", nil
		}

		res, err := RunAgyCommitCheck(context.Background(), t.TempDir(), []string{"a.go"}, "diff", "1 file", "", false, "", "", "")
		if err != nil {
			t.Fatalf("expected effort fallback to succeed, got error: %v", err)
		}
		if res.CommitMessage != "fix: fallback effort medium" {
			t.Errorf("unexpected commit message: %q", res.CommitMessage)
		}
		if len(seenEfforts) != 2 || seenEfforts[0] != "low" || seenEfforts[1] != "medium" {
			t.Errorf("expected efforts [low, medium], got %v", seenEfforts)
		}
	})

	t.Run("does not override explicit --effort on timeout", func(t *testing.T) {
		calls := 0
		execAgyPromptFunc = func(ctx context.Context, profileDir string, prompt string, extraArgs ...string) (string, error) {
			calls++
			return "", fmt.Errorf("agy execution failed: exit status 3 (error: print timeout after 45s)")
		}

		_, err := RunAgyCommitCheck(context.Background(), t.TempDir(), []string{"a.go"}, "diff", "1 file", "", false, "gemini-4-hydrogen", "low", "")
		if err == nil {
			t.Fatalf("expected error when explicit effort times out")
		}
		if calls != 1 {
			t.Errorf("expected single call when --effort is explicitly provided, got %d", calls)
		}
	})

	t.Run("refreshes stale valid-TTL cache on unrecognized model error and falls back to newly discovered model", func(t *testing.T) {
		if err := profile.SaveCachedDiscoveredModels(&profile.DiscoveredModels{
			SchemaVersion: profile.ModelCacheSchemaVersion,
			FetchedAt:     time.Now(),
			LatestFlash:   "gemini-3.8-flash",
			AllModels:     []string{"gpt-oss-120b", "gemini-3.8-flash"},
			ModelEfforts: map[string][]string{
				"gpt-oss-120b":     {"medium"},
				"gemini-3.8-flash": {"low", "medium", "high"},
			},
		}); err != nil {
			t.Fatalf("failed to seed stale valid-TTL cache: %v", err)
		}

		discoverCommitModelsFunc = func() (*profile.DiscoveredModels, error) {
			fresh := &profile.DiscoveredModels{
				SchemaVersion:  profile.ModelCacheSchemaVersion,
				FetchedAt:      time.Now(),
				LatestFlash:    "gemini-4-hydrogen",
				LatestHydrogen: "gemini-4-hydrogen",
				AllModels:      []string{"gemini-4-hydrogen"},
				ModelEfforts: map[string][]string{
					"gemini-4-hydrogen": {"low", "medium", "high", "xhigh"},
				},
			}
			_ = profile.SaveCachedDiscoveredModels(fresh)
			return fresh, nil
		}

		var seenModels []string
		execAgyPromptFunc = func(ctx context.Context, profileDir string, prompt string, extraArgs ...string) (string, error) {
			modelVal := ""
			for i := 0; i < len(extraArgs)-1; i++ {
				if extraArgs[i] == "--model" {
					modelVal = extraArgs[i+1]
				}
			}
			seenModels = append(seenModels, modelVal)
			if modelVal == DefaultCommitModel || modelVal == "gemini-3.8-flash" {
				return "", fmt.Errorf(`agy execution failed: exit status 1 (error: invalid model selection (--model %q --effort ""): model %s is not recognized as a known model or custom model in settings)`, modelVal, modelVal)
			}
			return "CHECK_SUMMARY:\n- Clean\n\nCOMMIT_MESSAGE:\nfix: refresh models on invalid selection\n", nil
		}

		res, err := RunAgyCommitCheck(context.Background(), t.TempDir(), []string{"a.go"}, "diff", "1 file", "", false, "", "", "")
		if err != nil {
			t.Fatalf("expected refreshed fallback to succeed, got error: %v", err)
		}
		if res.CommitMessage != "fix: refresh models on invalid selection" {
			t.Errorf("unexpected commit message: %q", res.CommitMessage)
		}
		if len(seenModels) != 2 || seenModels[0] != DefaultCommitModel || seenModels[1] != "gemini-4-hydrogen" {
			t.Errorf("expected calls [%s, gemini-4-hydrogen] without trying removed gemini-3.8-flash, got %v", DefaultCommitModel, seenModels)
		}
	})
}

func TestExtractAgyLogFailureHint(t *testing.T) {
	profDir := t.TempDir()
	logPath := filepath.Join(profDir, ".gemini", "antigravity-cli", "cli.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	logBody := `I1207 14:02:32.257229 403 machine_generate.go:596] Run: attempt 1 failed (transport error (Unavailable, HTTP 503): No capacity available for model gemini-4-hydrogen-low on the server: UNAVAILABLE (code 503): No capacity available for model gemini-4-hydrogen-low on the server), retrying in 4s
W1207 14:03:16.302830 1 poll.go:182] Print mode: print timeout after 45s
`
	if err := os.WriteFile(logPath, []byte(logBody), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	hint := extractAgyLogFailureHint(profDir, time.Now().Add(-10*time.Second))
	if !strings.Contains(hint, "No capacity available for model gemini-4-hydrogen-low on the server") {
		t.Errorf("expected capacity hint from cli.log, got %q", hint)
	}

	if stale := extractAgyLogFailureHint(profDir, time.Now().Add(1*time.Minute)); stale != "" {
		t.Errorf("expected empty hint for stale cli.log, got %q", stale)
	}
}

func TestResolveDefaultCommitModel_RefreshesExpiredCache(t *testing.T) {
	t.Setenv("AGYS_DIR", t.TempDir())
	t.Cleanup(profile.ResetDiscoveredModelsCacheForTest)

	// Seed an expired legacy cache still listing removed gpt-oss-120b and gemini-3.8-flash.
	if err := profile.SaveCachedDiscoveredModels(&profile.DiscoveredModels{
		FetchedAt:   time.Now().Add(-72 * time.Hour),
		LatestFlash: "gemini-3.8-flash",
		AllModels:   []string{"gemini-3.8-flash", "gpt-oss-120b"},
	}); err != nil {
		t.Fatalf("failed to seed expired cache: %v", err)
	}

	binDir := t.TempDir()
	countFile := filepath.Join(binDir, "agy_models_calls")
	agyScript := filepath.Join(binDir, "agy")
	scriptBody := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "models" ]; then
  printf "x\n" >> %q
  printf "gemini-4-hydrogen-high\tGemini 4 Hydrogen (High)\ngemini-4-hydrogen-low\tGemini 4 Hydrogen (Low)\n"
  exit 0
fi
exit 1
`, countFile)
	if err := os.WriteFile(agyScript, []byte(scriptBody), 0755); err != nil {
		t.Fatalf("failed to write fake agy script: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	got := ResolveDefaultCommitModel()
	if got != "gemini-4-hydrogen" {
		t.Fatalf("expected ResolveDefaultCommitModel() to refresh expired cache and return 'gemini-4-hydrogen', got %q", got)
	}

	// Verify RunAgyCommitCheck reuses primaryArgs for idx == 0 without redundant discovery when cache was refreshed or failing.
	origExec := execAgyPromptFunc
	t.Cleanup(func() { execAgyPromptFunc = origExec })
	var seenModels []string
	execAgyPromptFunc = func(ctx context.Context, profileDir string, prompt string, extraArgs ...string) (string, error) {
		for i := 0; i < len(extraArgs)-1; i++ {
			if extraArgs[i] == "--model" {
				seenModels = append(seenModels, extraArgs[i+1])
			}
		}
		return "CHECK_SUMMARY:\n- Clean\n\nCOMMIT_MESSAGE:\nfix: refreshed default model\n", nil
	}

	if _, err := RunAgyCommitCheck(context.Background(), t.TempDir(), []string{"a.go"}, "diff", "1 file", "", false, "", "", ""); err != nil {
		t.Fatalf("RunAgyCommitCheck failed: %v", err)
	}
	if len(seenModels) != 1 || seenModels[0] != "gemini-4-hydrogen" {
		t.Errorf("expected single call [gemini-4-hydrogen], got %v", seenModels)
	}

	data, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("expected fake agy models to be called, read error: %v", err)
	}
	if lines := strings.Count(string(data), "\n"); lines != 1 {
		t.Errorf("expected exactly 1 `agy models` call across ResolveDefaultCommitModel + RunAgyCommitCheck, got %d", lines)
	}
}
