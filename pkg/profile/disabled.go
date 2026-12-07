package profile

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const disabledFilename = "disabled.json"

var disabledMu sync.RWMutex

// GetDisabledFilePath returns the absolute path to ~/.agys/disabled.json.
func GetDisabledFilePath() (string, error) {
	agysDir, err := GetAgysDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(agysDir, disabledFilename), nil
}

// GetAllDisabled loads the set of disabled profile names from disk.
func GetAllDisabled() (map[string]bool, error) {
	disabledMu.RLock()
	defer disabledMu.RUnlock()

	var disabled map[string]bool

	err := WithFileLock(context.Background(), func() error {
		filePath, err := GetDisabledFilePath()
		if err != nil {
			return err
		}
		disabled, err = readDisabledMapLocked(filePath)
		return err
	})
	if err != nil {
		return nil, err
	}
	return disabled, nil
}

func readDisabledMapLocked(filePath string) (map[string]bool, error) {
	data, err := os.ReadFile(filePath)
	if os.IsNotExist(err) {
		return make(map[string]bool), nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read disabled profiles file: %w", err)
	}

	if len(strings.TrimSpace(string(data))) == 0 {
		return make(map[string]bool), nil
	}

	var raw map[string]bool
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse disabled profiles file: %w", err)
	}
	out := make(map[string]bool)
	for name, isDis := range raw {
		if isDis {
			out[name] = true
		}
	}
	return out, nil
}

func updateDisabledMap(mutate func(m map[string]bool) bool) error {
	disabledMu.Lock()
	defer disabledMu.Unlock()

	return WithFileLock(context.Background(), func() error {
		filePath, err := GetDisabledFilePath()
		if err != nil {
			return err
		}

		agysDir, err := GetAgysDir()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(agysDir, 0700); err != nil {
			return fmt.Errorf("failed to create agys directory: %w", err)
		}

		m, err := readDisabledMapLocked(filePath)
		if err != nil {
			return err
		}
		if !mutate(m) {
			return nil
		}

		encoded, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to encode disabled profiles: %w", err)
		}
		return WriteFileAtomic(filePath, append(encoded, '\n'), 0600)
	})
}

// IsDisabled reports whether profileName is currently disabled.
func IsDisabled(profileName string) bool {
	if profileName == "" || IsAuto(profileName) {
		return false
	}
	disabled, err := GetAllDisabled()
	if err != nil {
		return false
	}
	return disabled[profileName]
}

// DisabledProfileError returns the standard user-facing error for a disabled profile.
func DisabledProfileError(profileName string) error {
	return fmt.Errorf("profile %q is disabled. Run `agys enable %s` to re-enable it", profileName, profileName)
}

// SetDisabled enables or disables an existing profile.
// When disabling the currently active default profile, it also unsets the default profile.
func SetDisabled(profileName string, disabled bool) error {
	if IsAuto(profileName) {
		return fmt.Errorf("cannot change enabled state for reserved keyword %q", profileName)
	}

	exists, _, err := Exists(profileName)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("profile %q does not exist", profileName)
	}

	if err := updateDisabledMap(func(m map[string]bool) bool {
		if disabled {
			if m[profileName] {
				return false
			}
			m[profileName] = true
			return true
		}
		if !m[profileName] {
			return false
		}
		delete(m, profileName)
		return true
	}); err != nil {
		return err
	}

	if disabled {
		if current, err := GetCurrentRaw(); err == nil && current == profileName {
			_ = UnsetCurrent()
		}
	}
	return nil
}

// ListEnabled returns a sorted slice of profile names that are not disabled.
func ListEnabled() ([]string, error) {
	all, err := List()
	if err != nil {
		return nil, err
	}
	disabled, err := GetAllDisabled()
	if err != nil {
		return all, nil
	}
	enabled := make([]string, 0, len(all))
	for _, p := range all {
		if !disabled[p] {
			enabled = append(enabled, p)
		}
	}
	return enabled, nil
}

func clearDisabledProfile(profileName string) {
	_ = updateDisabledMap(func(m map[string]bool) bool {
		if !m[profileName] {
			return false
		}
		delete(m, profileName)
		return true
	})
}

func renameDisabledProfile(oldName, newName string) {
	_ = updateDisabledMap(func(m map[string]bool) bool {
		if !m[oldName] {
			return false
		}
		delete(m, oldName)
		m[newName] = true
		return true
	})
}
