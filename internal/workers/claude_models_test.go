package workers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// claudeListedNode is a node whose stored Claude list is older than the models
// Claude Code knows: it has no 5.6 ids. Claude Code has no list command, so
// the list must not decide whether a Claude id may run.
func claudeListedNode(t *testing.T) (*Coordinator, protocol.NodeView) {
	t.Helper()
	nodes := []protocol.NodeView{{NodeID: "n1", Hostname: "box", Online: true,
		Harnesses: []protocol.HarnessInfo{{Name: "claude", SignedIn: "yes"}}}}
	_, c := openTestCoordinator(t, CoordDeps{
		AgentStored: func(string) (protocol.AgentView, bool, error) {
			return protocol.AgentView{NodeID: "n1"}, true, nil
		},
		Nodes:          func() ([]protocol.NodeView, error) { return nodes, nil },
		NodesWithState: func() ([]protocol.NodeView, error) { return nodes, nil },
		NodeOnline:     func(string) bool { return true },
		NodeConn: func(string) NodeCall {
			return func(context.Context, string, any) (json.RawMessage, error) {
				return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{
					{Name: "claude", Models: []string{"haiku", "opus", "sonnet", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}}}})
			}
		},
		ModelUsage:      func(string, string, time.Duration) (map[string]int, error) { return nil, nil },
		FailedModels:    func(string, string) (map[string]time.Time, error) { return nil, nil },
		SucceededModels: func(string, string) (map[string]time.Time, error) { return nil, nil },
	})
	return c, nodes[0]
}

// A profile add for Claude takes an alias or a well-formed id, even one the
// stored list lacks, and refuses a name that is not a Claude id.
func TestProfileAddClaudeModelIDs(t *testing.T) {
	for _, tt := range []struct {
		model, want string
	}{
		{"claude-sonnet-5-6", "claude-sonnet-5-6"},
		{"claude-sonnet-7-1", "claude-sonnet-7-1"},
		{"sonnet", "claude-sonnet-5-6"},
	} {
		t.Run(tt.model, func(t *testing.T) {
			c, _ := claudeListedNode(t)
			frame := protocol.WorkerProfileFrame{WorkerProfileRequest: protocol.WorkerProfileRequest{
				Name: "claude " + tt.model, Harness: "claude", Model: tt.model}, Requester: "s1"}
			got, err := c.ProfileAction(context.Background(), "n1", "worker.profile.add", frame)
			if err != nil {
				t.Fatalf("profile add failed: %v", err)
			}
			if profile, ok := got.(protocol.WorkerProfile); !ok || profile.Model != tt.want {
				t.Fatalf("profile = %+v, want model %s", got, tt.want)
			}
		})
	}
	for _, model := range []string{"claude-sonnet", "gpt-6"} {
		t.Run("refused "+model, func(t *testing.T) {
			c, _ := claudeListedNode(t)
			frame := protocol.WorkerProfileFrame{WorkerProfileRequest: protocol.WorkerProfileRequest{
				Name: "bad", Harness: "claude", Model: model}, Requester: "s1"}
			_, err := c.ProfileAction(context.Background(), "n1", "worker.profile.add", frame)
			if err == nil || !strings.Contains(err.Error(), "is not a Claude model id") {
				t.Fatalf("a non-Claude name was accepted or unclear: %v", err)
			}
		})
	}
}

// A worker start for Claude sends an alias as its newest id and a well-formed
// id unchanged. It does not rank against the stored list.
func TestWorkerStartClaudeModelIDs(t *testing.T) {
	c, node := claudeListedNode(t)
	hi := &protocol.HarnessInfo{Name: "claude", SignedIn: "yes", Models: []string{"claude-sonnet-5-5"}}
	for _, tt := range []struct {
		model, want string
	}{
		{"sonnet", "claude-sonnet-5-6"},
		{"claude-sonnet-7-1", "claude-sonnet-7-1"},
	} {
		got, _, err := c.ResolveWorkerModel(&node, hi, "claude", tt.model, "", nil)
		if err != nil || got != tt.want {
			t.Fatalf("ResolveWorkerModel(%q) = %q, %v; want %q", tt.model, got, err, tt.want)
		}
	}
	if _, _, err := c.ResolveWorkerModel(&node, hi, "claude", "gpt-6", "", nil); err == nil || !strings.Contains(err.Error(), "is not a Claude model id") {
		t.Fatalf("a non-Claude name started on Claude: %v", err)
	}
}
