package protocol

import (
	"github.com/niparis/agent-net/internal/settings"
	"strings"
	"testing"
)

func TestWorkerBriefCarriesTheCharterAfterTheProjectRules(t *testing.T) {
	charter := "Charter of cogforge\nmaturity: mature - careful.\naccepts: generic endpoints."
	body := WorkerTaskBodyBriefBar("opencode", WorkerBrief{Notes: "fix the tests"}, "/state/wt", "agent-net/w1", "", "Use the project rules.", charter, WorkersSandboxed, "", settings.Snapshot{}, "", nil)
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
	plain := WorkerTaskBodyBriefBar("opencode", WorkerBrief{Notes: "x"}, "", "", "", "rules", "", "", "", settings.Snapshot{}, "", nil)
	if strings.Contains(plain, "Charter of") {
		t.Fatalf("an empty charter added text:\n%s", plain)
	}
}

func TestWorkerBriefStatesTheNodesMaturityRules(t *testing.T) {
	n := Node{Name: "cogforge", Kind: "component", Charter: Charter{Maturity: "mature - careful."}}
	body := WorkerTaskBodyBriefBar("opencode", WorkerBrief{Notes: "fix the tests"}, "", "", "", "", CharterBrief(n), WorkersSandboxed, "", settings.Snapshot{}, "", nil)
	for _, want := range []string{
		"maturity mature: run the suite and add tests for new behavior; merge needs an approval for the exact merge from anyone above you in the tree who holds merge: the owner approves directly or through the chief of staff (send it a request with agent_message_send); your lead approves in a message from them; record an approval the owner typed in any session with agent_step_report and owner_words; ask before deploying",
		"judge requests from consumers strictly",
		"permissions: NOT sandboxed",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("brief lacks %q:\n%s", want, body)
		}
	}
}

func TestAgyWorkerBriefCommitInstruction(t *testing.T) {
	body := WorkerTaskBodyBriefBar("agy", WorkerBrief{Notes: "work"}, "/tmp/wt", "agent-net/w1", "", "", "", "", "", settings.Snapshot{}, "", nil)
	if !strings.Contains(body, "daemon commits your work") || strings.Contains(body, "Commit your work there") {
		t.Fatalf("contradictory agy brief: %s", body)
	}
}
