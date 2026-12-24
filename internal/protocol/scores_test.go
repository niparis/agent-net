package protocol

import "testing"

func TestModelScore(t *testing.T) {
	tests := []struct {
		model     string
		overrides []ModelScore
		score     float64
		source    string
		ok        bool
	}{
		{"deepseek/deepseek-v4.1-flash:max", nil, 32.5, "artificialanalysis", true},
		{"deepseek/deepseek-v4.1-flash:high", nil, 32.5, "artificialanalysis", true},
		{"unknown", nil, 0, "", false},
		{"deepseek/deepseek-v4.1-flash:high", []ModelScore{{Match: "deepseek-v4.1-flash", Score: 45, Source: "owner"}}, 45, "owner", true},
		{"p/model:high", []ModelScore{{Match: "model", Score: 20, Source: "owner"}, {Match: "p/model:high", Score: 50, Source: "owner"}}, 50, "owner", true},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			got, ok := LookupModelScoreWithDefaultEffort(tt.model, "", tt.overrides)
			if ok != tt.ok || got.Score != tt.score || got.Source != tt.source {
				t.Fatalf("got %+v, %v", got, ok)
			}
		})
	}
}

func TestDifficultyFit(t *testing.T) {
	for _, tt := range []struct {
		level string
		want  string
	}{
		{"trivial", "excellent"}, {"simple", "excellent"}, {"normal", "good"}, {"hard", "poor"}, {"very_complex", "denied"},
	} {
		t.Run(tt.level, func(t *testing.T) {
			got, err := DifficultyFit(32, tt.level, nil)
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestScoreNames(t *testing.T) {
	for _, tt := range []struct {
		model string
		score float64
		ok    bool
	}{
		{"openrouter/anthropic/claude-opus-5.5", 48.1, true}, {"claude-opus-5-5-free", 48.1, true}, {"claude-opus-5-5:free", 48.1, true}, {"claude-opus-5-5-0902", 48.1, true}, {"claude-opus-5-5:1017", 48.1, true},
		// An alias names a family, not a version: it gets no score, like any unknown name.
		{"opus", 0, false}, {"sonnet", 0, false}, {"haiku", 0, false},
		{"gpt-6.1-sol-fast", 0, false}, {"gpt-6.1-sol-pro", 0, false}, {"gpt-6.1-sol-ultrafast", 0, false}, {"gpt-6.1-sol-flash", 0, false}, {"gpt-6.1-sol-lite", 0, false},
	} {
		t.Run(tt.model, func(t *testing.T) {
			got, ok := LookupModelScoreWithDefaultEffort(tt.model, "", nil)
			if ok != tt.ok || ok && got.Score != tt.score {
				t.Fatalf("got %+v, %v", got, ok)
			}
		})
	}
}

func TestLooseScorePatternAndVariants(t *testing.T) {
	overrides := []ModelScore{{Match: "terra:high", Score: 42, Source: "owner"}}
	for _, tt := range []struct {
		model string
		want  bool
	}{{"openai/gpt-6.1-terra:high", true}, {"openai/gpt-6.1-terra:low", false}, {"openai/gpt-6.1-terra-fast:high", false}} {
		got, ok := LookupModelScoreWithDefaultEffort(tt.model, "", overrides)
		if tt.want && (!ok || got.Score != 42) {
			t.Errorf("%s did not match override", tt.model)
		}
		if !tt.want && ok {
			got, _ := LookupModelScoreWithDefaultEffort(tt.model, "", overrides)
			if got.Score == 42 {
				t.Errorf("%s matched override", tt.model)
			}
		}
	}
}

func TestScoreEffort(t *testing.T) {
	for _, tt := range []struct {
		model string
		score float64
		ok    bool
	}{
		{"gpt-6.1-terra:high", 42.3, true}, {"gpt-6.1-terra:low", 29.2, true}, {"gpt-6.1-terra", 38.1, true}, {"gpt-6.1-terra:ultra", 51, true}, {"kimi-k3.1-pro", 46, true},
		// agy names the effort after a dash.
		{"gemini-4-argon-high", 50.4, true}, {"claude-opus-5-5-high", 51.7, true}, {"gemini-3.8-flash-low", 22.3, true},
	} {
		t.Run(tt.model, func(t *testing.T) {
			got, ok := LookupModelScoreWithDefaultEffort(tt.model, "", nil)
			if ok != tt.ok || ok && got.Score != tt.score {
				t.Fatalf("got %+v, %v", got, ok)
			}
		})
	}
	if n := len(EmbeddedModelScores()); n != 99 {
		t.Fatalf("got %d scores", n)
	}
}

// The agy Gemini models get their score from the effort the owner asked for,
// whether the effort is a separate field or the id's dash suffix.
func TestAgyGeminiEffortScores(t *testing.T) {
	for _, tt := range []struct {
		model, effort string
		score         float64
	}{
		{"gemini-4-hydrogen", "high", 47}, {"gemini-4-hydrogen-high", "", 47}, {"gemini-4-hydrogen", "xhigh", 50},
		{"gemini-4-neon", "high", 57}, {"gemini-4-neon-medium", "", 51},
		{"gemini-helium", "high", 50}, {"gemini-helium-low", "", 25},
		{"gemini-4-carbon", "low", 50}, {"gemini-4-carbon", "medium", 53}, {"gemini-4-carbon", "high", 55},
	} {
		t.Run(tt.model+":"+tt.effort, func(t *testing.T) {
			got, ok := LookupModelScoreWithDefaultEffort(tt.model, tt.effort, nil)
			if !ok || got.Score != tt.score || got.FallbackEffort != "" {
				t.Fatalf("got %+v, %v; want score %v", got, ok, tt.score)
			}
		})
	}
}

func TestScoreHarnessDefaultEffort(t *testing.T) {
	for _, tt := range []struct {
		effort string
		score  float64
		ok     bool
	}{{"high", 42.3, true}, {"", 38.1, true}, {"max", 51, true}, {"ultra", 51, true}} {
		got, ok := LookupModelScoreWithDefaultEffort("gpt-6.1-terra", tt.effort, nil)
		if ok != tt.ok || ok && got.Score != tt.score {
			t.Errorf("%s: %+v %v", tt.effort, got, ok)
		}
	}
}

func TestOwnerEffortOverrideUsesHarnessDefault(t *testing.T) {
	overrides := []ModelScore{{Match: "gpt-6.1-terra:high", Score: 60, Source: "owner"}}
	got, ok := LookupModelScoreWithDefaultEffort("gpt-6.1-terra", "high", overrides)
	if !ok || got.Score != 60 || got.Source != "owner" {
		t.Fatalf("got %+v %v", got, ok)
	}
}

func TestOwnerEffortOverridesAreSeparate(t *testing.T) {
	overrides := []ModelScore{
		{Match: "claude-sonnet-5-6", Effort: "medium", Score: 49, Source: "owner"},
		{Match: "claude-sonnet-5-6", Effort: "high", Score: 54, Source: "owner"},
		{Match: "claude-sonnet-5-6", Effort: "xhigh", Score: 57, Source: "owner"},
	}
	for _, tt := range []struct {
		model, effort string
		score         float64
	}{
		{"claude-sonnet-5-6", "medium", 49},
		{"claude-sonnet-5-6:medium", "", 49},
		{"claude-sonnet-5-6", "high", 54},
		{"claude-sonnet-5-6:high", "", 54},
		{"claude-sonnet-5-6", "xhigh", 57},
	} {
		t.Run(tt.model+":"+tt.effort, func(t *testing.T) {
			got, ok := LookupModelScoreWithDefaultEffort(tt.model, tt.effort, overrides)
			if !ok || got.Score != tt.score || got.Effort != tt.effort && tt.effort != "" {
				t.Fatalf("got %+v, %v; want %v", got, ok, tt.score)
			}
		})
	}
}

func TestOwnerOverrideWithoutEffortAppliesToEveryEffort(t *testing.T) {
	overrides := []ModelScore{{Match: "claude-sonnet-5-6", Score: 45, Source: "owner"}}
	for _, effort := range []string{"low", "medium", "high", "xhigh"} {
		got, ok := LookupModelScoreWithDefaultEffort("claude-sonnet-5-6", effort, overrides)
		if !ok || got.Score != 45 || got.Source != "owner" {
			t.Errorf("%s: got %+v, %v", effort, got, ok)
		}
	}
}

func TestRegisteredProfileScores(t *testing.T) {
	for _, tt := range []struct {
		model, effort string
		score         float64
	}{
		{"gpt-6.1-terra:high", "", 42.3},
		{"gpt-6-luna:xhigh", "", 0},
		{"openai-codex/gpt-6.1-terra", "", 38.1},
		{"opencode-go/deepseek-v4.1-flash", "", 32.5},
	} {
		got, ok := LookupModelScoreWithDefaultEffort(tt.model, tt.effort, nil)
		if !ok || (tt.score != 0 && got.Score != tt.score) {
			t.Errorf("%s: %+v %v", tt.model, got, ok)
		}
	}
}

func TestScoreProviderPrefixedBaseModel(t *testing.T) {
	// Provider-prefixed model id resolves to base model score
	got, ok := LookupModelScoreWithDefaultEffort("alibaba-token-plan/deepseek-v4.1-flash-1017", "max", nil)
	if !ok || got.Score != 32.5 {
		t.Fatalf("provider-prefixed base model score: got %+v %v, want 32.5", got, ok)
	}

	// Effort fallback to nearest higher effort
	got, ok = LookupModelScoreWithDefaultEffort("alibaba-token-plan/deepseek-v4.1-flash-1017", "high", nil)
	if !ok || got.Score != 32.5 || got.FallbackEffort != "max" {
		t.Fatalf("effort fallback: got %+v %v, want 32.5 via max", got, ok)
	}

	// Falls back to base model deepseek-v4.1-flash when exact build has none
	overrides := []ModelScore{
		{Match: "deepseek-v4.1-flash", Effort: "high", Score: 30, Source: "test"},
	}
	got, ok = LookupModelScoreWithDefaultEffort("alibaba-token-plan/deepseek-v4.1-flash-9999", "high", overrides)
	if !ok || got.Score != 30 {
		t.Fatalf("fallback to base model when build has none: got %+v %v, want 30", got, ok)
	}
}
