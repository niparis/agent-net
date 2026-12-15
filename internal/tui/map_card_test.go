package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// richGraph has a node with all nine charter fields, a long purpose, a
// wildcard edge, a deploys edge and a changed rule.
func richGraph() protocol.GraphView {
	g := fakeGraph()
	for i := range g.Nodes {
		if g.Nodes[i].Name == "tenebrae" {
			g.Nodes[i].Charter = protocol.Charter{
				Purpose:         "Research platform that turns papers, figures and strategies into a searchable library for the trading desk, with citations kept for every claim.",
				Maturity:        "mature",
				MaturityNote:    "stable since spring",
				Accepts:         "New document sources, retrieval fixes, and schema changes that keep old ids working.",
				Refuses:         "Anything that writes to the trading accounts; one-off client reports.",
				FeatureRequests: "Open an issue in the repo; the architect triages them every Monday.",

				Escalate: "Data loss, or a change of the public ids.",

				Rules: "Consumers: cogforge, shop, the nightly report job. Needs: MCP: tenebrae-library; a GPU box for embeddings. Notes: Deploys go through homelab. Keep the library read only on laptops.",
			}
			g.Nodes[i].Settings = map[string]string{
				protocol.SettingAutonomy:   protocol.AutonomyWake,
				protocol.SettingDeployRule: protocol.DeployOwner,
			}
		}
	}
	g.Edges = append(g.Edges,
		protocol.Edge{From: "*", To: "tenebrae", Kind: "depends", Rule: "normal"},
		protocol.Edge{From: "homelab", To: "tenebrae", Kind: "deploys", Rule: "auto"},
		protocol.Edge{From: "tenebrae", To: "homelab", Kind: "depends", Rule: "ask"},
	)
	return g
}

func TestMapCardShowsWildcardAsAllProjectsAndRuleOnlyWhenNotNormal(t *testing.T) {
	m := openMap(t, mapModel(120, 34, richGraph()))
	m.mp.selected = "tenebrae"
	v := ansi.Strip(m.testView())
	if !strings.Contains(v, "all projects ──▶ depends") {
		t.Fatal(v)
	}
	if strings.Contains(v, "normal") || strings.Contains(v, " * ") {
		t.Fatalf("rule normal or the raw wildcard is shown:\n%s", v)
	}
	if !strings.Contains(v, "homelab ──▶ deploys") || !strings.Contains(v, "──▶ homelab depends") {
		t.Fatal(v)
	}
}

// A card never shows a "governed by" line: governs is gone (decision 0089).
func TestMapCardHasNoGovernedByLine(t *testing.T) {
	m := openMap(t, mapModel(120, 34, richGraph()))
	for _, node := range []string{"tenebrae", "homelab"} {
		m.mp.selected = node
		if v := ansi.Strip(m.testView()); strings.Contains(v, "governed by") || strings.Contains(v, "governs") {
			t.Fatal(v)
		}
	}
}

func TestMapCardCharterShowsBlockFieldsWrappedAndNeverCut(t *testing.T) {
	m := openMap(t, mapModel(120, 55, richGraph()))
	m.mp.selected = "tenebrae"
	v := ansi.Strip(m.testView())
	for _, want := range []string{"accepts", "refuses", "feature_requests", "maturity_note", "escalate", "rules", "New document sources", "one-off client reports.", "triages them every Monday.", "nightly report job", "public ids.", "tenebrae-library", "read only on laptops."} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
}

func TestMapCardNeverWiderThanTheScreen(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}, {60, 20}, {100, 16}} {
		m := openMap(t, mapModel(size[0], size[1], richGraph()))
		for _, name := range []string{"tenebrae", "cogforge", "homelab", "trading-architect"} {
			m.mp.selected = name
			out := m.mapFocusView(size[0], size[1]-6)
			if len(out) != size[1]-6 {
				t.Fatalf("%v %s: %d rows, want %d", size, name, len(out), size[1]-6)
			}
			for _, l := range out {
				if ansi.StringWidth(l) > size[0] {
					t.Errorf("%v %s: line too wide: %q", size, name, ansi.Strip(l))
				}
			}

		}
	}
}

func TestMapCardShowsPurposeAndMaturityOnce(t *testing.T) {
	g := fakeGraph()
	g.Nodes = append(g.Nodes, protocol.Node{Name: "once", Kind: "component", Charter: protocol.Charter{
		Purpose:  "Serves exactly one purpose.",
		Maturity: "mature",
		Accepts:  "Small fixes.",
	}})
	m := openMap(t, mapModel(120, 34, g))
	m.mp.selected = "once"
	v := ansi.Strip(m.testView())
	if n := strings.Count(v, "Serves exactly one purpose."); n != 1 {
		t.Fatalf("purpose shown %d times, want 1:\n%s", n, v)
	}
	if n := strings.Count(v, "mature"); n != 1 {
		t.Fatalf("maturity shown %d times, want 1:\n%s", n, v)
	}
}

func TestMapCardCharterScrolls(t *testing.T) {
	m := openMap(t, mapModel(80, 24, richGraph()))
	m.mp.selected = "tenebrae"
	before := ansi.Strip(m.testView())
	if !strings.Contains(before, "ctrl+u/ctrl+d scroll") || strings.Contains(before, "deploy_rule") {
		t.Fatal(before)
	}
	seen := false
	for i := 0; i < 8; i++ {
		m = keys(m, "ctrl+d")
		if strings.Contains(ansi.Strip(m.testView()), "deploy_rule") {
			seen = true
		}
	}
	if !seen {
		t.Fatal(ansi.Strip(m.testView()))
	}
	// Another node starts at the top again.
	m.mp.selected = "cogforge"
	if v := ansi.Strip(m.testView()); !strings.Contains(v, "accepts") {
		t.Fatal(v)
	}
}

// cardText draws the card at a tall size so every section is visible without
// scrolling, and drops the styling.
func cardText(m Model, w, h int) string {
	return ansi.Strip(strings.Join(m.mapFocusView(w, h), "\n"))
}

func TestMapCardLegendLivesInHelp(t *testing.T) {
	m := openMap(t, mapModel(120, 55, richGraph()))
	m.mp.selected = "tenebrae"
	if strings.Contains(cardText(m, 120, 60), "Legend") {
		t.Fatal("the card still carries the legend")
	}
	if line := ansi.Strip(m.helpLine(120)); strings.Contains(line, "! legend") {
		t.Fatalf("the key line still offers the legend: %q", line)
	}
	m = keys(m, "!")
	if strings.Contains(cardText(m, 120, 60), "Legend") {
		t.Fatal("a removed key opened the legend on the card")
	}
	m.helpAll = true
	shown := ansi.Strip(strings.Join(m.helpContent(120), "\n"))
	for _, want := range []string{
		"Legend", "consumer uses provider",
		"deployer runs the app's deploys",
		"only charter field with an enforced effect", "every turn",
		"your agent reads it every turn, and a worker's brief",
	} {
		if !strings.Contains(shown, want) {
			t.Errorf("help legend lacks %q:\n%s", want, shown)
		}
	}
	for _, size := range [][2]int{{80, 24}, {120, 34}, {190, 45}} {
		wide := openMap(t, mapModel(size[0], size[1], richGraph()))
		wide.mp.selected = "tenebrae"
		for _, line := range wide.mapFocusView(size[0], size[1]-1) {
			if ansi.StringWidth(line) > size[0] {
				t.Errorf("%v: card line too wide: %q", size, ansi.Strip(line))
			}
			if strings.Contains(ansi.Strip(line), "Legend") {
				t.Errorf("%v: card still draws the legend: %q", size, ansi.Strip(line))
			}
		}
	}
}

func TestMapCardRulesShowEffectiveValuesAndOverrides(t *testing.T) {
	m := openMap(t, mapModel(120, 55, richGraph()))
	m.mp.selected = "tenebrae"
	view := cardText(m, 120, 60)
	if !strings.Contains(view, "Rules") {
		t.Fatalf("no Rules section:\n%s", view)
	}
	for _, want := range [][3]string{
		{"tests_before_merge", protocol.TestsSuiteNewTests, "maturity default"},
		{"merge_authority", protocol.MergeDelegated, "maturity default"},
		{"worker_sandbox", protocol.WorkersSandboxed, "maturity default"},
		{"deploy_rule", protocol.DeployOwner, "owner override"},
		{"autonomy", protocol.AutonomyWake, "owner override"},
	} {
		found := false
		for _, l := range strings.Split(view, "\n") {
			if strings.Contains(l, want[0]) && strings.Contains(l, want[1]) && strings.HasSuffix(strings.TrimSpace(l), want[2]) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no rule line for %s with value %q and source %q:\n%s", want[0], want[1], want[2], view)
		}
	}
}

func TestMapCardRulesWithoutMaturityAreDefaults(t *testing.T) {
	g := fakeGraph()
	g.Nodes = append(g.Nodes, protocol.Node{Name: "fresh", Kind: "component", Charter: protocol.Charter{Accepts: "Small fixes."}})
	m := openMap(t, mapModel(120, 40, g))
	m.mp.selected = "fresh"
	view := cardText(m, 120, 60)
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, "tests_before_merge") {
			if !strings.Contains(line, protocol.TestsSuite) || !strings.HasSuffix(strings.TrimSpace(line), "default") {
				t.Fatalf("line %q, want the growing default with a default mark", line)
			}
			return
		}
	}
	t.Fatalf("no tests_before_merge line:\n%s", view)
}

func TestMapCardEdgesSitInTwoCappedColumns(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}, {190, 45}} {
		m := openMap(t, mapModel(size[0], size[1], richGraph()))
		m.mp.selected = "tenebrae"
		lines := m.mapFocusView(size[0], size[1]-1)
		label := ""
		for _, line := range lines {
			if strings.Contains(line, "IN") && strings.Contains(line, "OUT") {
				label = ansi.Strip(line)
				break
			}
		}
		if label == "" {
			t.Fatalf("%v: IN and OUT are not on one row:\n%s", size, ansi.Strip(strings.Join(lines, "\n")))
		}
		if out := strings.Index(label, "OUT"); out > 62 {
			t.Fatalf("%v: OUT starts at column %d, want next to IN: %q", size, out, label)
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > size[0] {
				t.Fatalf("%v: line too wide: %q", size, ansi.Strip(line))
			}
		}
	}
}

func TestGoldenMapCard(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}, {190, 45}} {
		m := openMap(t, mapModel(size[0], size[1], richGraph()))
		m.mp.selected = "tenebrae"
		golden(t, fmt.Sprintf("map_card_%dx%d", size[0], size[1]), m.testView())
	}
}

func TestMapLegendSaysWhoReadsEachCharterField(t *testing.T) {
	v := strings.Join(strings.Fields(ansi.Strip(strings.Join(mapLegendLines(120), "\n"))), " ")
	if strings.Contains(v, "connected node") || !strings.Contains(v, "your agent reads it every turn, and a worker's brief") {
		t.Fatalf("incorrect charter legend: %s", v)
	}
}

// The Graph help overlay scrolled to the charter fields of the legend, at the
// two sizes the owner reads it at.
func TestMapLegendCharterFieldsFrames(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := keys(graphModel(size[0], size[1]), "?")
		found := false
		for i, line := range m.helpContent(size[0]) {
			if strings.Contains(ansi.Strip(line), "Charter fields") {
				m.helpScroll, found = i, true
				break
			}
		}
		if !found {
			t.Fatal("the help overlay has no charter fields")
		}
		golden(t, fmt.Sprintf("graph_help_charter_fields_%dx%d", size[0], size[1]), m.testView())
	}
}

func TestGraphCharterHelpProof(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := keys(graphModel(size[0], size[1]), "?")
		frame := ansi.Strip(m.testView())
		if strings.Contains(frame, "global charter") || !strings.Contains(frame, "charter") {
			t.Fatalf("unexpected Graph help at %dx%d:\n%s", size[0], size[1], frame)
		}
		t.Logf("step: open Graph help (?) at %dx%d\n%s", size[0], size[1], frame)
		for i := 0; i < len(m.helpContent(size[0])); i++ {
			if strings.Contains(ansi.Strip(m.testView()), "worker's brief") {
				break
			}
			m = keys(m, "down")
		}
		frame = ansi.Strip(m.testView())
		if !strings.Contains(frame, "worker's brief") || strings.Contains(frame, "first 40") {
			t.Fatalf("unexpected charter legend at %dx%d:\n%s", size[0], size[1], frame)
		}
		t.Logf("step: scroll to charter fields at %dx%d\n%s", size[0], size[1], frame)
	}
}

func TestMapCardHasNoRecentHistory(t *testing.T) {
	m := openMap(t, mapModel(120, 34, richGraph()))
	m.mp.selected = "tenebrae"
	if got := ansi.Strip(m.testView()); strings.Contains(got, "RECENT") {
		t.Fatalf("card still shows history:\n%s", got)
	}
}
