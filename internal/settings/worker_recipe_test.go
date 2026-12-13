package settings_test

import (
	"strings"
	"testing"

	. "github.com/niparis/agent-net/internal/settings"
)

func TestWorkerRecipeDefinitions(t *testing.T) {
	kept := map[string]string{
		"workers.sandbox_level":   `"sandboxed"`,
		"workers.idle_timeout":    `"60m"`,
		"workers.max_per_machine": `12`,
		"workers.cpu_target":      `75`,
		"workers.memory_reserve":  `1610612736`,
	}
	fixed := map[string]string{
		"workers.isolation_minimum":    `"git-default"`,
		"workers.max_age":              `"4h"`,
		"workers.caller_gone_grace":    `"10m"`,
		"workers.queue_timeout":        `"2h"`,
		"workers.cpu_hot":              `95.0`,
		"workers.memory_reserve_min":   `1610612736`,
		"workers.memory_reserve_share": `0.1`,
		"workers.cost_default_ram":     `629145600`,
		"workers.cost_default_cores":   `1.0`,
		"workers.cost_history_limit":   `20`,
		"workers.start_gap":            `"6s"`,
		"workers.auto_continue":        `true`,
		"workers.auto_continue_max":    `2`,
	}
	recipe := Standard()
	snap := Snapshot{}
	for key, want := range kept {
		def, ok := recipe.Definition(key)
		if !ok || !def.Live {
			t.Errorf("%s missing or not live", key)
			continue
		}
		got, err := snap.Resolve(key, Where{})
		if err != nil || string(got.Value) != want {
			t.Errorf("%s = %s, want %s (%v)", key, got.Value, want, err)
		}
	}
	for key, want := range fixed {
		got, ok := FixedDefault(key)
		if !ok || got != want {
			t.Errorf("%s = %s, want %s", key, got, want)
		}
		if _, ok := recipe.Definition(key); ok {
			t.Errorf("%s is still a setting", key)
		}
	}
	for _, key := range []string{"workers.brief_preamble", "workers.brief_task", "workers.brief_no_delegation", "workers.brief_tests", "workers.brief_handback", "workers.brief_handback_partial", "workers.brief_blocked", "workers.brief_approval", "workers.brief_codex_tools", "workers.brief_codex_final", "workers.brief_codex_complete", "workers.brief_codex_blocked", "workers.brief_claude", "workers.continue_prompt_text", "workers.continue_intro", "workers.continue_intro_branch", "workers.continue_intro_folder", "workers.continue_intro_empty"} {
		if got, ok := FixedDefault(key); !ok || strings.TrimSpace(got) == "" {
			t.Errorf("%s missing or empty", key)
		}
	}
}

func TestOwnerScopedRuleTextRejectsRunAndSessionLevels(t *testing.T) {
	source := string(StandardYAML())
	start := strings.Index(source, "  - key: delivery.handback_check\n")
	if start < 0 {
		t.Fatal("missing definition")
	}
	end := strings.Index(source[start+4:], "  - key:")
	if end < 0 {
		t.Fatal("missing following definition")
	}
	end += start + 4
	for _, level := range []string{"run", "session"} {
		changed := source[:start] + strings.Replace(source[start:end], "levels: [network, repo]", "levels: [network, "+level+"]", 1) + source[end:]
		if _, err := Load([]byte(changed)); err == nil {
			t.Errorf("accepted owner-controlled text at %s level", level)
		}
	}
}

func TestWorkerProtocolLiteralsStayOutOfRecipe(t *testing.T) {
	raw := string(StandardYAML())
	for _, token := range []string{"agent_handback", "complete: yes", "complete: no", "complete: false"} {
		if strings.Contains(raw, token) {
			t.Errorf("recipe contains protocol token %q", token)
		}
	}
}
