package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestFindSessionReturnsOneRow(t *testing.T) {
	s, c := newTestStore(t)
	ids := findFixture(t, s, c)
	page, err := s.FindSessions(protocol.SessionsFindRequest{Session: ids["s01"]})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || strings.Contains(string(raw), `"session":`) {
		t.Fatalf("duplicate session: %s", raw)
	}
}

func TestCompactHandbackDropsChecklist(t *testing.T) {
	notice := "[agent-net worker notice]\nstatus: done\nchange: ch_test\n\n" + protocol.ReportMarker + "\nworker report\n\n" + protocol.ChecklistMarker + " inspect\nReport the accept step of ch_test\n"
	step := "[agent-net step task]\nchange: ch_test\ncontract:\n  inspect"
	got, ok := compactHandback(step, notice)
	if !ok || !strings.Contains(got, "worker report") || !strings.Contains(got, "contract:") || strings.Contains(got, protocol.ChecklistMarker) || strings.Contains(got, "Report the accept step") {
		t.Fatalf("combined: %s", got)
	}
}

func bloatTasks(t *testing.T, outside bool) (*deliveryRig, []nodeTaskTarget) {
	t.Helper()
	r := newDeliveryRig(t)
	if _, err := r.s.db.Exec(`INSERT INTO projects(node_id,path,name,added_at,checked_at,graph_excluded) VALUES(?,'/code/demo','demo',0,0,2)`, r.a); err != nil {
		t.Fatal(err)
	}
	if outside {
		if _, err := r.s.db.Exec(`UPDATE sessions SET repo_project='outside',repo_id='outside',harness='codex' WHERE id=?`, r.caller); err != nil {
			t.Fatal(err)
		}
	}
	quietDispatch(t, r)
	q := r.workerSubmit("feature/bloat", commitA)
	q.Done = []string{"First outcome", "Second outcome", "Third outcome", "Fourth outcome", "Fifth outcome"}
	c := r.submit(r.a, q).Change.Change
	if _, err := r.s.db.Exec(`DELETE FROM delivery_step_tasks WHERE change_id=?`, c.ID); err != nil {
		t.Fatal(err)
	}
	var targets []nodeTaskTarget
	for _, step := range []string{"accept", "review"} {
		if _, err := r.s.db.Exec(`INSERT INTO delivery_step_tasks(change_id,revision,step,for_step,after_merge,owner_node,created_at) VALUES(?,1,?,'',0,'/caller',0)`, c.ID, step); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, nodeTaskTarget{id: c.ID, revision: 1, ref: protocol.StepRef{Step: step}, owner: "/caller", session: r.caller})
	}
	return r, targets
}

func TestBatchAcceptReviewDeduplicatesInstructions(t *testing.T) {
	r, targets := bloatTasks(t, true)
	// The caller wrote the done list, so its batch carries none. The
	// dedupe applies to a session that did not write the brief.
	for i := range targets {
		targets[i].session = r.sonnet
	}
	m, err := r.s.storeStepTaskMessagesInternal(targets, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("batch bytes: %d", len(m.Body))
	for _, phrase := range []string{"check each:", "Report with agent_step_report."} {
		if n := strings.Count(m.Body, phrase); n != 1 {
			t.Errorf("%q appears %d times in %s", phrase, n, m.Body)
		}
	}
}

func TestMessageSizeScenario(t *testing.T) {
	r, targets := bloatTasks(t, true)
	m, err := r.s.storeStepTaskMessagesInternal(targets, true)
	if err != nil {
		t.Fatal(err)
	}
	notice := protocol.FormatWorkerNotice(protocol.WorkerNotice{Status: "done", Session: r.worker, Harness: "claude", Project: "demo", Host: "fixture", Worktree: "/tmp/fixture", Change: targets[0].id}, strings.Repeat("Report of the completed work. ", 34)+"\ncomplete: yes")
	combined, ok := compactHandback(m.Body, notice)
	if !ok {
		t.Fatal("hand-back did not combine")
	}
	s, c := newTestStore(t)
	ids := findFixture(t, s, c)
	page, err := s.FindSessions(protocol.SessionsFindRequest{Session: ids["s01"]})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SIZE combined=%d sessions_find=%d", len(combined), len(raw))
	if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
		m.Body = strings.NewReplacer(targets[0].id, "ch_fixture", r.worker, "s_fixture").Replace(combined)
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "worker-handback.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStandaloneDoneNoticeKeepsChecklist(t *testing.T) {
	notice := protocol.FormatWorkerNotice(protocol.WorkerNotice{Status: "done", Change: "ch_fixture"}, "worker report")
	if !strings.Contains(notice, protocol.ChecklistMarker) {
		t.Fatalf("standalone notice: %s", notice)
	}
}
