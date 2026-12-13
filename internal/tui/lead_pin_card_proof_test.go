package tui

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/gateway"
	"github.com/niparis/agent-net/internal/protocol"
)

// TestReplacedLeadPinCardProofScenario shows the Graph card of a Repo whose
// lead pin names a replaced session: the card does not name that session. The
// card data comes from a real gateway store. Frames at 80x24 and 120x34 go to
// AGENT_NET_PROOF_DIR when it is set.
func TestReplacedLeadPinCardProofScenario(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gw.db")
	st, err := gateway.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := st.CreateNode("h1", "linux")
	if err != nil {
		t.Fatal(err)
	}
	lead, err := st.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "lead", Status: "idle",
		Cwd: "/work/demo", Repo: protocol.RepoInfo{Root: "/work/demo", Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// The state the tree self-check reports: a pin left on a replaced session.
	for _, q := range []string{
		`UPDATE agents SET lead_session=?1 WHERE id=(SELECT lead_agent_id FROM repos WHERE id='demo')`,
		`UPDATE sessions SET name='old-lead',replaced_by='s_next',online=0 WHERE id=?1`,
	} {
		if res, err := db.Exec(q, lead); err != nil {
			t.Fatal(err)
		} else if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("%s changed %d rows", q, n)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// A gateway turns the typed Graph on at start; the store reads it on open.
	if _, err := db.Exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES('graph_ref_gate','1',0)`); err != nil {
		t.Fatal(err)
	}
	if st, err = gateway.OpenStore(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	graph, err := st.GraphForRefWithPlaces(nil, true)
	if err != nil {
		t.Fatal(err)
	}

	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		w, h := size[0], size[1]
		m := openMap(t, mapModel(w, h, protocol.GraphView{Nodes: graph.Nodes, Edges: graph.Edges}))
		m.mp.selected = graphRefKey(&protocol.GraphRef{Kind: "repo", ID: "demo"})
		frame := ansi.Strip(m.testView())
		if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			capture := fmt.Sprintf("build: %s\nstep: open the Graph card of Repo demo at %dx%d\naction: open the TUI graph, select Repo demo\nexpected: the place line does not name the replaced session old-lead\nerrors: none\n\n%s\n",
				os.Getenv("AGENT_NET_PROOF_BUILD"), w, h, frame)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("replaced-lead-pin-%dx%d.txt", w, h)), []byte(capture), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if !strings.Contains(frame, "★ demo") || strings.Contains(frame, "old-lead") {
			t.Errorf("%dx%d: want the card of Repo demo without old-lead:\n%s", w, h, frame)
		}
	}
}
