package sessions

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	_ "modernc.org/sqlite"
)

// testClock is a fake clock: the tests never sleep.
type testClock struct{ t time.Time }

func (c *testClock) Now() time.Time          { return c.t }
func (c *testClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// newTestStore makes a standalone store over a temp SQLite file with the
// gateway's baseline schema. It never reads or writes the real setup.
func newTestStore(t *testing.T) (*Store, *testClock) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile("../gateway/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	// The baseline schema stops at version 261. Apply the later migrations whose
	// columns and tables the moved session SQL reads.
	for _, ddl := range []string{
		`ALTER TABLE sessions ADD COLUMN warning TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE gateway_worker_queue (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, caller TEXT NOT NULL, owner TEXT NOT NULL,
 request TEXT NOT NULL, created_at INTEGER NOT NULL
)`,
		`ALTER TABLE worker_starts ADD COLUMN request TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	c := &testClock{t: time.Unix(1_700_000_000, 0)}
	return NewStore(db, StoreDeps{Now: c.Now}), c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func insertNode(t *testing.T, s *Store, id, host string) {
	t.Helper()
	_, err := s.db.Exec(`INSERT INTO nodes(id,hostname,os,token_hash,created_at) VALUES(?,?,'darwin',?,0)`, id, host, "tok-"+id)
	must(t, err)
}

func insertAgent(t *testing.T, s *Store, id, role string) {
	t.Helper()
	_, err := s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES(?,?,?,0,0)`, id, id, role)
	must(t, err)
}

// insertSession adds the columns the lifecycle checks read.
func insertSession(t *testing.T, s *Store, id, node, harness, native, name, status string, online bool) {
	t.Helper()
	_, err := s.db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,name,status,online,last_seen,cwd,created_at,harness_activity)
		VALUES(?,?,?,?,?,?,?,?,'/code/'||?,0,0)`, id, node, harness, native, name, status, boolInt(online), s.now().UnixNano(), name)
	must(t, err)
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func insertMessage(t *testing.T, s *Store, id, to, state string) {
	t.Helper()
	_, err := s.db.Exec(`INSERT INTO messages(id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		VALUES(?,'c','sender',?,'request','body',0,?,0,0,?)`, id, to, id, state)
	must(t, err)
}

func TestLiveSessionAndRedirectReplaced(t *testing.T) {
	s, _ := newTestStore(t)
	insertSession(t, s, "s_a", "n1", "claude", "a", "a", "idle", true)
	insertSession(t, s, "s_b", "n1", "claude", "b", "b", "idle", false)
	insertSession(t, s, "s_c", "n1", "claude", "c", "c", "idle", true)
	must(t, exec(s, `UPDATE sessions SET replaced_by='s_b' WHERE id='s_a'`))
	must(t, exec(s, `UPDATE sessions SET replaced_by='s_c' WHERE id='s_b'`))
	insertSession(t, s, "s_x", "n1", "claude", "x", "x", "idle", false)
	insertSession(t, s, "s_y", "n1", "claude", "y", "y", "idle", false)
	must(t, exec(s, `UPDATE sessions SET replaced_by='s_y' WHERE id='s_x'`))
	must(t, exec(s, `UPDATE sessions SET replaced_by='s_x' WHERE id='s_y'`))

	if live, ok, err := LiveSession(s.db, "s_a"); err != nil || !ok || live != "s_c" {
		t.Fatalf("live session of a chain = %q,%v,%v, want s_c", live, ok, err)
	}
	// A loop keeps the id it started from, so nothing is woken by the lookup.
	if live, ok, err := LiveSession(s.db, "s_x"); err != nil || !ok || live != "s_x" {
		t.Fatalf("live session of a loop = %q,%v,%v, want s_x", live, ok, err)
	}
	if _, ok, err := LiveSession(s.db, "s_none"); err != nil || ok {
		t.Fatalf("live session of an unknown id = %v,%v, want false", ok, err)
	}

	insertMessage(t, s, "m1", "s_a", "stored")
	moved, ok, err := s.RedirectReplaced(protocol.Message{ID: "m1", To: "s_a"})
	must(t, err)
	if !ok || moved.To != "s_c" {
		t.Fatalf("redirect = %q,%v, want s_c,true", moved.To, ok)
	}
	var to string
	must(t, s.db.QueryRow(`SELECT recipient FROM messages WHERE id='m1'`).Scan(&to))
	if to != "s_c" {
		t.Fatalf("stored recipient = %q, want s_c", to)
	}
	// A message already waiting for the live session is not moved again.
	if _, ok, err := s.RedirectReplaced(protocol.Message{ID: "m1", To: "s_c"}); err != nil || ok {
		t.Fatalf("redirect of a live recipient moved = %v,%v, want false", ok, err)
	}
}

func exec(s *Store, query string, args ...any) error {
	_, err := s.db.Exec(query, args...)
	return err
}

func TestReserveRepoStartAndReleaseHold(t *testing.T) {
	s, _ := newTestStore(t)
	insertNode(t, s, "n1", "host1")
	insertSession(t, s, "s_own", "n1", "owner", "owner", "owner", "idle", true)
	must(t, exec(s, `INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES('max_agents','repo','p1','','1',1)`))

	res, err := s.ReserveRepoStart("n1", protocol.RepoStartReservation{Owner: "s_own", Ref: "r1", Project: "p1", Harness: "claude"})
	must(t, err)
	if !res.Reserved {
		t.Fatalf("first start = %+v, want a reservation", res)
	}
	// The project already holds its one agent, so the second start is refused
	// with the settings change that would allow it.
	res, err = s.ReserveRepoStart("n1", protocol.RepoStartReservation{Owner: "s_own", Ref: "r2", Project: "p1", Harness: "claude"})
	must(t, err)
	if res.Status != "failed" || !strings.Contains(res.Error, "already has 1 agents") || res.SuggestedChange == nil {
		t.Fatalf("second start = %+v, want the max refusal with a suggested change", res)
	}
	if _, err := s.ReserveRepoStart("n1", protocol.RepoStartReservation{Owner: "s_other", Ref: "r3", Project: "p1"}); err == nil {
		t.Fatal("start from a session that is not this machine's owner was admitted")
	}
	// Release by repo answers false: it only says whether it matched the native
	// ID. The reservation after it proves the hold is gone.
	s.ReleaseRepoHold("n1", "claude", "", "p1")
	res, err = s.ReserveRepoStart("n1", protocol.RepoStartReservation{Owner: "s_own", Ref: "r4", Project: "p1", Harness: "claude"})
	must(t, err)
	if !res.Reserved {
		t.Fatalf("start after the hold was released = %+v, want a reservation", res)
	}
}

func TestReserveSessionAgentHoldBindAndExpire(t *testing.T) {
	var leadCalls, assignCalls int
	var logged []string
	s, c := newTestStore(t)
	s.deps.KeepLeadTx = func(q AskDB, agent string) error { leadCalls++; return nil }
	s.deps.AssignDefaultSessionAgentsQ = func(q AskDB, where string, args ...any) error { assignCalls++; return nil }
	s.deps.Logf = func(event string, kv ...any) { logged = append(logged, event) }
	insertNode(t, s, "n1", "host1")
	insertSession(t, s, "s_own", "n1", "owner", "owner", "owner", "idle", true)
	insertAgent(t, s, "a1", "")
	insertAgent(t, s, "a2", "")

	must(t, s.ReserveSessionAgent("n1", protocol.SessionAgentReservation{Owner: "s_own", AgentID: "a1", Harness: "claude", Ref: "start1", Cwd: "/code/p1", Project: "p1"}))
	insertSession(t, s, "s_new", "n1", "claude", "nat1", "", "idle", true)
	must(t, exec(s, `UPDATE sessions SET cwd='/code/p1' WHERE id='s_new'`))
	if pending, err := s.SessionAgentPending("s_new"); err != nil || !pending {
		t.Fatalf("pending = %v,%v, want true while the launch hold is open", pending, err)
	}

	must(t, s.ReserveSessionAgent("n1", protocol.SessionAgentReservation{Owner: "s_own", AgentID: "a1", Harness: "claude", Ref: "start1", Cwd: "/code/p1", Project: "p1", NativeID: "nat1"}))
	var agent string
	must(t, s.db.QueryRow(`SELECT COALESCE(agent_id,'') FROM sessions WHERE id='s_new'`).Scan(&agent))
	if agent != "a1" || leadCalls != 1 || assignCalls != 1 {
		t.Fatalf("bound agent = %q, lead calls = %d, assign calls = %d, want a1,1,1", agent, leadCalls, assignCalls)
	}
	if pending, err := s.SessionAgentPending("s_new"); err != nil || pending {
		t.Fatalf("pending after bind = %v,%v, want false", pending, err)
	}

	must(t, s.ReserveSessionAgent("n1", protocol.SessionAgentReservation{Owner: "s_own", AgentID: "a2", Harness: "codex", Ref: "start2", Cwd: "/code/p2", Project: "p2"}))
	c.advance(SessionAgentStartTimeout + time.Second)
	nodes, err := s.ExpireSessionAgentStarts()
	must(t, err)
	if len(nodes) != 1 || nodes[0] != "n1" {
		t.Fatalf("expired nodes = %v, want [n1]", nodes)
	}
	status, err := s.SessionAgentStartStatus("n1", "s_own", "start2")
	must(t, err)
	if status.Status != "failed" || !strings.Contains(status.Error, "expired") {
		t.Fatalf("start status = %+v, want failed with the expiry reason", status)
	}
	if len(logged) == 0 || logged[len(logged)-1] != "session.agent_choice_failed" {
		t.Fatalf("log events = %v, want the failed Agent choice", logged)
	}
}

func TestRebindResumedSessionAndReplaceSession(t *testing.T) {
	s, c := newTestStore(t)
	var leads int
	s.deps.KeepLeadTx = func(q AskDB, agent string) error { leads++; return nil }
	s.deps.KeepLeadOfSessionTx = func(q AskDB, session string) error { return nil }
	s.deps.AgentLeadsAnythingQ = func(q Queryer, agent string) (bool, error) { return false, nil }
	insertNode(t, s, "n1", "host1")
	insertSession(t, s, "s_old", "n1", "claude", "native-old", "proj", "exited", false)
	insertSession(t, s, "s_busy", "n1", "claude", "native-busy", "busy", "busy", true)
	insertSession(t, s, "s_new", "n1", "claude", "native-new", "", "idle", true)

	if moved, err := s.RebindResumedSession("n1", "s_old", "native-fresh"); err != nil || !moved {
		t.Fatalf("rebind = %v,%v, want true", moved, err)
	}
	var native string
	must(t, s.db.QueryRow(`SELECT native_id FROM sessions WHERE id='s_old'`).Scan(&native))
	if native != "native-fresh" {
		t.Fatalf("native id after rebind = %q, want native-fresh", native)
	}
	if _, err := s.RebindResumedSession("n2", "s_old", "native-more"); err == nil {
		t.Fatal("rebind from another machine was admitted")
	}
	if _, err := s.RebindResumedSession("n1", "s_busy", "native-more"); err == nil {
		t.Fatal("rebind of a busy session was admitted")
	}

	insertMessage(t, s, "m1", "s_old", "stored")
	moved, err := s.ReplaceSession("n1", "s_old", "s_new")
	must(t, err)
	if !moved {
		t.Fatal("replace did not move the work")
	}
	var replaced, name, status string
	var online int
	must(t, s.db.QueryRow(`SELECT replaced_by,name,status,online FROM sessions WHERE id='s_old'`).Scan(&replaced, &name, &status, &online))
	if replaced != "s_new" || name != "" || status != "replaced" || online != 0 {
		t.Fatalf("old row = %q,%q,%q,%d, want s_new,'',replaced,0", replaced, name, status, online)
	}
	var to string
	must(t, s.db.QueryRow(`SELECT recipient FROM messages WHERE id='m1'`).Scan(&to))
	if to != "s_new" {
		t.Fatalf("message recipient after replace = %q, want s_new", to)
	}
	// The restart may be reported twice; the second move changes nothing and
	// says why.
	c.advance(time.Minute)
	moved, why, err := s.ReplaceSessionForRestart("n1", "s_old", "s_new", false)
	must(t, err)
	if moved || !strings.Contains(why, "already replaced") {
		t.Fatalf("repeat replace = %v,%q, want false with the reason", moved, why)
	}
}

func TestRenameSessionAndValidation(t *testing.T) {
	var events int
	var chosen string
	s, _ := newTestStore(t)
	s.deps.Event = func(kind, node, session, message, detail string) {
		if kind == "session.renamed" {
			events++
		}
	}
	s.deps.ChooseSessionName = func(q Queryer, nodeID, sessionID, current string, replaced bool, in protocol.SessionInfo) (string, error) {
		return chosen, nil
	}
	insertNode(t, s, "n1", "host1")
	insertSession(t, s, "s1", "n1", "claude", "one", "proj", "idle", true)
	insertSession(t, s, "s2", "n1", "claude", "two", "other", "idle", true)

	if _, err := s.RenameSession("s1", "other"); err == nil {
		t.Fatal("rename to another live session's name was admitted")
	} else if _, ok := err.(ErrSessionName); !ok {
		t.Fatalf("rename error = %T %v, want ErrSessionName", err, err)
	}
	for _, bad := range []string{"CTO", "cto", "s_abc"} {
		if _, err := s.RenameSession("s1", bad); err == nil {
			t.Fatalf("rename to %q was admitted", bad)
		}
	}
	// The validate form writes nothing.
	res, err := s.RenameSession("s1", "chosen", true)
	must(t, err)
	var name string
	must(t, s.db.QueryRow(`SELECT name FROM sessions WHERE id='s1'`).Scan(&name))
	if res.Name != "" || name != "proj" || events != 0 {
		t.Fatalf("validated name = %q, stored name = %q, events = %d, want no write", res.Name, name, events)
	}

	res, err = s.RenameSession("s1", "chosen")
	must(t, err)
	must(t, s.db.QueryRow(`SELECT name FROM sessions WHERE id='s1'`).Scan(&name))
	if res.Name != "chosen" || name != "chosen" || events != 1 {
		t.Fatalf("rename = %q,%q, events %d, want chosen,chosen,1", res.Name, name, events)
	}

	// The empty name goes back to the automatic one.
	chosen = "proj"
	res, err = s.RenameSession("s1", "")
	must(t, err)
	var fixed bool
	must(t, s.db.QueryRow(`SELECT name_fixed FROM sessions WHERE id='s1'`).Scan(&fixed))
	if res.Name != "proj" || fixed {
		t.Fatalf("clear = %q, fixed = %v, want proj,false", res.Name, fixed)
	}
	if _, err := s.RenameSession("s_missing", "x"); err == nil {
		t.Fatal("rename of an unknown session was admitted")
	}
}

func TestSessionAgentSetAndActiveIdentity(t *testing.T) {
	s, _ := newTestStore(t)
	var leads []string
	var notes int
	s.deps.KeepLeadTx = func(q AskDB, agent string) error { leads = append(leads, agent); return nil }
	s.deps.CopyAgentNotesTx = func(q AskDB, from, to string, now time.Time) ([]string, []string, error) {
		notes++
		return []string{"n1"}, nil, nil
	}
	insertNode(t, s, "n1", "host1")
	insertSession(t, s, "s_own", "n1", "owner", "owner", "owner", "idle", true)
	insertAgent(t, s, "a1", "")
	insertAgent(t, s, "a2", "")
	insertSession(t, s, "s1", "n1", "claude", "one", "proj", "idle", true)
	must(t, exec(s, `UPDATE sessions SET agent_id='a1' WHERE id='s1'`))
	must(t, exec(s, `UPDATE gateway_state SET value='1' WHERE key='graph_ref_gate'`))

	opts, err := s.SessionAgentOptions("n1", "s_own")
	must(t, err)
	if len(opts.Agents) != 2 || opts.Agents[0].ID != "a1" || opts.Agents[1].ID != "a2" {
		t.Fatalf("agent options = %+v, want a1,a2", opts.Agents)
	}
	if _, err := s.SessionAgentOptions("n1", "s_other"); err == nil {
		t.Fatal("options for another machine's owner were admitted")
	}

	res, err := s.SetSessionAgent("n1", protocol.SessionAgentSetRequest{Owner: "s_own", SessionID: "s1", Agent: "a2", CopyNotes: true})
	must(t, err)
	if !res.OK || len(res.CopiedNotes) != 1 || notes != 1 {
		t.Fatalf("set result = %+v, copy calls = %d, want OK with one copied note", res, notes)
	}
	if len(leads) != 2 || leads[0] != "a2" || leads[1] != "a1" {
		t.Fatalf("lead calls = %v, want the new and the old agent", leads)
	}
	// A tombstoned agent leaves the session identity inactive.
	must(t, exec(s, `UPDATE agents SET tombstone=1 WHERE id='a2'`))
	if err := CheckActiveSessionIdentity(s.db, "s1"); err == nil {
		t.Fatal("identity check for a session in a tombstoned agent was admitted")
	}
	if _, err := s.SetSessionAgent("n1", protocol.SessionAgentSetRequest{Owner: "s_other", SessionID: "s1", Agent: "a1"}); err == nil {
		t.Fatal("agent change from another machine's owner was admitted")
	}
}

func TestUpsertSessionReportSkipCache(t *testing.T) {
	var upserts, logged int
	s, c := newTestStore(t)
	s.deps.UpsertSessionTx = func(q AskDB, nodeID string, in protocol.SessionInfo, cto ...bool) (string, bool, error) {
		upserts++
		_, err := exec1(q, `INSERT INTO sessions(id,node_id,harness,native_id,name,status,last_seen,online,created_at,last_active,repo_project,cwd)
			VALUES('s_rep',?,?,?,'rep',?,?,?,0,0,'','/code/rep')
			ON CONFLICT(node_id,harness,native_id) DO UPDATE SET status=excluded.status,last_seen=excluded.last_seen`,
			nodeID, in.Harness, in.NativeID, in.Status, c.t.UnixNano(), boolInt(in.Status != "exited"))
		return "s_rep", upserts == 1, err
	}
	s.deps.LogNewSession = func(id, node string, in protocol.SessionInfo) { logged++ }
	insertNode(t, s, "n1", "host1")

	in := protocol.SessionInfo{Harness: "claude", NativeID: "nat1", Status: "idle"}
	id, relevant, err := s.UpsertSessionReport("n1", in)
	must(t, err)
	if id != "s_rep" || !relevant || upserts != 1 || logged != 1 {
		t.Fatalf("first report = %q,%v, upserts %d, logged %d, want s_rep,true,1,1", id, relevant, upserts, logged)
	}
	// An exact repeat is answered from the in-memory cache: no write, no log.
	id, relevant, err = s.UpsertSessionReport("n1", in)
	must(t, err)
	if id != "s_rep" || relevant || upserts != 1 || logged != 1 {
		t.Fatalf("repeat report = %q,%v, upserts %d, logged %d, want s_rep,false,1,1", id, relevant, upserts, logged)
	}
	// After the keepalive the row is written again so last_seen stays fresh.
	c.advance(SessionKeepalive)
	if _, _, err := s.UpsertSessionReport("n1", in); err != nil {
		t.Fatal(err)
	}
	if upserts != 2 {
		t.Fatalf("upserts after keepalive = %d, want 2", upserts)
	}
	// A status change is relevant even while the report is otherwise a repeat.
	in.Status = "busy"
	if _, relevant, err := s.UpsertSessionReport("n1", in); err != nil || !relevant {
		t.Fatalf("status change relevant = %v,%v, want true", relevant, err)
	}
	if upserts != 3 {
		t.Fatalf("upserts after status change = %d, want 3", upserts)
	}
}

// exec1 runs one statement on a store or a transaction.
func exec1(q AskDB, query string, args ...any) (bool, error) {
	_, err := q.Exec(query, args...)
	return err == nil, err
}

func TestCheckSessionStallsAndCTOBotStartFailed(t *testing.T) {
	var events []string
	var notices []string
	s, c := newTestStore(t)
	s.deps.RetireObsoleteNotices = func() error { return nil }
	s.deps.SendToLeadOrCTOTx = func(q AskDB, project, exclude, ref, body string) (protocol.Message, bool, error) {
		notices = append(notices, body)
		return protocol.Message{}, true, nil
	}
	s.deps.Event = func(kind, node, session, message, detail string) { events = append(events, kind+" "+detail) }
	s.deps.FormatPairs = func(kv ...any) string {
		var parts []string
		for i := 0; i+1 < len(kv); i += 2 {
			parts = append(parts, kv[i].(string)+"="+kv[i+1].(string))
		}
		return strings.Join(parts, " ")
	}
	insertNode(t, s, "n1", "host1")
	insertSession(t, s, "s_busy", "n1", "claude", "busy", "proj", "busy", true)
	// 21 minutes without output is past the default 20 minute stall window.
	must(t, exec(s, `UPDATE sessions SET harness_activity=? WHERE id='s_busy'`, c.t.Add(-21*time.Minute).UnixNano()))

	must(t, s.CheckSessionStalls())
	if len(notices) != 1 || !strings.Contains(notices[0], "stalled since") {
		t.Fatalf("stall notices = %v, want one session.stalled notice", notices)
	}
	var mark int64
	must(t, s.db.QueryRow(`SELECT stalled_since FROM sessions WHERE id='s_busy'`).Scan(&mark))
	if mark == 0 {
		t.Fatal("stall mark was not written")
	}
	// The mark holds: the next sweep sends nothing for the same activity time.
	must(t, s.CheckSessionStalls())
	if len(notices) != 1 {
		t.Fatalf("stall notices after the mark = %v, want no second notice", notices)
	}

	// The CTO session identity is read from gateway_state.
	if id, err := s.CTOSessionID(); err != nil || id != "" {
		t.Fatalf("CTO before registration = %q,%v, want empty", id, err)
	}
	must(t, exec(s, `INSERT INTO gateway_state(key,value) VALUES('cto_session','s_cto')`))
	if id, err := s.CTOSessionID(); err != nil || id != "s_cto" {
		t.Fatalf("CTO after registration = %q,%v, want s_cto", id, err)
	}

	// A start failure is recorded only for the machine's owner, as an event.
	insertSession(t, s, "s_owner", "n1", "owner", "owner", "owner", "idle", true)
	p := protocol.SessionStartFailure{Owner: "s_owner", StartID: "start1", Project: "proj", Harness: "claude", Error: strings.Repeat("x", 400)}
	must(t, s.RecordSessionStartFailure("n1", p))
	if len(events) != 1 || !strings.HasPrefix(events[0], "session.start_failed") {
		t.Fatalf("events = %v, want one session.start_failed", events)
	}
	if err := s.RecordSessionStartFailure("n2", p); err == nil {
		t.Fatal("start failure from another machine's owner was admitted")
	}
	if err := s.RecordSessionStartFailure("n1", protocol.SessionStartFailure{Owner: "s_owner", NoticeOnly: true}); err != nil {
		t.Fatalf("notice-only failure = %v, want no event", err)
	}
}
