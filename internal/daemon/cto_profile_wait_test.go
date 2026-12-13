package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/gateway"
	"github.com/niparis/agent-net/internal/protocol"
)

// The CTO's merged worker_profile_add shares the concrete handler, so it must
// keep the long profile call wait and name the CTO session as the requester.
// The plain 20 s wait gave up before the gateway finished checking a model, and
// the owner session made the profile look like the owner's own change.
func TestCTOWorkerProfileAddWaitsAndNamesTheCTOSession(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var wait time.Duration
	var requester string
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ != "worker.profile.add" {
				return nil, false, nil
			}
			wait = callWait(ctx)
			frame, _ := params.(protocol.WorkerProfileFrame)
			requester = frame.Requester
			return json.RawMessage(`{"name":"strong","harness":"opencode","model":"fake/m1"}`), true, nil
		}
	})
	words := "add the strong worker profile"
	ctoOwnerSays(t, w.d, "please "+words)
	ctoID := w.d.ctoSessionID()
	if ctoID == "" {
		t.Fatal("the CTO session is not registered")
	}
	raw, _ := json.Marshal(map[string]any{
		"area": "worker_profile_add", "name": "strong", "harness": "opencode",
		"model": "fake/m1", "owner_words": words,
	})
	if _, err := w.d.runCTOToolRaw(context.Background(), "settings_change", raw); err != nil {
		t.Fatal(err)
	}
	if wait < gateway.ProfileCheckTimeout {
		t.Fatalf("the add waited %s, less than the gateway's check limit %s", wait, gateway.ProfileCheckTimeout)
	}
	if requester != ctoID {
		t.Fatalf("requester = %q, want the CTO session %q", requester, ctoID)
	}
}
