package gateway

import (
	"testing"
)

// A worker names its caller session as its owner. The caller of the worker is
// that session, or the session that replaced it. While that caller is live, only
// it stands for the worker. When it is not live, any live session of the
// caller's Agent stands for it. A session of another Agent never does.
func TestWorkerCallerStandsForTheCallerAndItsAgent(t *testing.T) {
	r := newCallerAgentRig(t)
	caller, mate := r.caller, r.second
	if err := r.s.AddNode("beta", "owner"); err != nil {
		t.Fatal(err)
	}
	other := r.sessionOfAgent("claude", "other", "beta")

	stands := func(owner, session string) bool {
		t.Helper()
		ok, err := r.s.WorkerCallerStands(owner, session)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	live := func(owner string) bool {
		t.Helper()
		ok, err := r.s.WorkerCallerLive(owner)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	if !stands(caller, caller) || !live(caller) {
		t.Fatal("a live caller does not stand for its worker")
	}
	if stands(caller, mate) {
		t.Fatal("a second session of the caller's agent stands while the caller is live")
	}

	if err := r.s.SetSessionOffline(r.a, caller); err != nil {
		t.Fatal(err)
	}
	if !stands(caller, mate) || !live(caller) {
		t.Fatal("a live session of the caller's agent does not stand once the caller is gone")
	}
	if !stands(caller, caller) {
		t.Fatal("the recorded caller stops standing for its own worker")
	}
	if stands(caller, other) {
		t.Fatal("a session of another agent stands for the caller")
	}
	if err := r.s.SetSessionOffline(r.a, mate); err != nil {
		t.Fatal(err)
	}
	if stands(caller, mate) || live(caller) {
		t.Fatal("an offline agent still stands for the caller")
	}

	// The caller was replaced by a live session on another machine. The
	// replacement stands, the replaced session does not, and the live agent
	// session behind it does not either.
	elsewhere, _, err := r.s.CreateNode("elsewhere", "linux")
	if err != nil {
		t.Fatal(err)
	}
	// The replacement is of the caller's Agent. A session started with no
	// named Agent can take the repo lead when that pin is stale, and replace
	// then keeps the lead Agent, so a later stand-in of the caller's Agent
	// would not stand. The test clock is frozen, so that pin can go stale
	// when sessionOfAgent moves a session and KeepLead last broke a
	// created_at tie by session ID.
	fresh := r.sessionOfAgentOn(elsewhere, "claude", "fresh", "alpha")
	if res, err := r.s.ReplaceSessionForOwner(caller, fresh, "owner"); err != nil || !res.Moved {
		t.Fatalf("replace: %+v %v", res, err)
	}
	if !stands(caller, fresh) || !live(caller) {
		t.Fatal("the session that replaced the caller does not stand for its worker")
	}
	if stands(caller, caller) {
		t.Fatal("the replaced caller still stands for its worker")
	}
	// While the replacement is live, a live agent session of its own does not
	// stand. Once the replacement is gone, it does.
	again := r.sessionOfAgent("claude", "again", "alpha")
	if stands(caller, again) {
		t.Fatal("a second session of the agent stands while the replacement is live")
	}
	if err := r.s.SetSessionOffline(elsewhere, fresh); err != nil {
		t.Fatal(err)
	}
	if !stands(caller, again) {
		t.Fatal("a live session of the replacement's agent does not stand once the replacement is gone")
	}
	if stands(caller, "") {
		t.Fatal("an empty session stands for a worker")
	}
}

// The test clock is frozen, so every session shares created_at and KeepLead
// breaks that tie by session ID. sessionOfAgent then moves a session off demo
// with a raw UPDATE, which can leave demo.lead_session pointing at a session
// that is no longer of demo. A replacement born while that pin is stale would
// take the demo lead, and replace would keep that Agent. The replacement is
// named as the caller's Agent, so a live session of that Agent still stands.
func TestWorkerCallerStandsWhenRepoLeadPinIsStale(t *testing.T) {
	r := newCallerAgentRig(t)
	caller := r.caller
	if err := r.s.AddNode("beta", "owner"); err != nil {
		t.Fatal(err)
	}
	_ = r.sessionOfAgent("claude", "other", "beta")

	if err := r.s.SetSessionOffline(r.a, caller); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetSessionOffline(r.a, r.second); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='demo'`, caller); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id='beta' WHERE native_id IN ('sonnet','deepseek')`); err != nil {
		t.Fatal(err)
	}

	elsewhere, _, err := r.s.CreateNode("elsewhere", "linux")
	if err != nil {
		t.Fatal(err)
	}
	fresh := r.sessionOfAgentOn(elsewhere, "claude", "fresh", "alpha")
	if res, err := r.s.ReplaceSessionForOwner(caller, fresh, "owner"); err != nil || !res.Moved {
		t.Fatalf("replace: %+v %v", res, err)
	}
	again := r.sessionOfAgent("claude", "again", "alpha")
	if err := r.s.SetSessionOffline(elsewhere, fresh); err != nil {
		t.Fatal(err)
	}
	ok, err := r.s.WorkerCallerStands(caller, again)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("a live session of the replacement's agent does not stand once the replacement is gone")
	}
}
