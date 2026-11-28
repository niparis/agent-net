package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The read tools show the detected repo first, then the announced project,
// as the TUI and the graph do.
func TestReadToolsShowTheDetectedRepoFirst(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("box", "linux")
	if err != nil {
		t.Fatal(err)
	}
	loose, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "nb", Cwd: "/tmp/x", Status: "idle"})
	if err != nil {
		t.Fatal(err)
	}
	inRepo, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "na", Cwd: "/code/web", Status: "idle", Repo: protocol.RepoInfo{Project: "web", Root: "/code/web"}})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{loose: "notes", inRepo: "web"} {
		if _, err := s.Announce(node, protocol.ProfileAnnounce{SessionID: id, Project: "notes", Task: "t"}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetSession(protocol.SessionGetRequest{Session: id}); err != nil || got.Session.Project != want {
			t.Errorf("%s project %q, want %q: %v", id, got.Session.Project, want, err)
		}
	}
}
