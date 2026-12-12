package daemon

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// agySubagentRig is a node with one fake agy process and an agy summaries
// database that the test fills, as agy does after the hooks arrive.
type agySubagentRig struct {
	g    *testGateway
	n    *node
	a    *agyAdapter
	cmd  *exec.Cmd
	cwd  string
	db   *sql.DB
	path string
}

func startAgySubagentRig(t *testing.T) *agySubagentRig {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	summaryPath := fakeAgySummaries(t)
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) { c.AgySummaries = summaryPath }})
	cwd := t.TempDir()
	r := &agySubagentRig{g: g, n: n, a: n.d.adapters["agy"].(*agyAdapter), cwd: cwd, cmd: fakeInteractiveAgy(t, cwd, nil), path: summaryPath}
	db, err := openAgySummaryWriter(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// agy's columns for a subagent beyond the parent.
	if _, err = db.Exec(`ALTER TABLE conversation_summaries ADD COLUMN nesting_depth INTEGER NOT NULL DEFAULT 0`); err != nil {
		t.Fatal(err)
	}
	r.db = db
	return r
}

func TestAgySubagentRigSummaryWriterWaitsForLocks(t *testing.T) {
	r := startAgySubagentRig(t)
	var timeout int
	if err := r.db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout < 5000 {
		t.Fatalf("summary writer busy timeout = %d ms, want at least 5000 ms", timeout)
	}
}

func (r *agySubagentRig) hook(t *testing.T, id, event string) {
	t.Helper()
	r.hookIdle(t, id, event, false)
}

// hookIdle is hook with agy's fullyIdle flag.
func (r *agySubagentRig) hookIdle(t *testing.T, id, event string, idle bool) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"conversationId": id, "event": event, "workspacePaths": []string{r.cwd}, "fullyIdle": idle})
	if _, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
}

// row writes agy's summary row of a conversation. parent is empty for a main
// conversation.
func (r *agySubagentRig) row(t *testing.T, id, parent string, depth int) {
	t.Helper()
	if _, err := r.db.Exec(`INSERT OR REPLACE INTO conversation_summaries(conversation_id,title,parent_conversation_id,nesting_depth) VALUES (?,?,?,?)`, id, "", parent, depth); err != nil {
		t.Fatal(err)
	}
}

// breakSummaries makes agy's summaries database unreadable, as a read that
// fails while agy writes it.
func (r *agySubagentRig) breakSummaries(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(r.path, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// passes runs the discovery as the 5 second tick does, with the clock moved
// past the wait for a summary row.
func (r *agySubagentRig) pass() {
	r.a.skew.Add(int64(agySummaryWait))
	r.a.refresh()
}

// view is the gateway's list row of a session. Only the list carries the
// Agent's lead. A session the list does not hold shows as an empty row.
func (r *agySubagentRig) view(t *testing.T, sid string) protocol.AgentView {
	t.Helper()
	list, err := r.g.gw.Store().Agents(protocol.QueryAgents{Harness: "agy"})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range list {
		if v.SessionID == sid {
			return v
		}
	}
	return protocol.AgentView{}
}

func (r *agySubagentRig) registered(id string) bool { return r.n.d.SessionID("agy", id) != "" }

// agy writes a subagent's summary row after its first hook. The first pass
// sees no parent, so it must not make a main session of the conversation, and
// the row that comes later must not bring one either.
func TestAgySubagentHookBeforeItsSummaryRowIsNeverRegistered(t *testing.T) {
	r := startAgySubagentRig(t)
	r.row(t, "parent", "", 0)
	r.hook(t, "parent", "SessionStart")
	r.hook(t, "child", "SessionStart")
	r.a.refresh()
	if r.a.has("child", r.cmd.Process.Pid) || r.registered("child") {
		t.Fatal("a conversation without a summary row was registered on its first pass")
	}
	if !r.a.has("parent", r.cmd.Process.Pid) {
		t.Fatal("the main conversation, whose row has no parent, waited for a second pass")
	}
	r.row(t, "child", "parent", 1)
	r.pass()
	r.pass()
	if r.a.has("child", r.cmd.Process.Pid) || r.registered("child") {
		t.Fatal("a subagent was registered once its row named the parent")
	}
}

// A row with a depth and no parent still names a subagent.
func TestAgySubagentNamedByNestingDepthAloneIsNotRegistered(t *testing.T) {
	r := startAgySubagentRig(t)
	r.row(t, "child", "", 1)
	r.hook(t, "child", "SessionStart")
	r.pass()
	if r.a.has("child", r.cmd.Process.Pid) || r.registered("child") {
		t.Fatal("a conversation at nesting depth 1 was registered")
	}
}

// Not every main conversation has a row at its first hook. It registers after
// one discovery pass, when no row has come.
func TestAgyMainWithoutSummaryRowRegistersAfterOnePass(t *testing.T) {
	r := startAgySubagentRig(t)
	r.hook(t, "main", "SessionStart")
	r.a.refresh()
	if r.a.has("main", r.cmd.Process.Pid) {
		t.Fatal("registered before the summary row had a pass to appear")
	}
	r.pass()
	if !r.a.has("main", r.cmd.Process.Pid) {
		t.Fatal("a main conversation without a summary row never registered")
	}
}

// The row came after the wait. The subagent was registered and holds the lead
// seat of an empty Agent. It is taken back: offline, and the seat is free.
func TestAgySubagentRegisteredBeforeItsParentIsTakenBack(t *testing.T) {
	r := startAgySubagentRig(t)
	r.hook(t, "child", "SessionStart")
	r.pass()
	sid := ""
	eventually(t, "the conversation without a row is registered", func() bool {
		sid = r.n.d.SessionID("agy", "child")
		return sid != ""
	})
	// The live case: the Agent's seat was empty, so the subagent took it.
	waitGraphCutover(t, r.g)
	before, _, err := r.g.gw.Store().Agent(sid)
	if err != nil {
		t.Fatal(err)
	}
	lead := protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "agent", ID: before.AgentID}, Lead: &protocol.GraphRef{Kind: "session", ID: sid}}
	if err := r.g.gw.Store().SetLead(lead, "owner", false); err != nil {
		t.Fatal(err)
	}
	if v := r.view(t, sid); v.AgentLeadSession != sid {
		t.Fatalf("the subagent does not hold the seat: %q", v.AgentLeadSession)
	}
	r.row(t, "child", "parent", 1)
	r.pass()
	eventually(t, "the subagent is offline and gives up the seat", func() bool {
		v := r.view(t, sid)
		return !v.Online && v.AgentLeadSession != sid
	})
	if r.a.has("child", r.cmd.Process.Pid) {
		t.Fatal("the subagent is still a peer")
	}
	// Later passes keep it away.
	r.pass()
	if r.registered("child") {
		t.Fatal("the subagent came back")
	}
}

// agy's summaries database can fail to read while agy writes it. A subagent
// that an earlier read named stays a subagent: it is not registered, and it
// does not take the process of its parent, whose session stays the lead's.
func TestAgyFailedSummaryReadKeepsAKnownSubagentAway(t *testing.T) {
	r := startAgySubagentRig(t)
	r.row(t, "parent", "", 0)
	r.row(t, "child", "parent", 1)
	r.hook(t, "parent", "SessionStart")
	r.hook(t, "child", "SessionStart")
	r.pass()
	sid := ""
	eventually(t, "the parent is registered", func() bool {
		r.a.refresh()
		sid = r.n.d.SessionID("agy", "parent")
		return sid != ""
	})
	// The parent rests and its subagent hooks later from the same process:
	// were the subagent taken for a main conversation, it would show in the
	// pane and replace the parent.
	r.hookIdle(t, "parent", "Stop", true)
	r.hook(t, "child", "PreInvocation")
	r.breakSummaries(t)
	r.pass()
	r.pass()
	if r.registered("child") {
		t.Fatal("a failed summaries read registered a known subagent")
	}
	if !r.a.has("parent", r.cmd.Process.Pid) {
		t.Fatal("the parent left the process to its subagent")
	}
	if v := r.view(t, sid); v.ReplacedBy != "" || !v.Online {
		t.Fatalf("the parent's session was replaced or went offline: %+v", v)
	}
}

// A take-over noted while a subagent passed for a main conversation is not
// carried out once agy's data names it a subagent: a subagent never replaces
// a session, least of all its parent's.
func TestAgyQueuedTakeOverByASubagentNeverRuns(t *testing.T) {
	r := startAgySubagentRig(t)
	r.row(t, "parent", "", 0)
	r.hook(t, "parent", "SessionStart")
	r.hook(t, "child", "SessionStart")
	sid := ""
	eventually(t, "both conversations are registered", func() bool {
		r.pass()
		sid = r.n.d.SessionID("agy", "parent")
		return sid != "" && r.registered("child")
	})
	r.a.mu.Lock()
	r.a.moves["parent"] = &agyMove{newNative: "child"}
	r.a.subagents["child"] = &agyMove{done: true}
	r.a.mu.Unlock()
	r.a.moveReplaced()
	if v := r.view(t, sid); v.ReplacedBy != "" {
		t.Fatalf("the subagent replaced its parent: %+v", v)
	}
}
