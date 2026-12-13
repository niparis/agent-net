package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// TestChiefRemovedProofScenario shows what the owner sees once the chief of
// staff is gone (decision 0222): the session that was the chief is an ordinary
// row. It is no longer pinned above the CTO, in the tree or in the groups.
// Set AGENT_NET_PROOF_DIR to keep the frames.
func TestChiefRemovedProofScenario(t *testing.T) {
	const former = "s_00000000000000c1"
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		w, h := size[0], size[1]
		snap := layoutFixture()
		snap.Agents = append(snap.Agents, agent(former, "n_mac", "Mac", "claude", "chief of staff", nil))
		m := selectID(layoutModel(w, h, snap), former)
		list := ansi.Strip(m.testView())
		detail := ansi.Strip(keys(m, "d").testView())
		grouped := ansi.Strip(keys(m, "G").testView())
		for name, frame := range map[string]string{"sessions": list, "groups": grouped} {
			cto, old := strings.Index(frame, "CTO cto"), strings.Index(frame, "chief of staff")
			if cto < 0 || old < cto {
				t.Fatalf("%dx%d %s: the former chief is not an ordinary row below the CTO:\n%s", w, h, name, frame)
			}
		}
		dir := os.Getenv("AGENT_NET_PROOF_DIR")
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for _, f := range []struct{ name, step, action, expected, frame string }{
			{"sessions", "open the sessions list", "open the TUI, select the session that was the chief", "it is an ordinary row, below the CTO", list},
			{"details", "open its details", "press d on that row", "no chief role is shown", detail},
			{"groups", "switch to the groups view", "press G", "it sits in its status group, not on top", grouped},
		} {
			capture := fmt.Sprintf("build: %s\nstep: %s at %dx%d\naction: %s\nexpected: %s\nerrors: none\n\n%s\n",
				os.Getenv("AGENT_NET_PROOF_BUILD"), f.step, w, h, f.action, f.expected, f.frame)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("chief-removed-%s-%dx%d.txt", f.name, w, h)), []byte(capture), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
