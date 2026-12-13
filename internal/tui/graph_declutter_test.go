package tui

import (
	tea "charm.land/bubbletea/v2"
	"context"
	"fmt"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
	"strings"
	"testing"
	"time"
)

func declutterFixture() protocol.GraphView {
	ref := func(k, id string) *protocol.GraphRef { return &protocol.GraphRef{Kind: k, ID: id} }
	return protocol.GraphView{Nodes: []protocol.Node{
		{Name: "shop", Ref: ref("repo", "shop"), Owner: ref("agent", "builder")},
		{Name: "builder", Ref: ref("agent", "builder")},
		{Name: "api", Ref: ref("repo", "api")},
		{Name: "review", Ref: ref("agent", "review")},
		{Name: "tmp.demo", Ref: ref("repo", "tmp")},
	}, Edges: []protocol.Edge{
		{FromRef: ref("agent", "builder"), ToRef: ref("repo", "shop"), Kind: "accepts"},
		{FromRef: ref("repo", "shop"), ToRef: ref("repo", "api"), Kind: "depends"},
	}}
}
func TestGraphDeclutterMergesOneToOne(t *testing.T) {
	m := mapModel(120, 34, declutterFixture())
	m.applyMap(mapMsg{view: declutterFixture(), at: t0})
	if _, ok := m.mp.merged["shop"]; !ok {
		t.Fatal("one-to-one owner was not merged")
	}
	if m.graphName("shop") != "shop" {
		t.Fatal("kind prefix in label")
	}
	v := declutterFixture()
	v.Nodes = append(v.Nodes, protocol.Node{Name: "second", Ref: &protocol.GraphRef{Kind: "repo", ID: "second"}, Owner: &protocol.GraphRef{Kind: "agent", ID: "builder"}})
	m.applyMap(mapMsg{view: v, at: t0})
	if len(m.mp.merged) != 0 {
		t.Fatal("shared owner merged")
	}
	v = declutterFixture()
	v.Edges = append(v.Edges, protocol.Edge{FromRef: &protocol.GraphRef{Kind: "agent", ID: "review"}, ToRef: &protocol.GraphRef{Kind: "repo", ID: "shop"}, Kind: "accepts"})
	m.applyMap(mapMsg{view: v, at: t0})
	if len(m.mp.merged) != 0 {
		t.Fatal("repo with several agents merged")
	}
}
func TestGraphDeclutterDormant(t *testing.T) {
	m := mapModel(120, 34, declutterFixture())
	m.now = func() time.Time { return t0 }
	m.applyMap(mapMsg{view: declutterFixture(), at: t0})
	m.tab = graphTab
	if len(m.mp.dormant) == 0 {
		t.Fatal("dormant nodes not folded")
	}
	m = keys(m, "d")
	if !m.mp.showDormant {
		t.Fatal("d did not show dormant nodes")
	}
}

type archiveGraphSource struct {
	*fakeSource
	calls []protocol.GraphRef
	fail  string
}

func (s *archiveGraphSource) ArchiveGraphNode(_ context.Context, ref protocol.GraphRef) error {
	s.calls = append(s.calls, ref)
	if ref.ID == s.fail {
		return fmt.Errorf("archive refused for %s", ref.ID)
	}
	return nil
}
func TestGraphDeclutterRemoval(t *testing.T) {
	for _, all := range []bool{false, true} {
		t.Run(fmt.Sprint(all), func(t *testing.T) {
			m := mapModel(120, 34, declutterFixture())
			m.snap.Agents = nil
			src := &archiveGraphSource{fakeSource: m.src.(*fakeSource)}
			m.src = src
			m.applyMap(mapMsg{view: declutterFixture(), at: t0})
			m.tab = graphTab
			m = keys(m, "d")
			selected, key := "shop", "x"
			if all {
				selected, key = "shop", "X"
			}
			m.mp.selected = selected
			next, cmd := m.graphKey(tea.KeyPressMsg{Text: key, Code: []rune(key)[0]})
			m = next.(Model)
			if m.mp.removal == nil || cmd != nil || len(src.calls) != 0 {
				t.Fatal("removal ran before confirmation")
			}
			if !strings.Contains(ansi.Strip(m.testView()), "for good?") {
				t.Fatal("confirmation missing")
			}
			m = keys(m, "n")
			if m.mp.removal != nil || len(src.calls) != 0 {
				t.Fatal("cancel removed nodes")
			}
			next, _ = m.graphKey(tea.KeyPressMsg{Text: key, Code: []rune(key)[0]})
			m = next.(Model)
			next, cmd = m.graphRemovalKey(tea.KeyPressMsg{Text: "y", Code: 'y'})
			m = next.(Model)
			if cmd == nil {
				t.Fatal("yes did not issue removal")
			}
			next, _ = m.Update(cmd())
			m = next.(Model)
			want := 2
			if all {
				want = 5
			}
			if len(src.calls) != want {
				t.Fatalf("calls: %+v want %d", src.calls, want)
			}
			if !strings.Contains(ansi.Strip(m.testView()), m.notice.text) {
				t.Fatal("removal result not visible")
			}
			if !strings.Contains(m.notice.text, "Removed") || !m.mp.removed["shop"] || !m.mp.removed["agent\x00builder"] {
				t.Fatalf("missing removal notice or records: %+v", m.notice)
			}
		})
	}
}
func TestGraphDeclutterRemovalFailure(t *testing.T) {
	m := mapModel(120, 34, declutterFixture())
	m.snap.Agents = nil
	src := &archiveGraphSource{fakeSource: m.src.(*fakeSource), fail: "shop"}
	m.src = src
	m.applyMap(mapMsg{view: declutterFixture(), at: t0})
	m.tab = graphTab
	m = keys(m, "d")
	m.mp.selected = "shop"
	m, _ = m.startGraphRemoval(false)
	next, cmd := m.graphRemovalKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	next, _ = m.Update(cmd())
	m = next.(Model)
	if !strings.Contains(m.notice.text, "archive refused") || m.mp.removed["shop"] {
		t.Fatal("failure hidden or failed node removed")
	}
}
func TestGraphDeclutterLiveState(t *testing.T) {
	m := mapModel(120, 34, declutterFixture())
	m.snap.Agents = nil
	for i, status := range []string{"offline", "idle", "busy", "needs you"} {
		m.snap.Agents = append(m.snap.Agents, protocol.AgentView{SessionID: fmt.Sprint(i), AgentID: "builder", Repo: protocol.RepoInfo{Project: "shop"}, Online: i > 0, Status: status, LastActive: t0.Unix()})
		m.applyMap(mapMsg{view: declutterFixture(), at: t0})
		n, _ := m.mapNode("shop")
		if got := m.graphLiveRole(n); got != status {
			t.Fatalf("role %s want %s", got, status)
		}
		if m.graphDormant(n) {
			t.Fatal("recent or live session called dormant")
		}
		if got := m.graphRowState("shop", n); got != status {
			t.Fatalf("list row shows %q, want %q", got, status)
		}
	}
	m.snap.Agents = []protocol.AgentView{{AgentID: "builder", LastActive: t0.Add(-31 * 24 * time.Hour).Unix()}}
	m.applyMap(mapMsg{view: declutterFixture(), at: t0})
	n, _ := m.mapNode("shop")
	if !m.graphDormant(n) {
		t.Fatal("old offline session not dormant")
	}
}

func declutterScreenModel(w, h int) Model {
	v := protocol.GraphView{}
	ref := func(k, id string) *protocol.GraphRef { return &protocol.GraphRef{Kind: k, ID: id} }
	names := []string{"shop", "api", "checkout", "accounts", "billing", "search", "catalog", "gateway", "storage", "events", "metrics", "docs", "desktop", "mobile", "tools", "deploy", "website", "support"}
	for _, name := range names {
		v.Nodes = append(v.Nodes, protocol.Node{Name: name, Ref: ref("repo", name), Owner: ref("agent", name+"-agent"), Charter: protocol.Charter{Purpose: "Build and maintain " + name + "."}}, protocol.Node{Name: name, Ref: ref("agent", name+"-agent"), Charter: protocol.Charter{Purpose: "Own changes and review delivery."}})
		v.Edges = append(v.Edges, protocol.Edge{FromRef: ref("agent", "standards"), ToRef: ref("repo", name), Kind: "depends", Mode: "auto"})
	}
	v.Nodes = append(v.Nodes, protocol.Node{Name: "standards", Ref: ref("agent", "standards")}, protocol.Node{Name: "review", Ref: ref("agent", "review")})
	for _, name := range []string{"tmp", "tmp.demo", "agent-net-scratch-test", "retired"} {
		n := protocol.Node{Name: name, Ref: ref("repo", name)}
		if name == "retired" {
			active := false
			n.Active = &active
		}
		v.Nodes = append(v.Nodes, n)
	}
	for _, pair := range [][2]string{{"shop", "accounts"}, {"api", "billing"}, {"checkout", "gateway"}, {"gateway", "docs"}, {"storage", "deploy"}, {"shop", "api"}} {
		v.Edges = append(v.Edges, protocol.Edge{FromRef: ref("repo", pair[0]), ToRef: ref("repo", pair[1]), Kind: "depends"})
	}
	m := mapModel(w, h, v)
	m.snap.Agents = nil
	for i, name := range names {
		status := "idle"
		if i == 0 {
			status = "needs you"
		}
		if i == 1 || i == 4 {
			status = "busy"
		}
		m.snap.Agents = append(m.snap.Agents, protocol.AgentView{SessionID: name + "-session", AgentID: name + "-agent", Repo: protocol.RepoInfo{Project: name}, Online: i < 14, Status: status, LastActive: t0.Add(-time.Hour).Unix()})
	}
	for _, name := range []string{"standards", "review"} {
		m.snap.Agents = append(m.snap.Agents, protocol.AgentView{SessionID: name + "-session", AgentID: name, Online: true, Status: "idle"})
	}
	m.applyMap(mapMsg{view: v, at: t0})
	m.tab = graphTab
	m.mp.selected = "shop"
	return m
}

func TestGraphRemovalKeepsQuitKey(t *testing.T) {
	m := declutterScreenModel(80, 24)
	m.mp.removal = &graphRemoval{question: "Remove temporary repo for good?"}
	m = keys(m, "ctrl+c")
	if !m.quitting {
		t.Fatal("confirmation swallowed ctrl+c")
	}
}

func TestGraphMergedNodeKeepsDeliveryAssignments(t *testing.T) {
	m := mapModel(120, 34, declutterFixture())
	m.applyMap(mapMsg{view: declutterFixture(), at: t0})
	if owners := strings.Join(m.graphDeliveryOwners("shop"), " "); !strings.Contains(owners, "accept: builder") {
		t.Fatalf("merged delivery owner lost: %s", owners)
	}
	m.mp.selected = "shop"
	if card := ansi.Strip(strings.Join(m.mapFocusView(120, 34), "\n")); !strings.Contains(card, "builder ──▶ accepts") {
		t.Fatalf("card lost the agent's internal assignment:\n%s", card)
	}
}
