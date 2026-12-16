package gateway

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestGraphOmitsSessionsOutsideRepositories(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "scratch", Cwd: "/tmp/tmpabc123", Repo: protocol.RepoInfo{Project: "tmpabc123"}})
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range g.Nodes {
		if n.Name == "tmpabc123" {
			t.Fatalf("non-repository session created graph node: %+v", n)
		}
	}
}

func TestGraphProjectRoots(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, root string
		want       bool
	}{
		{"temp-repo", "/tmp/repo", false},
		{"var-temp", "/var/folders/ab/repo", false},
		{"private-temp", "/private/var/folders/ab/repo", false},
		{"home", "/home/example", false},
		{"home-repo", "/home/example/repo", true},
	}
	for _, tc := range cases {
		_, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: tc.name, Cwd: tc.root, Repo: protocol.RepoInfo{Root: tc.root, Project: tc.name}})
		if err != nil {
			t.Fatal(err)
		}
	}
	g, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, n := range g.Nodes {
		found[n.Name] = true
	}
	for _, tc := range cases {
		if found[tc.name] != tc.want {
			t.Errorf("%s present=%v, want %v", tc.name, found[tc.name], tc.want)
		}
	}
}

func TestVisibleGraphHidesOldEmptyImplicitProjects(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ids, _ := graphSessions(t, s, "old", "live")
	_, err := s.db.Exec(`UPDATE sessions SET online=0,last_seen=? WHERE id=?`, s.now().Add(-8*24*time.Hour).UnixNano(), ids["old"])
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.visibleGraph(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range view.Nodes {
		if n.Name == "old" {
			t.Fatal("old empty project is visible")
		}
	}
	all, err := s.visibleGraph(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range all.Nodes {
		if n.Name == "old" {
			found = true
		}
	}
	if !found {
		t.Fatal("all omitted old project")
	}
}

func TestGraphCustomTemporaryAndHomeRoots(t *testing.T) {
	t.Setenv("TMPDIR", "/scratch/custom")
	t.Setenv("HOME", "/fixture-home")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		root string
		want bool
	}{
		{"/scratch/custom/repo", false},
		{home, false},
		{filepath.Join(home, "repo"), true},
	} {
		if got := graphProjectRoot(tc.root); got != tc.want {
			t.Errorf("graphProjectRoot(%q) = %v, want %v", tc.root, got, tc.want)
		}
	}
}

func TestGraphUsesReportingMachineExclusions(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "remote", Repo: protocol.RepoInfo{Root: "/remote/scratch/repo", Project: "remote"}, GraphExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddProjects(node, protocol.ProjectAdd{Projects: []protocol.ProjectEntry{{Name: "remote-registered", Path: "/remote/scratch/registered", GraphExcluded: true}}}); err != nil {
		t.Fatal(err)
	}
	g, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range g.Nodes {
		if n.Name == "remote-registered" {
			t.Fatal("reporting machine excluded registered root is visible")
		}
		if n.Name == "remote" {
			t.Fatal("reporting machine excluded root is visible")
		}
	}
}

func TestGraphUsesRemoteEligibilityInsteadOfGatewayEnvironment(t *testing.T) {
	s, _ := newTestStore(t)
	t.Setenv("TMPDIR", "/remote/repo")
	node, _, err := s.CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "remote-eligible", Repo: protocol.RepoInfo{Root: "/remote/repo", Project: "remote-eligible"}, GraphChecked: true})
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range g.Nodes {
		if n.Name == "remote-eligible" {
			return
		}
	}
	t.Fatal("gateway temporary directory hid an eligible remote repository")
}

func TestGraphKeepsManagedEdgeEndpointsWithoutEligibleRoots(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "scratch", Repo: protocol.RepoInfo{Project: "scratch"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddNode("architect", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEdge(protocol.Edge{From: "architect", To: "scratch", Kind: "deploys"}, "owner"); err != nil {
		t.Fatal(err)
	}
	g, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range g.Nodes {
		if n.Name == "scratch" {
			return
		}
	}
	t.Fatal("managed edge endpoint is missing")
}
