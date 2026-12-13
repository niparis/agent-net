package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A finished suite is recorded for the session that ran it and the change
// whose test step that session claimed, with the HEAD commit it ran on.
func TestTestRunRecordTiesToTheSessionAndHEAD(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, nil)
	repo := newRepo(t, "garden")
	head, err := gitOut(context.Background(), repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	node := w.d.NodeID()

	info := protocol.SessionInfo{Harness: "claude", NativeID: "run-session", PID: os.Getpid(), Cwd: repo,
		Repo: protocol.RepoInfo{Root: repo, Project: "garden"}}
	sid, err := g.gw.Store().UpsertSession(node, info)
	if err != nil {
		t.Fatal(err)
	}
	w.d.mu.Lock()
	for id, ls := range w.d.sessions {
		if ls.info.PID == os.Getpid() {
			delete(w.d.sessions, id)
		}
	}
	w.d.sessions[sid] = &localSession{sessionID: sid, info: info}
	w.d.mu.Unlock()

	res, err := g.gw.Store().SubmitChange(node, protocol.ChangeSubmitRequest{SessionID: sid, Project: "garden",
		Branch: "feature/run", TargetBranch: "main", BaseCommit: strings.Repeat("0", 40), HeadCommit: head,
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: sid}})
	if err != nil {
		t.Fatal(err)
	}
	change := res.Change.Change.ID
	if _, err := g.gw.Store().ReportStep(node, protocol.StepReportRequest{SessionID: sid, ChangeID: change,
		StepRef: protocol.StepRef{Step: protocol.StepAccept}, Result: protocol.StepResultPass, Commit: head}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.gw.Store().ClaimStep(node, protocol.StepClaimRequest{SessionID: sid, ChangeID: change,
		StepRef: protocol.StepRef{Step: protocol.StepTest}, Commit: head}); err != nil {
		t.Fatal(err)
	}

	lc := cliClient(t, w.node)
	raw := lc.mustCall(protocol.OpTestRun, protocol.TestRun{Command: "run-check", Cwd: repo, ExitCode: 0,
		DurationMS: 1234, StartedAt: time.Now().Unix()})
	var result protocol.TestRunResult
	if err := json.Unmarshal(raw, &result); err != nil || !result.Recorded {
		t.Fatalf("recorded run: %+v %v", result, err)
	}

	db, err := sql.Open("sqlite", "file:"+filepath.Join(g.dir, "gateway.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	eventually(t, "the gateway stores the run", func() bool {
		var command, storedHead, session string
		var revision, exit int
		var ms int64
		err := db.QueryRow(`SELECT command,head_commit,session,revision,exit_code,duration_ms
			FROM delivery_test_runs WHERE change_id=?`, change).Scan(&command, &storedHead, &session, &revision, &exit, &ms)
		return err == nil && command == "run-check" && storedHead == head && session == sid && revision == 1 && exit == 0 && ms == 1234
	})

	if _, err := g.gw.Store().ReportStep(node, protocol.StepReportRequest{SessionID: sid, ChangeID: change,
		StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: head,
		Fields: map[string]string{protocol.FieldSuite: protocol.SuiteChanged, protocol.FieldTestedCommit: head}}); err != nil {
		t.Fatal(err)
	}
	raw = lc.mustCall(protocol.OpTestRun, protocol.TestRun{Command: "run-late", Cwd: repo, ExitCode: 0,
		DurationMS: 10, StartedAt: time.Now().Unix()})
	if err := json.Unmarshal(raw, &result); err != nil || result.Recorded || result.Note != protocol.TestRunNotClaimed {
		t.Fatalf("run after the step passed: %+v %v", result, err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM delivery_test_runs WHERE change_id=?`, change).Scan(&count); err != nil || count != 1 {
		t.Fatalf("runs = %d, want 1: %v", count, err)
	}
}
