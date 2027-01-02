package profile

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ReadSettingsModel reads the "model" field from the newest settings.json across all product variants (cli, ide, antigravity).
func ReadSettingsModel(profileDir string) string {
	candidatePaths := []string{
		filepath.Join(profileDir, ".gemini", "antigravity-cli", "settings.json"),
		filepath.Join(profileDir, ".gemini", "antigravity", "settings.json"),
		filepath.Join(profileDir, ".gemini", "antigravity-ide", "settings.json"),
	}
	var latestModel string
	var latestMod time.Time
	for _, sPath := range candidatePaths {
		if info, err := os.Stat(sPath); err == nil {
			if info.ModTime().After(latestMod) {
				if data, err := os.ReadFile(sPath); err == nil {
					var settings struct {
						Model string `json:"model"`
					}
					if err := json.Unmarshal(data, &settings); err == nil && settings.Model != "" {
						latestModel = strings.TrimSpace(settings.Model)
						latestMod = info.ModTime()
					}
				}
			}
		}
	}
	return latestModel
}

// SyncModelToSettings updates the "model" field in settings.json to match the active model (and effort variant),
// preventing startup flicker and avoiding stale downgrades such as overwriting XHigh with base IDs.
func SyncModelToSettings(profileDir, modelName string) {
	if profileDir == "" || modelName == "" {
		return
	}
	targetBase, targetEffort := SplitModelAndEffort(modelName)
	candidatePaths := []string{
		filepath.Join(profileDir, ".gemini", "antigravity-cli", "settings.json"),
		filepath.Join(profileDir, ".gemini", "antigravity", "settings.json"),
		filepath.Join(profileDir, ".gemini", "antigravity-ide", "settings.json"),
	}
	for _, sPath := range candidatePaths {
		data, err := os.ReadFile(sPath)
		if err != nil {
			continue
		}
		var settings map[string]interface{}
		if err := json.Unmarshal(data, &settings); err != nil {
			continue
		}
		currModel, _ := settings["model"].(string)
		currBase, currEffort := SplitModelAndEffort(currModel)
		if currBase == targetBase {
			// Skip if effort matches, or if incoming modelName has no explicit effort and current settings already tracks one
			if currEffort == targetEffort || (targetEffort == "" && currEffort != "") {
				continue
			}
		}
		settings["model"] = modelName
		out, err := json.MarshalIndent(settings, "", "  ")
		if err == nil {
			_ = WriteFileAtomic(sPath, []byte(string(out)+"\n"), 0600)
		}
	}
}

// NormalizeModelName converts a display name (e.g. "Claude Opus 4.6 (Thinking)", "Gemini 4 Hydrogen (XHigh)")
// or effort-suffixed API ID (e.g. "gemini-4-hydrogen-xhigh") into a lowercase, hyphenated base API ID
// (e.g. "claude-opus-4-6-thinking", "gemini-4-hydrogen").
func NormalizeModelName(displayName string) string {
	base, _ := SplitModelAndEffort(displayName)
	return base
}

// ResolveActiveModelAndEffort resolves both the canonical base model and effective reasoning effort for a profile.
// Precedence: explicit CLI args > .active_model / .active_effort caches > settings.json > default latest Gemini.
func ResolveActiveModelAndEffort(profileDir, explicitModel, explicitEffort string) (string, string) {
	resolvedModel := ""
	embeddedEffort := ""

	trimmedModel := strings.TrimSpace(explicitModel)
	if trimmedModel != "" && trimmedModel != "gemini" {
		if aliasTarget := ResolveModelAlias(trimmedModel); aliasTarget != "" {
			resolvedModel = aliasTarget
		} else {
			resolvedModel, embeddedEffort = SplitModelAndEffort(trimmedModel)
		}
	}

	if resolvedModel == "" && profileDir != "" {
		if data, err := os.ReadFile(filepath.Join(profileDir, ".active_model")); err == nil {
			if m := strings.TrimSpace(string(data)); m != "" && m != "auto" && m != "latest" && m != "gemini" {
				resolvedModel, embeddedEffort = SplitModelAndEffort(m)
			}
		}
		if resolvedModel == "" {
			if sModel := ReadSettingsModel(profileDir); sModel != "" && sModel != "auto" && sModel != "latest" && sModel != "gemini" {
				resolvedModel, embeddedEffort = SplitModelAndEffort(sModel)
			}
		} else if embeddedEffort == "" {
			// If .active_model only stored the base ID, check if settings.json carries an effort variant (e.g. "(XHigh)") for the same model
			if sModel := ReadSettingsModel(profileDir); sModel != "" {
				sBase, sEff := SplitModelAndEffort(sModel)
				if sBase == resolvedModel && sEff != "" {
					embeddedEffort = sEff
				}
			}
		}
	}

	latestFlash := GetLatestGeminiModel()
	if resolvedModel != "" && resolvedModel != "gemini" {
		// Auto-upgrade superseded Gemini Flash models only when no explicit non-alias model was requested
		if trimmedModel == "" || trimmedModel == "auto" || trimmedModel == "latest" || trimmedModel == "gemini" {
			if vCached, ok := ExtractGeminiVersion(resolvedModel); ok && strings.Contains(resolvedModel, "flash") {
				if vLatest, okLatest := ExtractGeminiVersion(latestFlash); okLatest {
					if vLatest.GreaterThan(vCached) {
						if profileDir != "" {
							_ = WriteFileAtomic(filepath.Join(profileDir, ".active_model"), []byte(latestFlash), 0600)
							SyncModelToSettings(profileDir, latestFlash)
						}
						resolvedModel = latestFlash
					}
				}
			}
		}
	} else {
		resolvedModel = latestFlash
	}

	var resolvedEffort string
	if strings.TrimSpace(explicitEffort) != "" {
		resolvedEffort = strings.ToLower(strings.TrimSpace(explicitEffort))
	} else {
		modelInputForEffort := resolvedModel
		if trimmedModel != "" && trimmedModel != "auto" && trimmedModel != "latest" && trimmedModel != "gemini" && trimmedModel != "flash" && trimmedModel != "hydrogen" && trimmedModel != "pro" {
			modelInputForEffort = trimmedModel
		} else if embeddedEffort != "" {
			modelInputForEffort = FormatModelWithEffort(resolvedModel, embeddedEffort)
		}
		resolvedEffort = ResolveActiveEffort(profileDir, modelInputForEffort, "")
	}

	return resolvedModel, resolvedEffort
}

// ResolveActiveModel returns the active base model for a profile: explicit arg > .active_model > settings.json > default latest Gemini.
func ResolveActiveModel(profileDir, modelName string) string {
	model, _ := ResolveActiveModelAndEffort(profileDir, modelName, "")
	return model
}

var transcriptModelSelectionRegex = regexp.MustCompile("The user changed setting `Model Selection` from .+? to ([^.\n\r]+)\\.")

func transcriptModelMatches(transcriptBase, activeBase string) bool {
	if transcriptBase == "" || activeBase == "" {
		return false
	}
	if transcriptBase == activeBase {
		return true
	}
	if !IsOrchestratorModel(activeBase) {
		return false
	}
	tier := strings.TrimPrefix(activeBase, "orchestrator")
	tier = strings.TrimLeft(tier, "- ")
	if tier == "" {
		return IsGeminiModel(transcriptBase) || IsOrchestratorModel(transcriptBase)
	}
	return strings.Contains(transcriptBase, tier)
}

func modelAllowsEffortDisplay(model string) bool {
	return ModelSupportsEffort(model) || IsOrchestratorModel(model)
}

func clampEffortForDisplay(baseModel, effort string) string {
	eff := strings.ToLower(strings.TrimSpace(effort))
	if eff == "" || !modelAllowsEffortDisplay(baseModel) {
		return ""
	}
	if IsOrchestratorModel(baseModel) {
		tier := strings.TrimLeft(strings.TrimPrefix(strings.ToLower(baseModel), "orchestrator"), "- ")
		if tier != "" {
			return ClampEffortForModel("gemini-4-"+tier, eff)
		}
		if IsValidEffort(eff) {
			return eff
		}
		return DefaultGeminiEffort
	}
	return ClampEffortForModel(baseModel, eff)
}

// ResolveEffortFromTranscript scans a conversation's transcript.jsonl for the latest
// USER_SETTINGS_CHANGE Model Selection entry compatible with activeModel and returns its effort.
func ResolveEffortFromTranscript(profileDir, convID, activeModel string) string {
	if profileDir == "" || convID == "" || !modelAllowsEffortDisplay(activeModel) {
		return ""
	}
	activeBase, _ := SplitModelAndEffort(activeModel)

	for _, subDir := range []string{"antigravity-cli", "antigravity", "antigravity-ide"} {
		tPath := filepath.Join(profileDir, ".gemini", subDir, "brain", convID, ".system_generated", "logs", "transcript.jsonl")
		f, err := os.Open(tPath)
		if err != nil {
			continue
		}

		var latestEffort string
		reader := bufio.NewReaderSize(f, 64*1024)
		for {
			line, readErr := reader.ReadBytes('\n')
			if len(line) > 0 && bytes.Contains(line, []byte("Model Selection")) {
				var item struct {
					Content string `json:"content"`
				}
				text := string(line)
				if json.Unmarshal(line, &item) == nil && item.Content != "" {
					text = item.Content
				}
				if matches := transcriptModelSelectionRegex.FindAllStringSubmatch(text, -1); len(matches) > 0 {
					for _, m := range matches {
						if len(m) < 2 {
							continue
						}
						tBase, tEff := SplitModelAndEffort(strings.TrimSpace(m[1]))
						if tEff != "" && transcriptModelMatches(tBase, activeBase) {
							latestEffort = clampEffortForDisplay(activeBase, tEff)
						}
					}
				}
			}
			if readErr != nil {
				break
			}
		}
		_ = f.Close()
		if latestEffort != "" {
			return latestEffort
		}
	}
	return ""
}

func readOrchestratorSettingsEffort(settings map[string]interface{}, baseModel string) string {
	if !IsOrchestratorModel(baseModel) {
		return ""
	}
	orchRaw, ok := settings["orchestrator"].(map[string]interface{})
	if !ok || len(orchRaw) == 0 {
		return ""
	}
	// Check planner first (primary reasoning model for Orchestrator), then other sub-roles.
	for _, key := range []string{"planner", "architect", "executor", "model"} {
		if val, ok := orchRaw[key].(string); ok && strings.TrimSpace(val) != "" {
			if _, eff := SplitModelAndEffort(val); eff != "" {
				return clampEffortForDisplay(baseModel, eff)
			}
		}
	}
	return ""
}

func readProfileOrchestratorEffort(profileDir, baseModel string) string {
	if profileDir == "" || !IsOrchestratorModel(baseModel) {
		return ""
	}
	for _, subDir := range []string{"antigravity-cli", "antigravity", "antigravity-ide"} {
		sPath := filepath.Join(profileDir, ".gemini", subDir, "settings.json")
		if sData, err := os.ReadFile(sPath); err == nil {
			var settings map[string]interface{}
			if json.Unmarshal(sData, &settings) == nil {
				if orchEff := readOrchestratorSettingsEffort(settings, baseModel); orchEff != "" {
					return orchEff
				}
			}
		}
	}
	return ""
}

// ResolveActiveEffort resolves the active reasoning effort for a profile and model.
// Precedence: explicitEffort > embedded effort in modelName > matching settings.json["model"] / orchestrator.planner > matching .active_model > settings.json["effort"|"reasoning_effort"] > model-consistent .active_effort > default high.
func ResolveActiveEffort(profileDir, modelName, explicitEffort string) string {
	if eff := strings.ToLower(strings.TrimSpace(explicitEffort)); eff != "" {
		return eff
	}

	baseModel, embeddedFromArg := SplitModelAndEffort(modelName)
	if !modelAllowsEffortDisplay(baseModel) {
		return ""
	}
	if embeddedFromArg != "" {
		return clampEffortForDisplay(baseModel, embeddedFromArg)
	}

	if profileDir != "" {
		var settingsEffort string
		var settingsModelBase string
		if sModel := ReadSettingsModel(profileDir); sModel != "" {
			sBase, sEff := SplitModelAndEffort(sModel)
			settingsModelBase = sBase
			if sEff != "" && (baseModel == "" || sBase == baseModel) {
				return clampEffortForDisplay(baseModel, sEff)
			}
		}

		// Read settings.json for orchestrator role config (e.g. orchestrator.planner = "Gemini 4 Neon (High)")
		// and explicit effort keys before falling back to untagged .active_effort cache.
		for _, subDir := range []string{"antigravity-cli", "antigravity", "antigravity-ide"} {
			sPath := filepath.Join(profileDir, ".gemini", subDir, "settings.json")
			if sData, err := os.ReadFile(sPath); err == nil {
				var settings map[string]interface{}
				if json.Unmarshal(sData, &settings) == nil {
					if orchEff := readOrchestratorSettingsEffort(settings, baseModel); orchEff != "" {
						return orchEff
					}
					if settingsEffort == "" {
						if eff, ok := settings["effort"].(string); ok && eff != "" {
							settingsEffort = clampEffortForDisplay(baseModel, eff)
						} else if eff, ok := settings["reasoning_effort"].(string); ok && eff != "" {
							settingsEffort = clampEffortForDisplay(baseModel, eff)
						}
					}
				}
			}
		}

		var activeModelBase string
		if data, err := os.ReadFile(filepath.Join(profileDir, ".active_model")); err == nil {
			mBase, mEff := SplitModelAndEffort(string(data))
			activeModelBase = mBase
			if mEff != "" && (baseModel == "" || mBase == baseModel) {
				return clampEffortForDisplay(baseModel, mEff)
			}
		}

		if settingsEffort != "" {
			return settingsEffort
		}

		// Only trust .active_effort when it belongs to the same base model (not stale from another model).
		modelMatchesCache := (activeModelBase == "" || activeModelBase == baseModel) &&
			(settingsModelBase == "" || activeModelBase != "" || settingsModelBase == baseModel)
		if modelMatchesCache {
			if data, err := os.ReadFile(filepath.Join(profileDir, ".active_effort")); err == nil {
				if eff := strings.ToLower(strings.TrimSpace(string(data))); eff != "" {
					return clampEffortForDisplay(baseModel, eff)
				}
			}
		}
	}

	return clampEffortForDisplay(baseModel, DefaultGeminiEffort)
}
