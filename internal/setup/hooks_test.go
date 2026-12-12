package setup

import (
	"encoding/json"
	"strings"
	"testing"
)

// hookGroupOf is one group of the hooks object, as hooksOfFile decodes it.
type hookGroupOf = struct {
	Matcher string `json:"matcher"`
	Hooks   []struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
		If      string `json:"if"`
	} `json:"hooks"`
}

// withCommand keeps the groups whose first command ends with suffix.
func withCommand(groups []hookGroupOf, suffix string) []hookGroupOf {
	var out []hookGroupOf
	for _, g := range groups {
		if len(g.Hooks) > 0 && strings.HasSuffix(g.Hooks[0].Command, suffix) {
			out = append(out, g)
		}
	}
	return out
}

// allHooksOfFile decodes the hooks object of the settings file, with every hook.
func allHooksOfFile(t *testing.T, f *fixture) map[string][]struct {
	Matcher string `json:"matcher"`
	Hooks   []struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
		If      string `json:"if"`
	} `json:"hooks"`
} {
	t.Helper()
	var doc struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
				If      string `json:"if"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(readSettingsFile(t, f)), &doc); err != nil {
		t.Fatalf("settings: %v\n%s", err, readSettingsFile(t, f))
	}
	return doc.Hooks
}

// hooksOfFile is allHooksOfFile without the always-on urgent hook, which every
// setup run adds to PostToolUse and PostToolUseFailure. The other hook tests
// count their own groups there.
func hooksOfFile(t *testing.T, f *fixture) map[string][]hookGroupOf {
	t.Helper()
	out := map[string][]hookGroupOf{}
	for event, groups := range allHooksOfFile(t, f) {
		for _, g := range groups {
			if len(withCommand([]hookGroupOf{g}, " urgent-hook")) == 0 {
				out[event] = append(out[event], g)
			}
		}
	}
	return out
}
