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
		{"deepseek/deepseek-v4.1-flash:max", nil, 40, "artificialanalysis", true},
		{"deepseek/deepseek-v4.1-flash:high", nil, 37, "artificialanalysis", true},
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
		{"openrouter/anthropic/claude-opus-5.5", 45, true}, {"claude-opus-5-5-free", 45, true}, {"claude-opus-5-5:free", 45, true}, {"claude-opus-5-5-0902", 45, true}, {"claude-opus-5-5:1017", 45, true},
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
		{"gpt-6.1-terra:high", 38, true}, {"gpt-6.1-terra:low", 25, true}, {"gpt-6.1-terra", 34, true}, {"gpt-6.1-terra:ultra", 47, true}, {"kimi-k3.1-pro", 43, true},
		// agy names the effort after a dash.
		{"gemini-4-carbon-high", 55, true}, {"claude-opus-5-5-high", 48, true}, {"gemini-4-hydrogen-low", 22, true},
	} {
		t.Run(tt.model, func(t *testing.T) {
			got, ok := LookupModelScoreWithDefaultEffort(tt.model, "", nil)
			if ok != tt.ok || ok && got.Score != tt.score {
				t.Fatalf("got %+v, %v", got, ok)
			}
		})
	}
	if n := len(EmbeddedModelScores()); n != 123 {
		t.Fatalf("got %d scores", n)
	}
}

func TestMuseEmberProfileScore(t *testing.T) {
	got, ok := LookupModelScoreWithDefaultEffort("muse-ember-1.1-xhigh", "", nil)
	if !ok || got.Score != 36 || got.Effort != "xhigh" {
		t.Fatalf("got %+v, %v; want xhigh score 36", got, ok)
	}
}

// The agy Gemini models get their score from the effort the owner asked for,
// whether the effort is a separate field or the id's dash suffix.
func TestAgyGeminiEffortScores(t *testing.T) {
	for _, tt := range []struct {
		model, effort string
		score         float64
	}{
		{"gemini-4-hydrogen", "high", 47}, {"gemini-4-hydrogen-high", "", 47}, {"gemini-4-hydrogen", "xhigh", 51},
		{"gemini-4-neon", "high", 57}, {"gemini-4-neon-medium", "", 51},
		{"gemini-helium", "high", 50}, {"gemini-helium-low", "", 25}, {"gemini-helium", "minimal", 21},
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
	}{{"high", 38, true}, {"", 34, true}, {"max", 47, true}, {"ultra", 47, true}} {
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
		{"gpt-6.1-terra:high", "", 38},
		{"gpt-6-luna:xhigh", "", 21},
		{"openai-codex/gpt-6.1-terra", "", 34},
		{"opencode-go/deepseek-v4.1-flash", "max", 40},
		{"claude-sonnet-5-6", "max", 59},
		{"claude-opus-5-6", "max", 65},
		{"claude-haiku-5-5", "low", 17},
		{"gemini-4-neon", "xhigh", 59},
		{"gemini-helium", "minimal", 21},
		{"deepseek-v4.1-flash-1214", "high", 37},
		{"gpt-6.1-sol", "", 46.1},
		{"glm-5.3", "", 23.1},
		{"composer-2.5", "", 0},
	} {
		got, ok := LookupModelScoreWithDefaultEffort(tt.model, tt.effort, nil)
		if (tt.score == 0 && ok) || (tt.score != 0 && (!ok || got.Score != tt.score)) {
			t.Errorf("%s: %+v %v", tt.model, got, ok)
		}
	}
}

func TestDeepSeekCurrentAndSnapshotScores(t *testing.T) {
	for _, tt := range []struct {
		model, effort string
		score         float64
	}{
		{"deepseek-v4.1-flash", "max", 40},
		{"deepseek-v4.1-flash-1214", "high", 37},
		{"deepseek-v4.1-flash-1214", "low", 35},
		{"deepseek-v4.1-flash-1017", "max", 31},
	} {
		got, ok := LookupModelScoreWithDefaultEffort(tt.model, tt.effort, nil)
		if !ok || got.Score != tt.score {
			t.Errorf("%s:%s: got %+v, %v; want %v", tt.model, tt.effort, got, ok, tt.score)
		}
	}
}

func TestScoreProviderPrefixedBaseModel(t *testing.T) {
	// Provider-prefixed model id resolves to base model score
	got, ok := LookupModelScoreWithDefaultEffort("alibaba-token-plan/deepseek-v4.1-flash-1214", "max", nil)
	if !ok || got.Score != 40 {
		t.Fatalf("provider-prefixed base model score: got %+v %v, want 40", got, ok)
	}

	// High effort uses its own Artificial Analysis score.
	got, ok = LookupModelScoreWithDefaultEffort("alibaba-token-plan/deepseek-v4.1-flash-1214", "high", nil)
	if !ok || got.Score != 37 || got.FallbackEffort != "" {
		t.Fatalf("high effort score: got %+v %v, want 37 without fallback", got, ok)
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

func TestScoreVersionNumbersMustMatch(t *testing.T) {
	for _, tt := range []struct {
		model, effort string
		wantOK        bool
		wantMatch     string
		wantScore     float64
		wantFallback  string
	}{
		{"claude-sonnet-5-6", "high", true, "claude-sonnet-5-6", 54, ""},
		{"claude-opus-5-6", "high", true, "claude-opus-5-6", 61, ""},
		{"claude-opus-5-6-high", "", true, "claude-opus-5-6", 61, ""},
		{"claude-sonnet-9-9", "high", false, "", 0, ""},
		{"claude-sonnet-5-5", "high", true, "claude-sonnet-5-5", 38, ""},
		{"claude-opus-5-5", "high", true, "claude-opus-5-5", 48, ""},
		// DeepSeek 1214 has high (37), max (40), and low (35), so xhigh falls back to high.
		{"deepseek-v4.1-flash-1214-xhigh", "", true, "deepseek-v4-1-flash", 37, "high"},
		// Mistral Large 4 only has high (24), so low falls back to high.
		{"mistral-large-4-low", "", true, "mistral-large-4", 24, "high"},
		// Cursor LegacyModel() appends :<effort> onto an id that already carries -<effort>.
		{"mistral-large-4-low:low", "low", true, "mistral-large-4", 24, "high"},
		{"claude-opus-5-6-high:high", "high", true, "claude-opus-5-6", 61, ""},
		// Order and count of numbers must match too.
		{"claude-sonnet-9-9", "high", false, "", 0, ""},
		{"gemini-helium-99", "high", false, "", 0, ""},
		{"gpt-9.9-sol", "high", false, "", 0, ""},
	} {
		t.Run(tt.model+":"+tt.effort, func(t *testing.T) {
			got, ok := LookupModelScoreWithDefaultEffort(tt.model, tt.effort, nil)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v (got %+v), want %v", ok, got, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if got.Match != tt.wantMatch || got.Score != tt.wantScore || got.FallbackEffort != tt.wantFallback {
				t.Fatalf("got %+v, want match=%q score=%v fallback=%q", got, tt.wantMatch, tt.wantScore, tt.wantFallback)
			}
		})
	}
}

func TestSplitScoreLevelAndExactVersionOverrides(t *testing.T) {
	for _, tt := range []struct {
		in, wantBase, wantLevel string
	}{
		{"claude-opus-5-6-high", "claude-opus-5-6", "high"},
		{"claude-opus-5-6-high:high", "claude-opus-5-6", "high"},
		{"claude-opus-5-6-high:medium", "claude-opus-5-6", "medium"},
		{"glm-5p3-high", "glm-5p3", "high"},
		{"kimi-k3-high", "kimi-k3", "high"},
		{"openrouter/anthropic/claude-opus-5.5-high", "openrouter/anthropic/claude-opus-5.5", "high"},
		{"gpt-max", "gpt-max", ""},
		{"vendor/-high", "vendor/-high", ""},
	} {
		base, level := splitScoreLevel(tt.in)
		if base != tt.wantBase || level != tt.wantLevel {
			t.Errorf("splitScoreLevel(%q) = (%q, %q), want (%q, %q)", tt.in, base, level, tt.wantBase, tt.wantLevel)
		}
	}

	if got := scoreName("glm-5p3-high"); got != "glm-5-3" {
		t.Errorf("scoreName(glm-5p3-high) = %q, want glm-5-3", got)
	}
	if got := scoreName("claude-opus-5-6-high"); got != "claude-opus-5-6" {
		t.Errorf("scoreName(claude-opus-5-6-high) = %q, want claude-opus-5-6", got)
	}
	if got := scoreName("kimi-k3-high"); got != "kimi-k3" {
		t.Errorf("scoreName(kimi-k3-high) = %q, want kimi-k3", got)
	}

	// Exact version overrides match dash-suffixed and "p"-dotted spellings.
	overrides := []ModelScore{
		{Match: "claude-opus-5-6", Effort: "high", Score: 61, Source: "test"},
		{Match: "glm-5-3", Effort: "high", Score: 29, Source: "test"},
		{Match: "kimi-k3", Effort: "high", Score: 33, Source: "test"},
		{Match: "claude-sonnet-5-5", Effort: "high", Score: 38, Source: "test"},
	}
	for _, tt := range []struct {
		model, effort string
		wantOK        bool
		wantMatch     string
		wantScore     float64
	}{
		{"claude-opus-5-6-high", "", true, "claude-opus-5-6", 61},
		{"claude-opus-5-6-high:high", "high", true, "claude-opus-5-6", 61},
		{"glm-5p3-high", "", true, "glm-5-3", 29},
		{"glm-5p3-high:high", "high", true, "glm-5-3", 29},
		{"kimi-k3-high", "", true, "kimi-k3", 33},
		{"claude-sonnet-5-6", "high", true, "claude-sonnet-5-6", 54},
		{"claude-sonnet-9-9", "high", false, "", 0},
	} {
		t.Run("override:"+tt.model, func(t *testing.T) {
			got, ok := LookupModelScoreWithDefaultEffort(tt.model, tt.effort, overrides)
			if ok != tt.wantOK || (tt.wantOK && (got.Match != tt.wantMatch || got.Score != tt.wantScore || got.FallbackEffort != "")) {
				t.Fatalf("got %+v, %v; want ok=%v match=%q score=%v", got, ok, tt.wantOK, tt.wantMatch, tt.wantScore)
			}
		})
	}
}

func TestModelScoresForVersionMismatch(t *testing.T) {
	if got := ModelScoresFor("claude-sonnet-5-6", nil); len(got) != 5 {
		t.Fatalf("claude-sonnet-5-6 got %+v, want 5 current effort entries", got)
	}
	if got := ModelScoresFor("claude-opus-5-6-high", nil); len(got) != 5 {
		t.Fatalf("claude-opus-5-6-high got %+v, want 5 current effort entries", got)
	}
	if got := ModelScoresFor("claude-sonnet-9-9", nil); len(got) != 0 {
		t.Fatalf("claude-sonnet-9-9 got %+v, want none", got)
	}
	if got := ModelScoresFor("muse-ember-1-1-xhigh", nil); len(got) != 3 {
		t.Fatalf("muse-ember-1-1-xhigh got %+v, want 3 muse-ember-1-1 entries", got)
	}
	if got := ModelScoresFor("mistral-large-4-low", nil); len(got) != 1 || got[0].Effort != "high" || got[0].Score != 24 {
		t.Fatalf("mistral-large-4-low got %+v, want [{high 24}]", got)
	}
	if got := ModelScoresFor("claude-sonnet-5-5", nil); len(got) != 5 {
		t.Fatalf("claude-sonnet-5-5 got %+v, want 5 entries", got)
	}
}

// GPT-6.2 Sol has its own Artificial Analysis scores, one per effort.
func TestGPT62SolCurrentScores(t *testing.T) {
	for _, tt := range []struct {
		effort string
		score  float64
	}{{"low", 36}, {"medium", 48}, {"high", 51}, {"xhigh", 52}, {"max", 54}} {
		got, ok := LookupModelScoreWithDefaultEffort("gpt-6.2-sol", tt.effort, nil)
		if !ok || got.Score != tt.score || got.FallbackEffort != "" {
			t.Errorf("gpt-6.2-sol:%s: got %+v, %v; want %v", tt.effort, got, ok, tt.score)
		}
	}
}

// Artificial Analysis stopped showing a score for these models, so a refresh
// removed them. A model keeps its last known score when AA stops showing one,
// so every name the v0.6.217 table had still has rows.
func TestDroppedModelsKeepLastKnownScores(t *testing.T) {
	got, ok := LookupModelScoreWithDefaultEffort("gpt-6.1-sol", "medium", nil)
	if !ok || got.Score != 46.1 || got.FallbackEffort != "" {
		t.Fatalf("gpt-6.1-sol:medium got %+v, %v; want 46.1", got, ok)
	}
	have := map[string]bool{}
	for _, s := range EmbeddedModelScores() {
		have[s.Match] = true
	}
	for _, name := range []string{
		"claude-fable-5-1", "deepseek-v4-pro", "gemini-3-5-flash-lite", "gemini-3-8-flash",
		"gemini-4-argon", "glm-5-3", "gpt-6-1-sol", "gpt-6-astra", "granite-4-2-3b",
		"inkling", "inkling-small", "k2-horizon-375b-a23b", "kimi-k3", "ling-3-1-flash-1019",
		"mimo-v2-6-flash", "minimax-m3", "minimax-m3-1-flash", "mistral-large-4-preview",
		"mistral-small-4", "muse-spark-1-3", "muse-spark-open", "nemotron-3-5-lightning",
		"nvidia-nemotron-3-nano-4b", "nvidia-nemotron-3-ultra-550b-a55b", "qwen3-8-27b", "qwen3-8-max",
	} {
		if !have[name] {
			t.Errorf("%s has no score row", name)
		}
	}
}
