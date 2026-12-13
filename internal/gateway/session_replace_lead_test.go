package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// uadd3Rig is the shape the CTO reported: a project whose lead Agent is
// "uadd3", a member session in the same Repo (AOD Video), and the lead session
// registered before anything else.
func uadd3Rig(t *testing.T) (r *treeRig, lead, video string) {
	t.Helper()
	r = newTreeRig(t)
	lead = r.register("uadd3-lead", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-lead", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	video = r.register("aod-video", protocol.SessionInfo{Harness: "claude", NativeID: "aod-video", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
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
	// A replaced lead session leads nobody, so the member is not under it.
	if got := parentOf(t, r.s, video); got == lead {
		t.Fatalf("before the repair the AOD Video session reports under the replaced lead %q", got)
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

// A conversation that says which one it took over is born in that session's
// Agent. It never passes through the member Agent, so no "<repo>-agent" is
// made for it, and the lead seat and the members' parent follow it as soon as
// it registers, before any replace call can fail or be late.
func TestReplacingRegistrationTakesTheLeadAgentAtOnce(t *testing.T) {
	t.Parallel()
	r, lead, video := uadd3Rig(t)
	if err := r.s.SetSessionOffline(r.node, lead); err != nil {
		t.Fatal(err)
	}
	fresh := r.register("uadd3-new", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-new", Status: "idle", Replaces: "uadd3-lead",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	if got := r.agentOf(fresh); got != "uadd3" {
		t.Fatalf("the replacing session holds %q, want the lead Agent uadd3", got)
	}
	if got := agentLeadSession(t, r.s, "uadd3"); got != fresh {
		t.Fatalf("agents.lead_session = %q, want the new session %q", got, fresh)
	}
	if got := parentOf(t, r.s, video); got != fresh {
		t.Fatalf("the AOD Video session reports under %q, want the new lead %q", got, fresh)
	}
	// uadd3-agent is the member Agent the video session got when it registered
	// under the live lead; the replacer must not have changed who is in it.
	if got := r.agentOf(video); got != "uadd3-agent" {
		t.Fatalf("the member holds %q, want uadd3-agent", got)
	}
}

// A replacer of a member session stays in that member's Agent, and one that
// names a conversation the gateway does not know falls back to the default.
func TestReplacingRegistrationKeepsAMemberAgentAndIgnoresUnknown(t *testing.T) {
	t.Parallel()
	r, lead, _ := uadd3Rig(t)
	r.register("uadd3-member", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-member", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	copyOfMember := r.register("uadd3-copy", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-copy", Status: "idle", Replaces: "uadd3-member",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	if got := r.agentOf(copyOfMember); got != "uadd3-agent" {
		t.Fatalf("the replacer of a member holds %q, want uadd3-agent", got)
	}
	stray := r.register("uadd3-stray", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-stray", Status: "idle", Replaces: "no-such-conversation",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	if got := r.agentOf(stray); got != "uadd3-agent" {
		t.Fatalf("a session naming an unknown conversation holds %q, want the default uadd3-agent", got)
	}
	if got := agentLeadSession(t, r.s, "uadd3"); got != lead {
		t.Fatalf("agents.lead_session = %q, want the untouched lead %q", got, lead)
	}
}

// A resume or wake keeps the session record: agy resumes under the same native
// ID and Claude Code under a new one that the record follows. The lead keeps
// its Agent and seat and a member keeps its own Agent.
func TestResumedLeadAndMemberKeepTheirAgent(t *testing.T) {
	t.Parallel()
	r, lead, video := uadd3Rig(t)
	for _, c := range []struct{ id, old, fresh, agent string }{
		{lead, "uadd3-lead", "uadd3-lead", "uadd3"},
		{video, "aod-video", "aod-video-resumed", "uadd3-agent"},
	} {
		if err := r.s.SetSessionOffline(r.node, c.id); err != nil {
			t.Fatal(err)
		}
		if c.id == video {
			if kept, err := r.s.RebindResumedSession(r.node, c.id, c.fresh); err != nil || !kept {
				t.Fatalf("rebind %s: kept=%v err=%v", c.id, kept, err)
			}
		}
		harness := "agy"
		if c.id == video {
			harness = "claude"
		}
		if got := r.register(c.fresh, protocol.SessionInfo{Harness: harness, NativeID: c.fresh, Status: "idle",
			Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}}); got != c.id {
			t.Fatalf("the resumed conversation registered as %s, want the kept session %s", got, c.id)
		}
		if got := r.agentOf(c.id); got != c.agent {
			t.Fatalf("session %s holds %q after the resume, want %q", c.id, got, c.agent)
		}
	}
	if got := agentLeadSession(t, r.s, "uadd3"); got != lead {
		t.Fatalf("agents.lead_session = %q, want the resumed lead %q", got, lead)
	}
	if got := parentOf(t, r.s, video); got != lead {
		t.Fatalf("the member reports under %q, want the lead %q", got, lead)
	}
}

// One new agy conversation can take the process of several old ones: the lead
// and a member that /new left behind. The daemon moves them in no fixed order.
// Whichever goes last, the new session ends in the lead Agent, because a
// replace never demotes a session from the lead Agent to a member Agent.
func TestReplacerOfLeadAndMemberEndsInTheLeadAgentInEitherOrder(t *testing.T) {
	t.Parallel()
	for _, leadFirst := range []bool{true, false} {
		r, lead, video := uadd3Rig(t)
		stale := r.register("uadd3-stale", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-stale", Status: "idle",
			Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
		if got := r.agentOf(stale); got != "uadd3-agent" {
			t.Fatalf("the stale session holds %q, want the member Agent", got)
		}
		for _, id := range []string{lead, stale} {
			if err := r.s.SetSessionOffline(r.node, id); err != nil {
				t.Fatal(err)
			}
		}
		fresh := r.register("uadd3-new", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-new", Status: "idle",
			Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
		order := []string{stale, lead}
		if leadFirst {
			order = []string{lead, stale}
		}
		for _, old := range order {
			if _, err := r.s.ReplaceSession(r.node, old, fresh); err != nil {
				t.Fatal(err)
			}
		}
		if got := r.agentOf(fresh); got != "uadd3" {
			t.Fatalf("leadFirst=%v: the new session holds %q, want the lead Agent uadd3", leadFirst, got)
		}
		if got := agentLeadSession(t, r.s, "uadd3"); got != fresh {
			t.Fatalf("leadFirst=%v: agents.lead_session = %q, want %q", leadFirst, got, fresh)
		}
		if got := parentOf(t, r.s, video); got != fresh {
			t.Fatalf("leadFirst=%v: the member reports under %q, want %q", leadFirst, got, fresh)
		}
	}
}

// The live incident: the daemon wrongly replaced the uadd3 lead with one of its
// subagents, and the CTO moved the work back. The replace back must leave the
// lead a live session again: not marked replaced, the lead seat back, and its
// next report from the running process brings it online.
func TestReplaceBackRestoresTheFirstSession(t *testing.T) {
	t.Parallel()
	r, lead, _ := uadd3Rig(t)
	if err := r.s.SetSessionOffline(r.node, lead); err != nil {
		t.Fatal(err)
	}
	wrong := r.register("uadd3-subagent", protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-subagent", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}})
	if moved, err := r.s.ReplaceSession(r.node, lead, wrong); err != nil || !moved {
		t.Fatalf("wrong replace: moved=%v err=%v", moved, err)
	}
	if err := r.s.SetSessionOffline(r.node, wrong); err != nil {
		t.Fatal(err)
	}
	// The wrong session was a subagent: its release left the seat empty.
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='uadd3'`); err != nil {
		t.Fatal(err)
	}
	if res, err := r.s.ReplaceSessionForOwner(wrong, lead, "cto"); err != nil || !res.Moved {
		t.Fatalf("replace back: %+v %v", res, err)
	}
	var replacedBy, status string
	if err := r.s.db.QueryRow(`SELECT replaced_by,status FROM sessions WHERE id=?`, lead).Scan(&replacedBy, &status); err != nil {
		t.Fatal(err)
	}
	if replacedBy != "" || status == "replaced" {
		t.Fatalf("the lead is still marked replaced: replaced_by=%q status=%q", replacedBy, status)
	}
	// A submit whose tools are still bound to the wrong session records the
	// session it resolves to.
	if live, _, err := liveSession(r.s.db, wrong); err != nil || live != lead {
		t.Fatalf("the wrong session resolves to %q (%v), want the lead %q", live, err, lead)
	}
	if id, err := r.s.UpsertSession(r.node, protocol.SessionInfo{Harness: "agy", NativeID: "uadd3-lead", Status: "idle",
		Repo: protocol.RepoInfo{Root: "/w/uadd3", Project: "uadd3"}}); err != nil || id != lead {
		t.Fatalf("report of the live lead: id=%q err=%v", id, err)
	}
	if v, ok, err := r.s.Agent(lead); err != nil || !ok || !v.Online {
		t.Fatalf("the live lead's report did not bring it online: %+v %v", v, err)
	}
	if got := agentLeadSession(t, r.s, "uadd3"); got != lead {
		t.Fatalf("agents.lead_session = %q, want the lead %q", got, lead)
	}
}

// A replaced session that names no repo must not clear the replacer's.
func TestReplaceSessionKeepsTheReplacersRepoWhenTheOldOneHasNone(t *testing.T) {
	t.Parallel()
	r, lead, video := uadd3Rig(t)
	if _, err := r.s.db.Exec(`UPDATE sessions SET repo_id=CASE WHEN id=? THEN '' ELSE 'uadd3' END WHERE id IN (?,?)`, video, video, lead); err != nil {
		t.Fatal(err)
	}
	if moved, _, err := r.s.replaceSession(r.node, video, lead, true); err != nil || !moved {
		t.Fatalf("replace: moved=%v err=%v", moved, err)
	}
	var repo string
	if err := r.s.db.QueryRow(`SELECT COALESCE(repo_id,'') FROM sessions WHERE id=?`, lead).Scan(&repo); err != nil || repo != "uadd3" {
		t.Fatalf("the replacer's repo = %q %v, want uadd3", repo, err)
	}
}

// The repair of a replace that was only recorded takes no Agent from a member
// onto a lead and no empty repo, and a second repair finds nothing to do.
func TestRepeatReplaceRepairIsIdempotentAndKeepsTheLead(t *testing.T) {
	t.Parallel()
	r, lead, video := uadd3Rig(t)
	before := r.agentOf(lead)
	if _, err := r.s.db.Exec(`UPDATE sessions SET repo_id=CASE WHEN id=? THEN '' ELSE 'uadd3' END WHERE id IN (?,?)`, video, video, lead); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE sessions SET replaced_by=?, online=0, status='replaced' WHERE id=?`, lead, video); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		moved, why, err := r.s.replaceSession(r.node, video, lead, true)
		if err != nil || moved || !strings.Contains(why, "nothing was left to move") {
			t.Fatalf("repair %d: moved=%v why=%q err=%v", i, moved, why, err)
		}
		var repo string
		if err := r.s.db.QueryRow(`SELECT COALESCE(repo_id,'') FROM sessions WHERE id=?`, lead).Scan(&repo); err != nil || repo != "uadd3" {
			t.Fatalf("repair %d: the replacer's repo = %q %v", i, repo, err)
		}
		if got := r.agentOf(lead); got != before {
			t.Fatalf("repair %d: the lead's Agent = %q, was %q", i, got, before)
		}
	}
}
