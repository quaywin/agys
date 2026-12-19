package profile

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// SwitchFileEnvVar is passed to child `agy` processes so hooks or `agys switch`
	// can request a seamless profile switch without relying on parent PID guesswork.
	SwitchFileEnvVar = "AGYS_SWITCH_FILE"
	// SwitchPluginDisabledEnvVar disables auto-injection of the agys-profile-switch plugin.
	SwitchPluginDisabledEnvVar = "AGYS_NO_PROFILE_SWITCH"
)

// SwitchRequest represents a pending profile switch requested inside an active `agys run` session.
type SwitchRequest struct {
	TargetProfile string    `json:"target_profile"`
	SessionID     string    `json:"session_id,omitempty"`
	RequestedAt   time.Time `json:"requested_at"`
}

// UserPromptSubmitPayload matches the Agent Plugins 1.1.0 portable UserPromptSubmit stdin schema.
type UserPromptSubmitPayload struct {
	HookEventName string `json:"hook_event_name"`
	SessionID     string `json:"session_id"`
	Cwd           string `json:"cwd"`
	Prompt        string `json:"prompt"`
}

type userPromptSubmitDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

// IsProfileSwitchDisabled reports whether auto-injection of the in-session profile switcher is disabled.
func IsProfileSwitchDisabled() bool {
	return os.Getenv(SwitchPluginDisabledEnvVar) == "1"
}

// NewSwitchRequestFilePath returns a unique per-session switch request file path under ~/.agys/run/.
func NewSwitchRequestFilePath() (string, error) {
	agysDir, err := GetAgysDir()
	if err != nil {
		return "", err
	}
	runDir := filepath.Join(agysDir, "run")
	if err := os.MkdirAll(runDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create agys run directory: %w", err)
	}
	var randBytes [6]byte
	_, _ = rand.Read(randBytes[:])
	name := fmt.Sprintf("switch-%d-%s.json", os.Getpid(), hex.EncodeToString(randBytes[:]))
	return filepath.Join(runDir, name), nil
}

// WriteSwitchRequest atomically writes a SwitchRequest JSON file to path.
func WriteSwitchRequest(path, targetProfile, sessionID string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("switch request file path cannot be empty")
	}
	targetProfile = strings.TrimSpace(targetProfile)
	if targetProfile == "" {
		return fmt.Errorf("target profile cannot be empty")
	}
	req := SwitchRequest{
		TargetProfile: targetProfile,
		SessionID:     strings.TrimSpace(sessionID),
		RequestedAt:   time.Now(),
	}
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return WriteFileAtomicNoSync(path, data, 0600)
}

// ReadSwitchRequest reads a SwitchRequest from path. Returns (nil, nil) if the file does not exist.
func ReadSwitchRequest(path string) (*SwitchRequest, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var req SwitchRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, err
	}
	req.TargetProfile = strings.TrimSpace(req.TargetProfile)
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.TargetProfile == "" {
		return nil, nil
	}
	return &req, nil
}

// ValidateSwitchTarget checks whether switching from currentProfile to targetProfile is allowed.
func ValidateSwitchTarget(targetProfile, currentProfile string) error {
	targetProfile = strings.TrimSpace(targetProfile)
	if targetProfile == "" {
		return fmt.Errorf("target profile cannot be empty")
	}
	if err := ValidateName(targetProfile); err != nil {
		return fmt.Errorf("invalid profile name %q: %w", targetProfile, err)
	}
	exists, _, err := Exists(targetProfile)
	if err != nil {
		return fmt.Errorf("failed to check profile %q: %w", targetProfile, err)
	}
	if !exists {
		return fmt.Errorf("profile %q does not exist", targetProfile)
	}
	if IsDisabled(targetProfile) {
		return fmt.Errorf("profile %q is disabled (run `agys enable %s` first)", targetProfile, targetProfile)
	}
	if !HasProfileToken(targetProfile) {
		return fmt.Errorf("profile %q is not logged in (run `agys run %s` to sign in first)", targetProfile, targetProfile)
	}
	if currentProfile != "" && targetProfile == currentProfile {
		return fmt.Errorf("already on profile %q", targetProfile)
	}
	return nil
}

// ParseProfileSwitchPrompt parses a UserPromptSubmit prompt for exact profile switch commands:
//   - "/profile"         -> ("list", "", true)
//   - "/profile <name>"  -> ("switch", "<name>", true)
//   - "/profile-<name>"  -> ("switch", "<name>", true)
//
// Any multiline input or extra trailing arguments are ignored so normal prompts pass through untouched.
func ParseProfileSwitchPrompt(prompt string) (action string, target string, matched bool) {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
		return "", "", false
	}

	if trimmed == "/profile" {
		return "list", "", true
	}

	if strings.HasPrefix(trimmed, "/profile-") {
		candidate := strings.TrimPrefix(trimmed, "/profile-")
		if candidate != "" && !strings.ContainsAny(candidate, " \t") && ValidateName(candidate) == nil {
			return "switch", candidate, true
		}
		return "", "", false
	}

	if strings.HasPrefix(trimmed, "/profile ") || strings.HasPrefix(trimmed, "/profile\t") {
		fields := strings.Fields(trimmed)
		if len(fields) == 2 && fields[0] == "/profile" && ValidateName(fields[1]) == nil {
			return "switch", fields[1], true
		}
		return "", "", false
	}

	return "", "", false
}

func emitPromptDeny(stdout io.Writer, reason string) error {
	if stdout == nil {
		return nil
	}
	data, err := json.Marshal(userPromptSubmitDecision{
		Decision: "deny",
		Reason:   reason,
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", data)
	return err
}

func formatProfileListMessage(currentProfile string) string {
	enabled, err := ListEnabled()
	if err != nil {
		return fmt.Sprintf("Failed to list profiles: %v", err)
	}
	if len(enabled) == 0 {
		return "No enabled profiles found."
	}
	var parts []string
	for _, p := range enabled {
		if p == currentProfile {
			parts = append(parts, p+" (current)")
		} else {
			parts = append(parts, p)
		}
	}
	return fmt.Sprintf("Profiles: %s. Use /profile-<name> or /profile <name> to switch.", strings.Join(parts, ", "))
}

// HandleProfileSwitchHook processes an Agent Plugins 1.1.0 UserPromptSubmit hook invocation.
// On non-matching prompts or outside an active agys-managed session, it emits empty stdout and exits 0
// (portable hooks 1.1.0 no-opinion contract).
func HandleProfileSwitchHook(_ context.Context, stdin io.Reader, stdout io.Writer) error {
	if os.Getenv("AGYS_INTERNAL_EXEC") != "" {
		return nil
	}

	var input []byte
	if stdin != nil {
		input, _ = io.ReadAll(io.LimitReader(stdin, 1<<20))
	}
	if len(bytes.TrimSpace(input)) == 0 {
		return nil
	}

	var payload UserPromptSubmitPayload
	if err := json.Unmarshal(input, &payload); err != nil {
		return nil
	}
	if payload.HookEventName != "" && payload.HookEventName != "UserPromptSubmit" {
		return nil
	}

	action, target, matched := ParseProfileSwitchPrompt(payload.Prompt)
	if !matched {
		return nil
	}

	switchFile := strings.TrimSpace(os.Getenv(SwitchFileEnvVar))
	if IsProfileSwitchDisabled() || switchFile == "" {
		return emitPromptDeny(stdout, "[agys] /profile commands are only available inside an active agys run CLI session.")
	}

	currentProfile, _ := ResolveProfileFromEnv()
	if action == "list" {
		return emitPromptDeny(stdout, formatProfileListMessage(currentProfile))
	}

	if err := ValidateSwitchTarget(target, currentProfile); err != nil {
		return emitPromptDeny(stdout, fmt.Sprintf("[agys] %v", err))
	}

	if err := WriteSwitchRequest(switchFile, target, payload.SessionID); err != nil {
		return emitPromptDeny(stdout, fmt.Sprintf("[agys] failed to request switch to %q: %v", target, err))
	}

	return emitPromptDeny(stdout, fmt.Sprintf("[agys] Switching profile to %q...", target))
}
