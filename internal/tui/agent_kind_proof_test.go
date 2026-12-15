package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// TestAgentKindProofScenario shows an agent node as a node of kind agent, the
// silent refusal to start a session in it, and the session form opening for a
// component, at the two proof sizes. It frames what the owner sees on the Graph
// after the legacy architect kind was removed.
func TestAgentKindProofScenario(t *testing.T) {
	v := protocol.GraphView{
		Nodes: []protocol.Node{
			{Name: "shop", Kind: "component", Charter: protocol.Charter{Purpose: "Storefront."},
				Sessions: []protocol.GraphSession{{ID: "s-shop", Name: "shop", Status: "idle"}}},
			{Name: "designer", Kind: "agent", Charter: protocol.Charter{Purpose: "Own the design."},
				Sessions: []protocol.GraphSession{{ID: "s-designer", Name: "designer", Status: "idle"}}},
		},
		Edges: []protocol.Edge{{From: "designer", To: "shop", Kind: "deploys", Rule: "normal"}},
	}
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			m := openMap(t, mapModel(size[0], size[1], v))
			m.mp.selected = "designer"
			card := ansi.Strip(m.testView())
			if !strings.Contains(card, "designer") || !strings.Contains(card, "agent") || strings.Contains(card, "architect") {
				t.Fatalf("agent card at %dx%d:\n%s", size[0], size[1], card)
			}

			m.mapOn = false
			m.mp.selected = "designer"
			m = keys(m, "n")
			refused := ansi.Strip(m.testView())
			if strings.Contains(refused, "New session") {
				t.Fatalf("session form opened on an agent at %dx%d:\n%s", size[0], size[1], refused)
			}

			m.mp.selected = "shop"
			m = keys(m, "n")
			opened := ansi.Strip(m.testView())
			if !strings.Contains(opened, "New session") {
				t.Fatalf("session form did not open on a component at %dx%d:\n%s", size[0], size[1], opened)
			}

			if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				for _, frame := range []struct{ name, step, view string }{
					{"open", "open the Graph, select the agent node designer", card},
					{"refused", "press n on the agent node designer", refused},
					{"component", "select the component shop and press n", opened},
				} {
					capture := fmt.Sprintf("build: %s\nsize: %dx%d\nstep: %s\nlocale: C; font: terminal cells; data: fixed legacy graph with an agent node\nerrors: none\n\n%s\n",
						os.Getenv("AGENT_NET_PROOF_BUILD"), size[0], size[1], frame.step, frame.view)
					path := filepath.Join(dir, fmt.Sprintf("agent-kind-%s-%dx%d.txt", frame.name, size[0], size[1]))
					if err := os.WriteFile(path, []byte(capture), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}
