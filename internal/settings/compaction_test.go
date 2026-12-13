package settings

import (
	"encoding/json"
	"testing"
)

func TestCompactionSettingsDefaults(t *testing.T) {
	s := Snapshot{}
	if got := s.Int("sessions.compaction_threshold_percent", Where{}); got != 80 {
		t.Fatalf("threshold default=%d, want 80", got)
	}
	if !s.Bool("sessions.idle_compaction", Where{}) || s.Int("sessions.idle_compaction_min_tokens", Where{}) != 200000 {
		t.Fatal("idle compaction secondary controls missing")
	}
	// Claude Code keeps its prompt cache for an hour; a 5-minute default
	// would compact every Claude session after 4.5 minutes idle.
	if got := s.Map("sessions.cache_window_seconds", Where{}); got["anthropic"] != 3600 || got["default"] != 300 {
		t.Fatalf("cache window default=%v, want anthropic 3600 and default 300", got)
	}
	for _, key := range []string{"sessions.compaction_threshold_percent"} {
		d, ok := DefinitionFor(key)
		if !ok || d.Kind != "advice" || !d.Live {
			t.Fatalf("%s must apply immediately for CTO", key)
		}
	}
	for _, key := range []string{"sessions.cache_window_seconds", "sessions.idle_compaction", "sessions.idle_compaction_min_tokens"} {
		if _, ok := FixedDefault(key); !ok {
			t.Fatalf("%s must be a fixed value", key)
		}
	}
	d, _ := DefinitionFor("sessions.compaction_threshold_percent")
	for _, level := range []string{"network", "repo", "agent"} {
		found := false
		for _, l := range d.Levels {
			found = found || l == level
		}
		if !found {
			t.Fatalf("threshold has no %s level: %v", level, d.Levels)
		}
	}
	if _, ok := DefinitionFor("sessions.idle_compaction_after"); ok {
		t.Fatal("sessions.idle_compaction_after still exists")
	}
}

func TestCompactionThresholdRepoAndAgentOverride(t *testing.T) {
	s := Snapshot{
		Values: []Value{
			{Key: "sessions.compaction_threshold_percent", Level: "network", Scope: "network", Value: json.RawMessage("70")},
			{Key: "sessions.compaction_threshold_percent", Level: "repo", Scope: "shop", Value: json.RawMessage("55")},
			{Key: "sessions.compaction_threshold_percent", Level: "agent", Scope: "reviewer", Value: json.RawMessage("50")},
		},
		RepoAgents: map[string]string{"shop": "reviewer"},
	}
	for _, tc := range []struct {
		name  string
		where Where
		want  int
	}{
		{"network", Where{}, 70},
		{"repo", Where{Repo: "shop", Agent: "other"}, 55},
		{"agent", Where{Agent: "reviewer"}, 50},
		{"repo derives its agent", Where{Repo: "shop"}, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.Int("sessions.compaction_threshold_percent", tc.where); got != tc.want {
				t.Fatalf("threshold=%d, want %d", got, tc.want)
			}
		})
	}
}

func TestCacheWindowMapIsFixed(t *testing.T) {
	raw, ok := FixedDefault("sessions.cache_window_seconds")
	if !ok {
		t.Fatal("sessions.cache_window_seconds is not a fixed value")
	}
	var windows map[string]int64
	if err := json.Unmarshal([]byte(raw), &windows); err != nil {
		t.Fatal(err)
	}
	if windows["anthropic"] != 3600 || windows["default"] != 300 {
		t.Fatalf("cache window fixed value=%v", windows)
	}
	s := Snapshot{Values: []Value{{Key: "sessions.cache_window_seconds", Level: "network", Scope: "network", Value: json.RawMessage(`{"anthropic":600}`)}}}
	if got := s.Map("sessions.cache_window_seconds", Where{}); got["anthropic"] != 3600 {
		t.Fatalf("cut map read a stored row: %v", got)
	}
}
