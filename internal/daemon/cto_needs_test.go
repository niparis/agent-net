package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestCTONeedsYouThroughGateway(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	eventually(t, "connected", func() bool { return n.d.Connected() })
	st := g.gw.Store()
	for i := 0; i < 50; i++ {
		_, err := st.UpsertSession(n.d.cfg.NodeID, protocol.SessionInfo{Harness: "pi", NativeID: fmt.Sprintf("wait-%d", i), Name: "builder", Status: "idle", Cwd: "/src/project", Repo: protocol.RepoInfo{Project: "project"}, Waiting: &protocol.Waiting{Kind: "question", Text: strings.Repeat("x", 200), Since: time.Now().Unix() - 10}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := n.d.runCTOToolRaw(context.Background(), "needs_you", json.RawMessage(`{}`)); err == nil {
		t.Fatal("CTO read owner-only waiting questions")
	}
}
