package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/settings"
)

func TestWorkerRecipeTextIsFixed(t *testing.T) {
	snap := settings.Snapshot{Values: []settings.Value{
		{Key: "workers.brief_preamble", Level: "repo", Scope: "shop", Value: json.RawMessage(`"Custom worker introduction."`)},
		{Key: "workers.continue_prompt_text", Level: "repo", Scope: "shop", Value: json.RawMessage(`"Finish this task with {{complete_yes}}."`)},
		{Key: "workers.continue_intro_branch", Level: "repo", Scope: "shop", Value: json.RawMessage(`"Inspect the branch carefully."`)},
	}}
	body := WorkerTaskBodyBrief("codex", WorkerBrief{Notes: "task"}, "", "", "", "", "", "sandboxed", "", snap, "shop")
	if !strings.HasPrefix(body, "[agent-net worker brief] Another agent started you") || strings.Contains(body, "Custom worker introduction.") {
		t.Fatalf("brief read a cut row: %s", body)
	}
	if got := WorkerAutoContinueWithSettings(snap, "shop"); strings.Contains(got, "Finish this task") {
		t.Fatalf("auto continue read a cut row: %s", got)
	}
	if got := ContinueIntroWithSettings("idle", "branch", snap, "shop"); strings.Contains(got, "Inspect the branch carefully.") {
		t.Fatalf("continue read a cut row: %s", got)
	}
}

func TestWorkerBriefProtocolTokensAreFixed(t *testing.T) {
	for _, key := range []string{
		"workers.brief_codex_complete",
		"workers.brief_handback",
		"workers.brief_handback_partial",
		"workers.brief_blocked",
		"workers.brief_claude",
		"workers.continue_prompt_text",
	} {
		t.Run(key, func(t *testing.T) {
			raw, ok := settings.FixedDefault(key)
			if !ok {
				t.Fatalf("%s has no fixed value", key)
			}
			for _, token := range []string{"agent_handback", "complete: yes", "complete: no", "complete: false"} {
				if strings.Contains(raw, token) {
					t.Errorf("fixed text contains literal protocol token %q", token)
				}
			}
			for _, body := range []string{
				renderWorkerText(settings.Snapshot{}, key, settings.Where{}),
				WorkerAutoContinueWithSettings(settings.Snapshot{}, "shop"),
				WorkerTaskBodyBrief("claude", WorkerBrief{Notes: "task"}, "", "", "", "", "", "sandboxed", "", settings.Snapshot{}, "shop"),
			} {
				if strings.Contains(body, "{{") {
					t.Errorf("unrendered slot in %s: %s", key, body)
				}
			}
		})
	}
}

// The brief tells a worker to run only its own tests when another owner runs
// the project's test step. The owner of that step decides whether the line is
// there; the caller's own step gets no line.
func TestWorkerBriefTestScopeFollowsTestStepOwner(t *testing.T) {
	const line = "\n- Tests: run only the tests that cover your change, the way the project's AGENTS.md says. The delivery test step and CI run the full suites, so do not run them yourself: no full suite, no wider run, no repeat or load run. Run one test command at a time."
	for _, tc := range []struct {
		name        string
		project     string
		assignments []settings.DeliveryAssignment
		want        bool
	}{
		{"merger owns the test step", "shop", []settings.DeliveryAssignment{{Project: "shop", Step: StepTest, Node: "/delivery/merger", Kind: "tests"}}, true},
		{"a node owns the test step", "shop", []settings.DeliveryAssignment{{Project: "shop", Step: StepTest, Node: "tenebrae", Kind: "tests"}}, true},
		{"caller owns the test step", "shop", []settings.DeliveryAssignment{{Project: "shop", Step: StepTest, Node: "/delivery/caller", Kind: "tests"}}, false},
		{"no assignment", "shop", nil, false},
		{"another project owns the test step", "shop", []settings.DeliveryAssignment{{Project: "other", Step: StepTest, Node: "/delivery/merger", Kind: "tests"}}, false},
	} {
		snap := settings.Snapshot{DeliveryPipelineCutover: true, DeliveryAssignments: tc.assignments}
		for _, harness := range []string{"claude", "codex", "opencode", "pi", "agy"} {
			t.Run(tc.name+"/"+harness, func(t *testing.T) {
				body := WorkerTaskBodyBrief(harness, WorkerBrief{Notes: "do work"}, "", "", "", "", "", "sandboxed", "", snap, tc.project)
				if got := strings.Contains(body, line); got != tc.want {
					t.Fatalf("test scope line present = %t, want %t: %s", got, tc.want, body)
				}
				if tc.want && strings.Index(body, line) > strings.Index(body, "\n- If you are blocked") {
					t.Fatalf("test scope line comes after the blocked line: %s", body)
				}
			})
		}
	}
}

func TestWorkerBriefTestScopeTextIsFixed(t *testing.T) {
	snap := settings.Snapshot{DeliveryPipelineCutover: true,
		DeliveryAssignments: []settings.DeliveryAssignment{{Project: "shop", Step: StepTest, Node: "/delivery/merger", Kind: "tests"}},
		Values:              []settings.Value{{Key: "workers.brief_tests", Level: "repo", Scope: "shop", Value: json.RawMessage(`"Run only your own tests."`)}}}
	body := WorkerTaskBodyBrief("claude", WorkerBrief{Notes: "task"}, "", "", "", "", "", "sandboxed", "", snap, "shop")
	if strings.Contains(body, "\n- Run only your own tests.\n") {
		t.Fatalf("repo text for the test scope line was used: %s", body)
	}
	if !strings.Contains(body, "Tests: run only the tests that cover your change, the way the project's AGENTS.md says.") {
		t.Fatalf("fixed test scope line missing: %s", body)
	}
}

// A brief for another repo must not carry agent-net's own test procedure: its
// script, Go's flags, or -race. That repo's AGENTS.md names its own commands.
func TestWorkerBriefForOtherRepoNamesNoAgentNetTestProcedure(t *testing.T) {
	snap := settings.Snapshot{DeliveryPipelineCutover: true,
		DeliveryAssignments: []settings.DeliveryAssignment{{Project: "uadd3", Step: StepTest, Node: "/delivery/merger", Kind: "tests"}}}
	body := WorkerTaskBodyBrief("claude", WorkerBrief{Notes: "task"}, "/tmp/worktree", "agent-net/w_test", "", "", "", "sandboxed", "", snap, "uadd3")
	if !strings.Contains(body, "Tests: run only the tests that cover your change, the way the project's AGENTS.md says.") {
		t.Fatalf("test scope line missing: %s", body)
	}
	for _, procedure := range []string{"scripts/test-changed.sh", "-race", "--run"} {
		if strings.Contains(body, procedure) {
			t.Errorf("brief for another repo names %q: %s", procedure, body)
		}
	}
}
