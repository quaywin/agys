package session

import (
	"context"
	"encoding/json"
	"github.com/quaywin/agys/pkg/fsutil"
	"github.com/quaywin/agys/pkg/profile"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	lastConversationFilename = "last_conversation"
	sessionFlagsFilename     = "session_flags.json"
)

// SaveLastConversation saves the last active conversation ID to a global cache file.
func SaveLastConversation(convID string) error {
	if convID == "" {
		return nil
	}
	agysDir, err := profile.GetAgysDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(agysDir, 0700); err != nil {
		return err
	}
	cacheFile := filepath.Join(agysDir, lastConversationFilename)
	return fsutil.WriteFileAtomic(cacheFile, []byte(strings.TrimSpace(convID)+"\n"), 0600)
}

// GetLastConversation retrieves the last active conversation ID from the global cache file.
func GetLastConversation() (string, error) {
	agysDir, err := profile.GetAgysDir()
	if err != nil {
		return "", err
	}
	cacheFile := filepath.Join(agysDir, lastConversationFilename)
	data, err := os.ReadFile(cacheFile)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// ProfileHasConversation reports whether the given profile contains convID in its brain or conversations directory.
func ProfileHasConversation(profileName, convID string) bool {
	if profileName == "" || convID == "" {
		return false
	}
	profileDir, err := profile.GetProfileDir(profileName)
	if err != nil {
		return false
	}

	for _, brainDir := range profile.GetProfileBrainDirs(profileDir) {
		convDir := filepath.Join(brainDir, convID)
		if info, err := os.Stat(convDir); err == nil && info.IsDir() {
			return true
		}
	}

	for _, sub := range []string{filepath.Join(".gemini", "antigravity-cli", "conversations"), filepath.Join(".gemini", "antigravity", "conversations")} {
		dbFile := filepath.Join(profileDir, sub, convID+".db")
		if _, err := os.Stat(dbFile); err == nil {
			return true
		}
	}
	return false
}

// FindProfileByConversation looks up which profile contains the given conversation ID in its brain directory.
// Returns the profile name, or empty string if not found.
func FindProfileByConversation(convID string) (string, error) {
	if convID == "" {
		return "", nil
	}

	profiles, err := profile.List()
	if err != nil {
		return "", err
	}

	for _, p := range profiles {
		if ProfileHasConversation(p, convID) {
			return p, nil
		}
	}

	return "", nil
}

// FindProfileAndConvByLatestConversation scans all profiles and returns the profile name
// and conversation ID that has the most recently modified conversation in its brain directory.
// It attempts to use the global last active conversation cache file first for O(1) performance.
func FindProfileAndConvByLatestConversation() (string, string, error) {
	// Try reading cache first for O(1) performance
	lastConvID, err := GetLastConversation()
	if err == nil && lastConvID != "" {
		p, err := FindProfileByConversation(lastConvID)
		if err == nil && p != "" {
			return p, lastConvID, nil
		}
	}

	profiles, err := profile.List()
	if err != nil {
		return "", "", err
	}

	var latestProfile string
	var latestConvID string
	var latestTime time.Time

	for _, p := range profiles {
		convID, mTime, infoErr := GetLatestConversationFileInfo(p)
		if infoErr != nil || convID == "" {
			continue
		}
		if mTime.After(latestTime) || (mTime.Equal(latestTime) && latestConvID == "") {
			latestTime = mTime
			latestProfile = p
			latestConvID = convID
		}
	}

	return latestProfile, latestConvID, nil
}

// FindProfileAndConvByLatestConversationInWorkspace attempts to find the latest conversation
// associated with the given workspace directory. If found, it returns (profile, convID, nil).
// If no matching conversation exists for the workspace or if workspaceDir is empty,
// it falls back to FindProfileAndConvByLatestConversation().
func FindProfileAndConvByLatestConversationInWorkspace(workspaceDir string) (string, string, error) {
	if workspaceDir != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		sessions, err := ListSessions(ctx, SessionFilter{
			Project: workspaceDir,
			All:     false,
			Limit:   1,
		})
		if err == nil && len(sessions) > 0 && sessions[0].ConvID != "" && sessions[0].Profile != "" {
			return sessions[0].Profile, sessions[0].ConvID, nil
		}
	}

	return FindProfileAndConvByLatestConversation()
}

// FindProfileByLatestConversation scans all profiles and returns the profile name
// that has the most recently modified conversation in its brain directory.
// It attempts to use the global last active conversation cache file first for O(1) performance.
func FindProfileByLatestConversation() (string, error) {
	p, _, err := FindProfileAndConvByLatestConversation()
	return p, err
}

type convActivity struct {
	convID         string
	modTime        time.Time
	transcriptPath string
	history        historyEntry
}

func collectProfileConversationActivities(profileDir string) map[string]*convActivity {
	activities := make(map[string]*convActivity)
	record := func(convID string, t time.Time, transcriptPath string) {
		if convID == "" {
			return
		}
		act, exists := activities[convID]
		if !exists {
			act = &convActivity{convID: convID}
			activities[convID] = act
		}
		if t.After(act.modTime) {
			act.modTime = t
		}
		if transcriptPath != "" && act.transcriptPath == "" {
			act.transcriptPath = transcriptPath
		}
	}

	// 1. Scan brain directories
	for _, brainDir := range profile.GetProfileBrainDirs(profileDir) {
		entries, err := os.ReadDir(brainDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			dirPath := filepath.Join(brainDir, entry.Name())
			info, err := os.Stat(dirPath)
			if err != nil {
				continue
			}
			checkPath := filepath.Join(dirPath, ".system_generated", "logs", "transcript.jsonl")
			mTime := info.ModTime()
			tp := ""
			if checkInfo, tErr := os.Stat(checkPath); tErr == nil {
				mTime = checkInfo.ModTime()
				tp = checkPath
			}
			record(entry.Name(), mTime, tp)
		}
	}

	// 2. Scan conversations/*.db and .db-wal files
	for _, sub := range []string{
		filepath.Join(".gemini", "antigravity-cli", "conversations"),
		filepath.Join(".gemini", "antigravity", "conversations"),
	} {
		convDir := filepath.Join(profileDir, sub)
		entries, err := os.ReadDir(convDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			var convID string
			switch {
			case strings.HasSuffix(name, ".db"):
				convID = strings.TrimSuffix(name, ".db")
			case strings.HasSuffix(name, ".db-wal"):
				convID = strings.TrimSuffix(name, ".db-wal")
			default:
				continue
			}
			if info, statErr := entry.Info(); statErr == nil && convID != "" {
				record(convID, info.ModTime(), "")
			}
		}
	}

	// 3. Scan history.jsonl entries (attach workspace/display and max timestamp)
	histMap := loadProfileHistory(profileDir)
	for convID, hist := range histMap {
		var t time.Time
		if hist.timestamp > 0 {
			t = time.UnixMilli(hist.timestamp)
		}
		record(convID, t, "")
		if act := activities[convID]; act != nil {
			act.history = hist
		}
	}

	return activities
}

// GetLatestConversationFileInfo returns the ID and modification time of the latest conversation in a profile.
func GetLatestConversationFileInfo(profileName string) (string, time.Time, error) {
	profileDir, err := profile.GetProfileDir(profileName)
	if err != nil {
		return "", time.Time{}, err
	}

	activities := collectProfileConversationActivities(profileDir)
	var latestID string
	var latestTime time.Time
	for _, act := range activities {
		if IsInternalAutomatedSession(act.history.display) {
			continue
		}
		if act.modTime.After(latestTime) || (act.modTime.Equal(latestTime) && latestID == "") {
			latestTime = act.modTime
			latestID = act.convID
		}
	}
	return latestID, latestTime, nil
}

// ResolveExitedConversationID determines the exact conversation ID that was active in an agy run
// that just exited. It prioritizes live per-pane/session context updated during the run, then
// workspace-matched conversations modified after runStartedAt, and finally resumedConvID.
// Returns empty string when no conversation was active or created during the run.
func ResolveExitedConversationID(profileName, workspaceDir, resumedConvID string, runStartedAt time.Time) string {
	profileDir, err := profile.GetProfileDir(profileName)
	if err != nil {
		return resumedConvID
	}

	cutoff := time.Time{}
	if !runStartedAt.IsZero() {
		cutoff = runStartedAt.Add(-2 * time.Second)
	}

	// 1. Live statusline session context (exact conversation_id reported by agy for this pane/session)
	if state, ok := profile.GetSessionContextState(profileDir); ok && state != nil && state.ConversationID != "" {
		if cutoff.IsZero() || !state.UpdatedAt.Before(cutoff) {
			return state.ConversationID
		}
	}

	// 2. Filesystem/DB/history activity during this run
	if !cutoff.IsZero() {
		activities := collectProfileConversationActivities(profileDir)
		var (
			bestMatchedID   string
			bestMatchedTime time.Time
			bestUnknownID   string
			bestUnknownTime time.Time
			bestAnyID       string
			bestAnyTime     time.Time
		)

		for _, act := range activities {
			if act.modTime.Before(cutoff) {
				continue
			}
			if IsInternalAutomatedSession(act.history.display) {
				continue
			}

			sess := parseSessionInfo(profileName, act.convID, act.transcriptPath, act.modTime, act.history)
			if IsInternalAutomatedSession(sess.UserPrompt) {
				continue
			}

			if act.modTime.After(bestAnyTime) {
				bestAnyTime = act.modTime
				bestAnyID = act.convID
			}

			if workspaceDir == "" {
				continue
			}

			if MatchProject(workspaceDir, sess) {
				if act.modTime.After(bestMatchedTime) {
					bestMatchedTime = act.modTime
					bestMatchedID = act.convID
				}
			} else if sess.ProjectPath == "" && (sess.ProjectName == "" || sess.ProjectName == "(Global)") {
				if act.modTime.After(bestUnknownTime) {
					bestUnknownTime = act.modTime
					bestUnknownID = act.convID
				}
			}
		}

		if bestMatchedID != "" {
			return bestMatchedID
		}
		if resumedConvID != "" {
			return resumedConvID
		}
		if bestUnknownID != "" {
			return bestUnknownID
		}
		if workspaceDir == "" && bestAnyID != "" {
			return bestAnyID
		}
		if bestAnyID != "" && len(activities) == 1 {
			return bestAnyID
		}
	}

	// 3. Preserve resumed conversation ID if user exited without creating/updating another
	if resumedConvID != "" {
		return resumedConvID
	}

	return ""
}

// SaveSessionFlags saves preserved CLI flags associated with a conversation ID.
func SaveSessionFlags(convID string, flags []string) error {
	if convID == "" || len(flags) == 0 {
		return nil
	}
	agysDir, err := profile.GetAgysDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(agysDir, 0700); err != nil {
		return err
	}
	filePath := filepath.Join(agysDir, sessionFlagsFilename)

	m := make(map[string][]string)
	data, err := os.ReadFile(filePath)
	if err == nil {
		_ = json.Unmarshal(data, &m)
	}

	m[convID] = flags

	updatedData, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filePath, updatedData, 0600)
}

// GetSessionFlags retrieves saved CLI flags for a given conversation ID.
func GetSessionFlags(convID string) ([]string, error) {
	if convID == "" {
		return nil, nil
	}
	agysDir, err := profile.GetAgysDir()
	if err != nil {
		return nil, err
	}
	filePath := filepath.Join(agysDir, sessionFlagsFilename)
	data, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var m map[string][]string
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m[convID], nil
}
