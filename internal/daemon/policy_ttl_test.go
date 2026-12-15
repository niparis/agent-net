package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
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

func TestPolicyContextFailureDoesNotSendPartialCharter(t *testing.T) {
	failed := true
	d := &Daemon{cfg: Config{testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		switch typ {
		case "policy.get":
			return json.RawMessage(`{"project":"demo","charter":"Delegated authority: merge"}`), true, nil
		case "context.get", "graph.read":
			if failed {
				return nil, true, errors.New("gateway unavailable")
			}
			return json.RawMessage(`{"charter":"Charter: rules"}`), true, nil
		}
		return nil, false, nil
	}}}
	ctx := context.Background()
	if got, ok := d.policyOf(ctx, "s_one"); !ok || got.Charter != "" {
		t.Fatalf("partial policy: %+v, ok=%v", got, ok)
	}
	if len(d.policy.cache) != 0 {
		t.Fatal("cached partial policy")
	}
	failed = false
	got, ok := d.policyOf(ctx, "s_one")
	if !ok || got.Charter != "Charter: rules\nDelegated authority: merge" {
		t.Fatalf("recovery: %+v, %v", got, ok)
	}
	if first := d.charterBlockForTurn("s_one", got.Charter); first != got.Charter {
		t.Fatalf("first send: %q", first)
	}
	if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "charter.txt"), []byte(got.Charter+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("step: recover gateway; frame: %q", got.Charter)
	if again := d.charterBlockForTurn("s_one", got.Charter); again != "" {
		t.Fatalf("second send: %q", again)
	}
}

func TestCharterSendIgnoresOnlyNeighbourChanges(t *testing.T) {
	var c charterSendState
	base := "Charter: rules\nNeighbours: one\nYour lead: alice\nDelegated authority: merge"
	if send, _ := c.take("s", base); !send {
		t.Fatal("first send missing")
	}
	if send, _ := c.take("s", strings.Replace(base, "Neighbours: one", "Neighbours: two", 1)); send {
		t.Error("neighbour change sent charter")
	}
	t.Log("step: change neighbours; frame: no charter sent")
	var planned charterSendState
	initial := planned.planSend("s", base, "")
	planned.record(initial)()
	if p := planned.planSend("s", strings.Replace(base, "Neighbours: one", "Neighbours: two", 1), ""); p.text != "" {
		t.Errorf("neighbour change planned: %q", p.text)
	}
	for _, change := range [][2]string{{"rules", "new rules"}, {"alice", "bob"}, {"merge", "release"}} {
		var state charterSendState
		state.take("s", base)
		if send, _ := state.take("s", strings.Replace(base, change[0], change[1], 1)); !send {
			t.Errorf("change %q did not send", change[0])
		}
	}
}

func TestPolicyContextFailureKeepsLastCompleteCharter(t *testing.T) {
	failed := false
	d := &Daemon{cfg: Config{testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		switch typ {
		case "policy.get":
			return json.RawMessage(`{"project":"demo","charter":"Delegated authority: merge"}`), true, nil
		case "context.get":
			if !failed {
				return json.RawMessage(`{"charter":"Charter: rules"}`), true, nil
			}
			return nil, true, errors.New("offline")
		case "graph.read":
			return nil, true, errors.New("offline")
		}
		return nil, false, nil
	}}}
	first, ok := d.policyOf(context.Background(), "s")
	if !ok {
		t.Fatal("initial policy missing")
	}
	failed = true
	d.charterEpoch.Add(1)
	stale, ok := d.policyOf(context.Background(), "s")
	if !ok || stale.Charter != first.Charter {
		t.Fatalf("stale policy: %+v, %v", stale, ok)
	}
	if d.policy.cache["s"].got.Charter != first.Charter {
		t.Fatal("partial policy replaced cache")
	}
}

func testPolicyContextFailureReturnsDecisions(t *testing.T, project string) {
	t.Helper()
	failed := true
	d := &Daemon{cfg: Config{testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		switch typ {
		case "policy.get":
			raw, err := json.Marshal(protocol.PolicyGot{Harness: "claude", Project: project, Charter: "Delegated authority: merge", ScopeRepos: map[string][]string{"agent": {"repo"}}})
			return raw, true, err
		case "context.get":
			if !failed {
				return json.RawMessage(`{"charter":"Charter: rules","notes":"Notes: saved"}`), true, nil
			}
			return nil, true, errors.New("offline")
		case "graph.read":
			return nil, true, errors.New("offline")
		}
		return nil, false, nil
	}}}
	ctx := context.Background()
	got, ok := d.policyOf(ctx, "s")
	if !ok || got.Harness != "claude" || got.Project != project || len(got.ScopeRepos["agent"]) != 1 {
		t.Fatalf("policy decisions lost: %+v, ok=%v", got, ok)
	}
	if got.Charter != "" || got.Notes != "" || len(d.policy.cache) != 0 {
		t.Fatalf("partial context returned or cached: %+v", got)
	}
	t.Logf("step: context unavailable, project=%q; policy harness=%s, scope repos=%v, charter=%q", project, got.Harness, got.ScopeRepos, got.Charter)
	if sent := d.charterBlockForTurn("s", got.Charter); sent != "" {
		t.Fatalf("partial charter sent: %q", sent)
	}
	plan := d.charterSends.planSend("s", got.Charter, got.Notes)
	d.charterSends.record(plan)()
	if plan.text != "" {
		t.Fatalf("partial charter planned: %q", plan.text)
	}
	failed = false
	got, ok = d.policyOf(ctx, "s")
	if !ok || got.Charter != "Charter: rules\nDelegated authority: merge" {
		t.Fatalf("recovery: %+v, ok=%v", got, ok)
	}
	if sent := d.charterBlockForTurn("s", got.Charter); sent != got.Charter {
		t.Fatalf("recovered charter: %q", sent)
	}
	if sent := d.charterBlockForTurn("s", got.Charter); sent != "" {
		t.Fatalf("charter sent twice: %q", sent)
	}
}

func TestPolicyContextFailurePreservesDecisions(t *testing.T) {
	testPolicyContextFailureReturnsDecisions(t, "demo")
}
func TestProjectlessPolicyContextFailurePreservesDecisions(t *testing.T) {
	testPolicyContextFailureReturnsDecisions(t, "")
}

func TestPolicyContextFailureUsesFreshDecisionsWithCachedContext(t *testing.T) {
	d, _, _ := policyCounter(t)
	ctx := context.Background()
	original, ok := d.policyOf(ctx, "s")
	if !ok {
		t.Fatal("initial policy unavailable")
	}
	entry := d.policy.cache["s"]
	entry.got.Notes = "Notes: saved"
	d.policy.cache["s"] = entry
	original.Notes = entry.got.Notes
	d.charterEpoch.Add(1)
	d.cfg.testGatewayCall = func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		if typ == "policy.get" {
			return json.RawMessage(`{"project":"demo","harness":"new","charter":"partial"}`), true, nil
		}
		return nil, true, errors.New("offline")
	}
	got, ok := d.policyOf(ctx, "s")
	if !ok || got.Harness != "new" || got.Charter != original.Charter || got.Notes != original.Notes {
		t.Fatalf("policy: %+v, ok=%v", got, ok)
	}
	if d.policy.cache["s"].got.Harness == "new" {
		t.Fatal("cached incomplete policy")
	}
}

func TestEmptyCharterDoesNotReplaceSentState(t *testing.T) {
	var d Daemon
	const charter = "Charter: rules"
	d.charterBlockForTurn("claude", charter)
	if sent := d.charterBlockForTurn("claude", ""); sent != "" {
		t.Fatalf("empty charter sent: %q", sent)
	}
	if sent := d.charterBlockForTurn("claude", charter); sent != "" {
		t.Fatalf("charter sent again: %q", sent)
	}
	first := d.charterSends.planSend("agy", charter, "")
	d.charterSends.record(first)()
	empty := d.charterSends.planSend("agy", "", "Notes: updated")
	d.charterSends.record(empty)()
	if next := d.charterSends.planSend("agy", charter, "Notes: updated"); next.text != "" {
		t.Fatalf("charter planned again: %q", next.text)
	}
}
