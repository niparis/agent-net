package protocol

import (
	"github.com/niparis/agent-net/internal/settings"
	"strings"
	"testing"
)

func TestWorkerBriefCarriesTheCharterAfterTheProjectRules(t *testing.T) {
	charter := "Charter of cogforge\npurpose: careful.\naccepts: generic endpoints."
	body := WorkerTaskBodyBrief("opencode", WorkerBrief{Notes: "fix the tests"}, "/state/wt", "agent-net/w1", "", "Use the project rules.", charter, WorkersSandboxed, "", settings.Snapshot{}, "")
	rules := strings.Index(body, "Project rules for workers\n\nUse the project rules.")
	got := strings.Index(body, charter)
	task := strings.Index(body, "\n\nTask:\nfix the tests")
	if rules < 0 || got < 0 || task < 0 {
		t.Fatalf("brief:\n%s", body)
	}
	if !(rules < got && got < task) {
		t.Fatalf("the charter is not between the project rules and the task:\n%s", body)
	}
	if !strings.Contains(body, "permissions: NOT sandboxed") {
		t.Fatalf("permissions missing:\n%s", body)
	}
	// A node without a charter adds nothing.
	plain := WorkerTaskBodyBrief("opencode", WorkerBrief{Notes: "x"}, "", "", "", "rules", "", "", "", settings.Snapshot{}, "")
	if strings.Contains(plain, "Charter of") {
		t.Fatalf("an empty charter added text:\n%s", plain)
	}
}

func TestAgyWorkerBriefCommitInstruction(t *testing.T) {
	body := WorkerTaskBodyBrief("agy", WorkerBrief{Notes: "work"}, "/tmp/wt", "agent-net/w1", "", "", "", "", "", settings.Snapshot{}, "")
	// The daemon commits an agy worker's work, so the brief must not also ask
	// the worker to commit.
	if !strings.Contains(body, "daemon commits your work") || strings.Contains(body, "Commit your work with") {
		t.Fatalf("contradictory agy brief: %s", body)
	}
}
