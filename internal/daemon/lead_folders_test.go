package daemon

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The 12-06 case end to end: the lead session's folder is deleted while it is
// offline, and the machine's next connect moves the lead to the live session
// of the project.
func TestGoneLeadFolderMovesTheLeadOnReconnect(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	adapter := &fakeAdapter{harness: "fake"}
	n := startNode(t, g, nodeOpts{adapter: adapter})

	project := filepath.Join(t.TempDir(), "legion")
	clone := filepath.Join(project, "clone")
	if err := os.MkdirAll(clone, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", project).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	lead := protocol.SessionInfo{Harness: "fake", NativeID: "lead", PID: 1, Cwd: clone, Status: "idle"}
	member := protocol.SessionInfo{Harness: "fake", NativeID: "member", PID: 2, Cwd: project, Status: "idle"}
	view := func(native string) (v protocol.AgentView) {
		rows, err := g.gw.Store().Agents(protocol.QueryAgents{Harness: "fake"})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.NativeID == native {
				return r
			}
		}
		return v
	}
	n.adapter.setSessions(lead)
	eventually(t, "the first session leads", func() bool {
		v := view("lead")
		return v.SessionID != "" && v.AgentLeadSession == v.SessionID
	})
	old := view("lead")
	n.adapter.setSessions(lead, member)
	eventually(t, "the second session registered", func() bool { return view("member").Online })
	n.adapter.setSessions(member)
	eventually(t, "the lead session is offline", func() bool { return !view("lead").Online })
	if got := view("member").AgentID; got == old.AgentID {
		t.Fatalf("setup: the second session already holds the lead Agent %q", got)
	}

	n.restartWith(func() {
		if err := os.RemoveAll(clone); err != nil {
			t.Fatal(err)
		}
	}, true)
	n.adapter.setSessions(member)
	eventually(t, "the live session leads the lead Agent", func() bool {
		v := view("member")
		return v.AgentID == old.AgentID && v.AgentLeadSession == v.SessionID
	})
}

func TestLeadFolderChanges(t *testing.T) {
	t.Parallel()
	here := t.TempDir()
	gone := filepath.Join(here, "deleted")
	file := filepath.Join(here, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := leadFolderChanges([]protocol.OfflineLead{
		{SessionID: "s_here", Cwd: here},
		{SessionID: "s_gone", Cwd: gone},
		{SessionID: "s_known_gone", Cwd: gone, FolderGone: true},
		{SessionID: "s_back", Cwd: here, FolderGone: true},
		{SessionID: "s_file", Cwd: file},
		{SessionID: "s_relative", Cwd: "deleted"},
		// A stat that fails for another reason says nothing about the folder.
		{SessionID: "s_unknown", Cwd: filepath.Join(file, "under-a-file")},
	})
	want := map[string]bool{"s_gone": true, "s_back": false, "s_file": true}
	if !maps.Equal(got, want) {
		t.Fatalf("changes %v, want %v", got, want)
	}
}
