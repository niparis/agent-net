package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// uadd3Rig is the shape the CTO reported: a project whose lead Agent is
// "uadd3", a second project whose lead Agent reports to uadd3 (AOD Video), and
// the lead session registered before anything else.
func uadd3Rig(t *testing.T) (r *treeRig, lead, video string) {
	t.Helper()
	r = newTreeRig(t)
	lead = r.register("uadd3-lead", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-lead", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	video = r.register("aod-video", protocol.SessionInfo{Harness: "claude", NativeID: "aod-video", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/aod-video", Project: "aod-video"}})
	if err := r.s.SetEdge(reportsEdge("aod-video", "uadd3"), "owner"); err != nil {
		t.Fatal(err)
	}
	return r, lead, video
}

// The agy /new auto-replace registers the new conversation while the old lead
// is offline but still counts as holding the lead Agent (leadHeldQ), so the new
// session joins the member Agent first. The replace then makes it take the old
// session's place: the same lead Agent, its lead session, and the members that
// report to that Agent stay under it.
func TestReplaceLeadSessionTakesTheLeadAgentAndPlace(t *testing.T) {
	t.Parallel()
	r, lead, video := uadd3Rig(t)
	if err := r.s.SetSessionOffline(r.node, lead); err != nil {
		t.Fatal(err)
	}
	fresh := r.register("uadd3-new", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-new", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	if got := r.agentOf(fresh); got != "uadd3-agent" {
		t.Fatalf("before the replace the new session holds %q, want the member Agent uadd3-agent", got)
	}
	if moved, err := r.s.ReplaceSession(r.node, lead, fresh); err != nil || !moved {
		t.Fatalf("replace: moved=%v err=%v", moved, err)
	}
	if got := r.agentOf(fresh); got != "uadd3" {
		t.Fatalf("after the replace the new session holds %q, want the lead Agent uadd3", got)
	}
	if got := agentLeadSession(t, r.s, "uadd3"); got != fresh {
		t.Fatalf("agents.lead_session = %q, want the new session %q", got, fresh)
	}
	if got := parentOf(t, r.s, video); got != fresh {
		t.Fatalf("the AOD Video session reports under %q, want the new lead %q", got, fresh)
	}
	// The conversation keeps the old session's name, and the member stays
	// under the one live lead.
	r.wantTree("CTO\n  uadd3-lead\n    aod-video\n")
}

// A replace that was recorded before the place move ran (an older gateway, or
// a response lost after the commit) is completed by the repair another replace
// runs: the new session takes the old session's Agent and lead place instead of
// staying in the member Agent, so the project is not left without a live lead.
func TestRepeatReplaceRepairsTheReplacerAgentAndLead(t *testing.T) {
	t.Parallel()
	r, lead, video := uadd3Rig(t)
	if err := r.s.SetSessionOffline(r.node, lead); err != nil {
		t.Fatal(err)
	}
	fresh := r.register("uadd3-new", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-new", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	// The end state the owner saw: replaced_by names the new session, but the
	// new session still holds the member Agent and the lead pin still names
	// the offline old lead.
	if _, err := r.s.db.Exec(`UPDATE sessions SET replaced_by=?, online=0, status='replaced' WHERE id=?`, fresh, lead); err != nil {
		t.Fatal(err)
	}
	if got := parentOf(t, r.s, video); got != "" {
		t.Fatalf("before the repair the AOD Video session reports under %q, want no lead", got)
	}
	moved, err := r.s.ReplaceSession(r.node, lead, fresh)
	if err != nil || !moved {
		t.Fatalf("repair replace: moved=%v err=%v, want moved=true", moved, err)
	}
	if got := r.agentOf(fresh); got != "uadd3" {
		t.Fatalf("after the repair the new session holds %q, want the lead Agent uadd3", got)
	}
	if got := agentLeadSession(t, r.s, "uadd3"); got != fresh {
		t.Fatalf("agents.lead_session = %q, want the new session %q", got, fresh)
	}
	if got := parentOf(t, r.s, video); got != fresh {
		t.Fatalf("the AOD Video session reports under %q, want the new lead %q", got, fresh)
	}
}

// A replace whose old session was a plain member keeps the new session a
// member: it never takes the lead from the lead Agent.
func TestReplaceMemberSessionKeepsTheReplacerAMember(t *testing.T) {
	t.Parallel()
	r, lead, _ := uadd3Rig(t)
	member := r.register("uadd3-member", protocol.SessionInfo{Harness: "claude", NativeID: "uadd3-member", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	fresh := r.register("uadd3-copy", protocol.SessionInfo{Harness: "claude", NativeID: "uadd3-copy", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	if got := r.agentOf(member); got != "uadd3-agent" {
		t.Fatalf("the member holds %q, want the member Agent uadd3-agent", got)
	}
	if moved, err := r.s.ReplaceSession(r.node, member, fresh); err != nil || !moved {
		t.Fatalf("replace: moved=%v err=%v", moved, err)
	}
	if got := r.agentOf(fresh); got != "uadd3-agent" {
		t.Fatalf("the replacer holds %q, want the member Agent uadd3-agent", got)
	}
	if got := agentLeadSession(t, r.s, "uadd3"); got != lead {
		t.Fatalf("agents.lead_session = %q, want the untouched lead %q", got, lead)
	}
}

func parentOf(t *testing.T, s *Store, session string) string {
	t.Helper()
	a, ok, err := s.Agent(session)
	if err != nil || !ok {
		t.Fatalf("read session %s: %v %v", session, ok, err)
	}
	return a.Parent
}
