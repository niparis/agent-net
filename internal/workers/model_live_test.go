package workers

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A live list is read once and reused, the filter is applied on every read, and
// an offline machine is a refusal the caller sees.
func TestLiveModelsCachesAndFilters(t *testing.T) {
	calls := 0
	_, c := openTestCoordinator(t, CoordDeps{
		NodeConn: func(nodeID string) NodeCall {
			if nodeID != "n1" {
				return nil
			}
			return func(context.Context, string, any) (json.RawMessage, error) {
				calls++
				return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{
					{Name: "opencode", Models: []string{"a/one", "b/two"}}}})
			}
		},
	})
	node := protocol.NodeView{NodeID: "n1", Hostname: "box"}
	if _, err := c.LiveModels(context.Background(), node, "opencode", ""); err != nil {
		t.Fatal(err)
	}
	got, err := c.LiveModels(context.Background(), node, "opencode", "one")
	if err != nil || calls != 1 || len(got.Harnesses) != 1 || len(got.Harnesses[0].Models) != 1 || got.Harnesses[0].Models[0] != "a/one" {
		t.Fatalf("cached filtered live list: %+v calls=%d %v", got, calls, err)
	}
	if _, err := c.LiveModels(context.Background(), protocol.NodeView{NodeID: "n2", Hostname: "away"}, "opencode", ""); err == nil {
		t.Fatal("an offline machine answered")
	}
}
