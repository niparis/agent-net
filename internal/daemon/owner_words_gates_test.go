package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/gateway"
	"github.com/niparis/agent-net/internal/protocol"
)

// approvalRig is a change that waits for the owner's approval to merge: its
// caller and the chief of staff are on one machine and a merger is on another.
type approvalRig struct {
	g             *testGateway
	n             *node
	chiefID       string
	local, merger *localClient
	mergerID      string
	change, head  string
}

func newApprovalRig(t *testing.T) approvalRig {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	other := startNode(t, g, nodeOpts{cmdline: "pi"})
	// Network level: a repo setting applies only once the gateway has charted
	// the repository, which this rig does not wait for.
	if _, err := g.gw.Store().WriteSettings([]gateway.SettingsChange{{Key: "delivery.merge_authority", Level: "network", Scope: "network", Value: json.RawMessage(`"ask"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	_, wt := deliveryWorktree(t)
	caller, _ := helloDelivery(t, n, "caller", wt, "claude-opus-5-5")
	var submitted protocol.ChangeSubmitResult
	if err := json.Unmarshal(caller.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", TargetBranch: "main"}), &submitted); err != nil {
		t.Fatal(err)
	}
	_, chiefID := helloDelivery(t, n, "chief", t.TempDir(), "claude-opus-5-5")
	local, _ := helloDelivery(t, n, "local-merger", t.TempDir(), "gpt-5.5")
	merger, mergerID := helloDelivery(t, other, "merger", t.TempDir(), "gpt-5.5")
	return approvalRig{g: g, n: n, chiefID: chiefID, local: local, merger: merger, mergerID: mergerID,
		change: submitted.Change.Change.ID, head: submitted.Change.Change.HeadCommit}
}

// approve is agent_step_report on the owner approval step with a quote.
func (r approvalRig) approve(lc *localClient, words string) error {
	_, err := lc.call(protocol.OpStepReport, map[string]any{"change": r.change, "step": protocol.StepApprove, "for": protocol.StepMerge,
		"commit": r.head, "result": protocol.StepResultPass, "owner_words": words})
	return err
}

// The owner approves in the chief's chat. A merger on another machine records
// the approval with that quote: the evidence is the owner's, and it names the
// merger that reported and the chat where the words were typed.
func TestOwnerApprovalTypedToTheChiefPassesTheApproveStep(t *testing.T) {
	r := newApprovalRig(t)
	words := "yes, merge the login fix now"
	r.n.d.rememberOwnerPrompt(r.chiefID, words)
	eventually(t, "the gateway has the words", func() bool {
		found, err := r.g.gw.Store().FindOwnerWords(words)
		return err == nil && found.Found
	})
	if err := r.approve(r.merger, words); err != nil {
		t.Fatalf("approval with the owner's words: %v", err)
	}
	got := findChanges(t, r.merger, protocol.ChangesFindArgs{Change: r.change})
	var evidence []protocol.Evidence
	for _, st := range got.Items[0].Steps {
		if st.Step == protocol.StepApprove && st.State == protocol.StepStatePassed {
			evidence = append(evidence, *st.Evidence)
		}
	}
	if len(evidence) != 1 || evidence[0].By != protocol.EvidenceByOwner || evidence[0].ReportedBy != r.mergerID ||
		evidence[0].Fields[protocol.FieldOwnerWordsSession] != r.chiefID {
		t.Fatalf("approval evidence: %+v", evidence)
	}
}

// Words this daemon reads only when they are needed, such as text typed while a
// turn ran, reach the gateway before the report that quotes them.
func TestStepReportSendsTheOwnerWordsAheadOfTheReport(t *testing.T) {
	r := newApprovalRig(t)
	words := "yes, merge the login fix now"
	now := r.n.d.ownerPromptNow()
	r.n.d.keepOwnerPrompt(r.chiefID, ownerPrompt{at: now, text: words}, now)
	if err := r.approve(r.local, words); err != nil {
		t.Fatalf("approval with words only this machine has: %v", err)
	}
}

// Words the owner typed to the chief pass the gates that once looked only in
// the CTO chat.
func TestOwnerWordsTypedToTheChiefPassTheCTOGates(t *testing.T) {
	r := newCTOPermissionRig(t)
	ctx := context.Background()
	_, chiefID := helloPi(t, r.n, "chief", t.TempDir(), false)
	r.n.d.rememberOwnerPrompt(chiefID, "ok: let garden merge its PRs, protect the fixture provider and resume the stuck loop")

	if _, err := r.ctoApply(map[string]any{"rules": []string{"Bash(gh pr merge:*)"}, "targets": []string{r.name}, "owner_words": "let garden merge its PRs"}); err != nil {
		t.Fatalf("permission_apply: %v", err)
	}

	raw := json.RawMessage(`{"area":"protected_providers","protected_providers":["fixture"],"reason":"test","owner_words":"protect the fixture provider"}`)
	if _, err := r.n.d.runCTOTool(ctx, "settings_change", raw); err != nil {
		t.Fatalf("owner-only setting: %v", err)
	}

	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.g.dir, "gateway.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO agent_loops(node,paused) VALUES('stuck',1)`); err != nil {
		t.Fatal(err)
	}
	raw = json.RawMessage(`{"area":"operator","method":"loop_resume","arguments":{"node":"stuck","owner_words":"resume the stuck loop"}}`)
	if _, err := r.n.d.runCTOTool(ctx, "settings_change", raw); err != nil {
		t.Fatalf("loop_resume: %v", err)
	}
}

// A gateway that cannot be asked is not the same answer as words the owner
// never typed: they may have typed them on another machine.
func TestCTOOwnerWordsSayWhenTheGatewayCannotBeAsked(t *testing.T) {
	r := newQueuedRig(t)
	r.setCTONative(t, "cto-native")
	r.d.cfg.testGatewayCall = nil
	_, err := r.d.claimedOwnerWords(context.Background(), "forge cleanup rule")
	if err == nil || !strings.Contains(err.Error(), "gateway could not be asked") || strings.Contains(err.Error(), "was not found in what the owner typed") {
		t.Fatalf("want the gateway error, got %v", err)
	}
}

// A worker cannot approve its own change, and cannot use a step report to test
// for the owner's words.
func TestStepReportOwnerWordsRefusedForWorkers(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	lc, sid := helloDelivery(t, n, "np-worker", t.TempDir(), "claude-opus-5-5")
	n.d.rememberOwnerPrompt(sid, "yes, merge the login fix now")
	n.d.mu.Lock()
	for _, ls := range n.d.sessions {
		if ls.sessionID == sid {
			ls.info.Worker = &protocol.WorkerInfo{ID: "w_1", Owner: "s_caller"}
		}
	}
	n.d.mu.Unlock()
	_, err := lc.call(protocol.OpStepReport, map[string]any{"change": "ch_1", "step": protocol.StepApprove, "for": protocol.StepMerge,
		"commit": strings.Repeat("a", 40), "result": protocol.StepResultPass, "owner_words": "merge the login fix"})
	if err == nil || !strings.Contains(err.Error(), "worker") {
		t.Fatalf("a worker's owner approval: %v", err)
	}
	if got := f.frames(protocol.FrameStepReport); len(got) != 0 {
		t.Fatalf("a worker's report reached the gateway: %s", got)
	}
}
