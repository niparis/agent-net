package setup

import (
	"os"
	"path/filepath"
	"testing"
)

// The hooks an older agent-net added for `agent-net hint`, next to hooks and
// settings of the owner's own.
const oldHintSettings = `{
  "model": "opus",
  "permissions": {"allow": ["Bash(ls)"]},
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "/old/agent-net hint", "timeout": 2, "if": "Bash(gh pr merge*)"}]},
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "/old/agent-net hint", "timeout": 2, "if": "Bash(gh pr close*)"}]},
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "/old/agent-net hint", "timeout": 2, "if": "Bash(gh workflow run*)"}]}
    ],
    "PostToolUseFailure": [
      {"hooks": [{"type": "command", "command": "\"/My Apps/agent-net\" hint", "timeout": 2}]}
    ],
    "PostToolUse": [
      {"matcher": "Edit", "hooks": [{"type": "command", "command": "/usr/bin/fmt-check"}]},
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "/old/agent-net hint", "timeout": 2}, {"type": "command", "command": "/usr/bin/other hint"}]}
    ],
    "Stop": [
      {"hooks": [{"type": "command", "command": "notify-done"}]}
    ]
  }
}
`

const oldHintSettingsRemoved = `{
  "model": "opus",
  "permissions": {"allow": ["Bash(ls)"]},
  "hooks": {
    "PostToolUse": [
      {"matcher": "Edit", "hooks": [{"type": "command", "command": "/usr/bin/fmt-check"}]},
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "/usr/bin/other hint"}]}
    ],
    "Stop": [
      {"hooks": [{"type": "command", "command": "notify-done"}]}
    ]
  }
}
`

// No claude on PATH: the hook must go even then, and setup adds no hook of its
// own, so the whole file can be compared.
func TestSetupRemovesTheOldHintHook(t *testing.T) {
	f := newFixture(t)
	writeSettings(t, f, oldHintSettings)
	state := filepath.Join(f.home, "cfg", "claude-hint-hook.json")
	os.MkdirAll(filepath.Dir(state), 0o700)
	if err := os.WriteFile(state, []byte(`{"asked":true,"installed":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, Options{Join: f.newJoin(t)})
	if got := readSettingsFile(t, f); !settingsMatch(t, got, oldHintSettingsRemoved) {
		t.Errorf("settings after setup:\n%s", got)
	}
	if _, err := os.Stat(state); err == nil {
		t.Error("state file left")
	}
}
