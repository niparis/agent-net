package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// policyCounter is a daemon whose gateway counts policy.get calls.
func policyCounter(t *testing.T) (*Daemon, *int, *time.Time) {
	t.Helper()
	gets := 0
	d := &Daemon{cfg: Config{testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		switch typ {
		case "policy.get":
			gets++
			return json.RawMessage(`{"project":"demo","charter":"agent line"}`), true, nil
		case "context.get":
			return json.RawMessage(`{"charter":"node line"}`), true, nil
		}
		return nil, false, nil
	}}}
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	d.policy.now = func() time.Time { return now }
	return d, &gets, &now
}

// Without a charter change the epoch stays, so decisions a few seconds apart
// share one policy.get: freshness comes from the epoch, not the clock. The
// 20 decisions span 40 s. The turn policy and the scopes keep one entry each.
func TestPolicyDecisionsInsideTheTTLMakeOneGatewayCall(t *testing.T) {
	d, gets, now := policyCounter(t)
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		*now = now.Add(2 * time.Second)
		d.policyOf(ctx, "s_one")
		d.scopesOf(ctx, "s_one")
	}
	if *gets != 2 {
		t.Fatalf("policy.get calls = %d, want 2 (one per cache); before the change a 2 s TTL made 40", *gets)
	}
}

// A charter change the gateway announced is read at once, far inside the TTL.
func TestPolicyReadsAgainAtOnceAfterACharterEpochBump(t *testing.T) {
	d, gets, _ := policyCounter(t)
	ctx := context.Background()
	d.policyOf(ctx, "s_one")
	d.scopesOf(ctx, "s_one")
	d.charterEpoch.Add(1)
	d.policyOf(ctx, "s_one")
	d.scopesOf(ctx, "s_one")
	if *gets != 4 {
		t.Fatalf("policy.get calls = %d, want 4 (both caches read again after the bump)", *gets)
	}
}

// A note or an agent change made through this daemon alters the policy of the
// session, so both caches go.
func TestForgetSessionDropsBothCaches(t *testing.T) {
	d, gets, _ := policyCounter(t)
	ctx := context.Background()
	d.policyOf(ctx, "s_one")
	d.scopesOf(ctx, "s_one")
	d.forgetSession("s_one")
	d.policyOf(ctx, "s_one")
	d.scopesOf(ctx, "s_one")
	if *gets != 4 {
		t.Fatalf("policy.get calls = %d, want 4", *gets)
	}
}
