package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// askedLead is one row of the offline_leads list of a session.sync answer.
type askedLead struct {
	SessionID  string `json:"session_id"`
	Cwd        string `json:"cwd"`
	FolderGone bool   `json:"folder_gone"`
}

// folderRig is the 12-06 shape: Repo legion, whose lead session went offline,
// with a live session of the same project in the member Agent.
type folderRig struct {
	*treeRig
	g            *Gateway
	lead, member string
	leadAgent    string
	logs         []string
}

func newFolderRig(t *testing.T) *folderRig {
	t.Helper()
	r := &folderRig{treeRig: newTreeRig(t)}
	r.g = &Gateway{store: r.s}
	r.lead = r.start("old-lead", "legion")
	r.member = r.start("new-session", "legion")
	r.leadAgent = r.agentOf(r.lead)
	if got := r.leads(); got != r.lead || r.agentOf(r.member) == r.leadAgent {
		t.Fatalf("setup: lead %q, member Agent %q, lead Agent %q", got, r.agentOf(r.member), r.leadAgent)
	}
	r.offline(r.lead)
	if _, err := r.s.db.Exec(`UPDATE sessions SET cwd='/w/deleted-clone' WHERE id=?`, r.lead); err != nil {
		t.Fatal(err)
	}
	r.s.logf = func(event string, kv ...any) {
		if event == "lead.moved" {
			r.logs = append(r.logs, strings.TrimSpace(fmt.Sprintln(kv...)))
		}
	}
	return r
}

func (r *folderRig) offline(session string) {
	r.t.Helper()
	if err := r.s.SetSessionOffline(r.node, session); err != nil {
		r.t.Fatal(err)
	}
}

func (r *folderRig) leads() string {
	r.t.Helper()
	return agentLeadSession(r.t, r.s, r.leadAgent)
}

func (r *folderRig) call(node, typ string, params any) []byte {
	r.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		r.t.Fatal(err)
	}
	out, err := r.g.handle(context.Background(), &nodeConn{id: node}, typ, raw)
	if err != nil {
		r.t.Fatalf("%s: %v", typ, err)
	}
	data, err := json.Marshal(out)
	if err != nil {
		r.t.Fatal(err)
	}
	return data
}

// sync is a machine connecting again with these sessions live. It returns the
// offline lead sessions the gateway asks it about.
func (r *folderRig) sync(live ...protocol.SessionInfo) []askedLead {
	r.t.Helper()
	var res struct {
		OfflineLeads []askedLead `json:"offline_leads"`
	}
	if err := json.Unmarshal(r.call(r.node, "session.sync", protocol.SessionSync{Sessions: live}), &res); err != nil {
		r.t.Fatal(err)
	}
	return res.OfflineLeads
}

func (r *folderRig) report(node, session string, gone bool) {
	r.t.Helper()
	r.call(node, "session.lead_folders", map[string]any{"gone": map[string]bool{session: gone}})
}

func (r *folderRig) info(name string) protocol.SessionInfo {
	return protocol.SessionInfo{Harness: "claude", NativeID: name, Status: "idle", Cwd: "/w/legion",
		Repo: protocol.RepoInfo{Root: "/w/legion", Project: "legion"}}
}

// The lead session of 12-06: offline, its folder deleted, while another
// session of the project ran. It kept the lead for 60 hours.
func TestLeadWithAGoneFolderMovesToTheLiveSession(t *testing.T) {
	t.Parallel()
	r := newFolderRig(t)
	asked := r.sync(r.info("new-session"))
	if len(asked) != 1 || asked[0] != (askedLead{SessionID: r.lead, Cwd: "/w/deleted-clone"}) {
		t.Fatalf("asked about %+v, want the offline lead", asked)
	}
	r.report(r.node, r.lead, true)
	if got := r.leads(); got != r.member {
		t.Fatalf("lead %q, want the live session %q", got, r.member)
	}
	if got := r.agentOf(r.member); got != r.leadAgent {
		t.Fatalf("the new lead is in Agent %q, want the lead Agent %q", got, r.leadAgent)
	}

	// Once moved it stays: the next sync asks nothing, a repeated report
	// does nothing, and the old session coming back does not take it.
	if again := r.sync(r.info("new-session")); len(again) != 0 {
		t.Fatalf("asked again about %+v", again)
	}
	r.report(r.node, r.lead, true)
	r.sync(r.info("new-session"), r.info("old-lead"))
	if got := r.leads(); got != r.member {
		t.Fatalf("lead flipped back to %q", got)
	}
	want := "agent " + r.leadAgent + " from " + r.lead + " to " + r.member + " reason folder_gone"
	if len(r.logs) != 1 || r.logs[0] != want {
		t.Fatalf("lead.moved lines %q, want one %q", r.logs, want)
	}
	var kept int
	if err := r.s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id=? AND archived_at=0 AND replaced_by=''`, r.lead).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("the old record was archived or replaced: %d %v", kept, err)
	}
}

// A sleeping Mac or a short restart: the lead is offline and its folder is
// there, so it keeps the lead.
func TestOfflineLeadWithItsFolderKeepsTheLead(t *testing.T) {
	t.Parallel()
	r := newFolderRig(t)
	r.sync(r.info("new-session"))
	r.report(r.node, r.lead, false)
	r.start("another", "legion")
	if got := r.leads(); got != r.lead {
		t.Fatalf("lead moved to %q", got)
	}
}

func TestGoneLeadPrefersItsOwnAgentThenTheOneTheOwnerUsedLast(t *testing.T) {
	t.Parallel()
	r := newFolderRig(t)
	used := r.start("used", "legion")
	if err := r.s.RecordOwnerUse(used); err != nil {
		t.Fatal(err)
	}
	own := r.start("own-agent", "legion")
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, r.leadAgent, own); err != nil {
		t.Fatal(err)
	}
	r.report(r.node, r.lead, true)
	if got := r.leads(); got != own {
		t.Fatalf("lead %q, want the lead Agent's own session %q", got, own)
	}

	r.offline(own)
	r.report(r.node, own, true)
	if got := r.leads(); got != used {
		t.Fatalf("lead %q, want the member session the owner used last %q", got, used)
	}
}

// With nobody live at report time, the next session of the project to come
// online takes over, new or resumed.
func TestGoneLeadMovesWhenASessionComesOnline(t *testing.T) {
	t.Parallel()
	for name, comeOnline := range map[string]func(r *folderRig) string{
		"new":     func(r *folderRig) string { return r.start("fresh", "legion") },
		"resumed": func(r *folderRig) string { r.start("new-session", "legion"); return r.member },
		"synced":  func(r *folderRig) string { r.sync(r.info("new-session")); return r.member },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFolderRig(t)
			r.offline(r.member)
			r.report(r.node, r.lead, true)
			if got := r.leads(); got != r.lead {
				t.Fatalf("lead moved with nobody live: %q", got)
			}
			next := comeOnline(r)
			if got := r.leads(); got != next || len(r.logs) != 1 {
				t.Fatalf("lead %q, want %q; lines %q", got, next, r.logs)
			}
		})
	}
}

// A folder that is back before anyone took over (a disk mounted again) makes
// the lead hold again.
func TestLeadHoldsAgainWhenItsFolderIsBack(t *testing.T) {
	t.Parallel()
	r := newFolderRig(t)
	r.offline(r.member)
	r.report(r.node, r.lead, true)
	if asked := r.sync(); len(asked) != 1 || !asked[0].FolderGone {
		t.Fatalf("asked %+v, want the lead marked gone", asked)
	}
	r.report(r.node, r.lead, false)
	r.start("new-session", "legion")
	if got := r.leads(); got != r.lead {
		t.Fatalf("lead moved to %q after the folder came back", got)
	}
}

func TestOnlyTheLeadsOwnMachineReportsItsFolder(t *testing.T) {
	t.Parallel()
	r := newFolderRig(t)
	other, _, err := r.s.CreateNode("h2", "linux")
	if err != nil {
		t.Fatal(err)
	}
	r.report(other, r.lead, true)
	if got := r.leads(); got != r.lead {
		t.Fatalf("another machine moved the lead to %q", got)
	}
}

// lead_set names the lead as before, even a session whose folder is gone: the
// machine reports a change only, so the next connect does not undo it.
func TestLeadSetOverridesAGoneFolder(t *testing.T) {
	t.Parallel()
	r := newFolderRig(t)
	r.report(r.node, r.lead, true)
	old := protocol.GraphRef{Kind: "session", ID: r.lead}
	if err := r.s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "agent", ID: r.leadAgent}, Lead: &old}, "cto", false); err != nil {
		t.Fatal(err)
	}
	r.sync(r.info("new-session"))
	r.report(r.node, r.lead, true)
	if got := r.leads(); got != r.lead {
		t.Fatalf("lead_set was undone: %q", got)
	}
}
