package setup

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/niparis/agent-net/internal/daemon"
)

// Older versions added a Claude Code hook that ran `agent-net hint`. The
// command is gone, and its "unknown command" exit code 2 makes Claude Code
// block the tool call, so setup, uninstall and the daemon's start take the
// hook out of the settings file.

const hintStepName = "claude hint hook"

// hintStatePath is where those versions recorded the settings file they wrote.
func hintStatePath() string { return filepath.Join(daemon.ConfigDir(), "claude-hint-hook.json") }

func isHintCommand(cmd string) bool { return isOurCommand(cmd, "hint") }

// dropHintHook returns the settings files it took the hook out of.
func dropHintHook() (changed []string, err error) {
	var st struct {
		Settings string `json:"settings_path"`
	}
	if b, err := os.ReadFile(hintStatePath()); err == nil {
		json.Unmarshal(b, &st)
	}
	paths := []string{claudeSettingsPath()}
	if st.Settings != "" && !slices.Contains(paths, st.Settings) {
		paths = append(paths, st.Settings)
	}
	for _, path := range paths {
		doc, err := readSettings(path)
		if errors.Is(err, errNotJSON) {
			continue // the owner's broken file is left alone
		}
		if err != nil {
			return changed, err
		}
		removed, err := withoutHooks(doc, isHintCommand)
		if err != nil {
			return changed, err
		}
		if !removed {
			continue
		}
		if err := atomicWrite(path, doc.encode(), 0o644); err != nil {
			return changed, err
		}
		changed = append(changed, path)
	}
	if err := os.Remove(hintStatePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return changed, err
	}
	return changed, nil
}

// RemoveHintHook is dropHintHook for the daemon's start, which runs after an
// upgrade even when no setup does.
func RemoveHintHook(logf func(format string, args ...any)) {
	changed, err := dropHintHook()
	for _, path := range changed {
		logf("%s: removed from %s", hintStepName, displayPath(path))
	}
	if err != nil {
		logf("%s: could not remove it: %v", hintStepName, err)
	}
}

// removeHintHook prints nothing on a machine that never had the hook.
func (r *runner) removeHintHook() {
	changed, err := dropHintHook()
	for _, path := range changed {
		r.step(hintStepName, "removed from "+displayPath(path), nil)
	}
	if err != nil {
		r.step(hintStepName, "", err)
	}
}
