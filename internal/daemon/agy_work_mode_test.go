package daemon

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The work mode line of the repo "demo", as every harness reads it.
const demoWorkModeLine = "Work mode (repo demo): prefer workers for code. Write it yourself if your lead or owner asks or it is plainly better."

// agyWorkModeRig is an interactive agy session that runs in a repo the gateway
// knows. Its gateway calls go to the real gateway, and the policy reads are
// counted, so a test can see how often a turn reads the charter.
type agyWorkModeRig struct {
	*agyHerdrRig
	mu          sync.Mutex
	policyReads int
}

func (r *agyWorkModeRig) gatewayCall(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
	if typ == "policy.get" {
		r.mu.Lock()
		r.policyReads++
		r.mu.Unlock()
	}
	return nil, false, nil
}

func (r *agyWorkModeRig) reads() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.policyReads
}

func startAgyWorkModeRig(t *testing.T) *agyWorkModeRig {
	t.Helper()
	repo := newRepo(t, "demo")
	r := &agyWorkModeRig{}
	r.agyHerdrRig = startAgyInHerdrAt(t, true, repo, func(c *Config) { c.testGatewayCall = r.gatewayCall })
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", true)
	r.adapter().refresh()
	frozen := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	r.n.d.policy.now = func() time.Time { return frozen }
	return r
}

// turn is a PreInvocation hook: the start of an agy turn. It returns the user
// message the hook injects, or "" when it injects none.
func (r *agyWorkModeRig) turn(t *testing.T) string {
	t.Helper()
	out := r.hook(t, "PreInvocation", false)
	steps, _ := out["injectSteps"].([]map[string]string)
	if len(steps) == 0 {
		return ""
	}
	return steps[0]["userMessage"]
}

// setWorkMode sets the repo's work mode and waits until the daemon has heard of
// it, so a turn after it reads the new charter and not the old one.
func (r *agyWorkModeRig) setWorkMode(t *testing.T, mode string) {
	t.Helper()
	before := r.n.d.charterEpoch.Load()
	if err := r.g.gw.Store().SetCharter("demo", protocol.AttrWorkMode, mode, "owner"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the daemon heard of the charter change", func() bool { return r.n.d.charterEpoch.Load() != before })
}

// An agy turn of a repo that prefers workers starts with the work mode line,
// as a user message the hook injects. agy reads no other charter text.
func TestAgyTurnGetsTheWorkModeLineOfItsRepo(t *testing.T) {
	r := startAgyWorkModeRig(t)
	r.setWorkMode(t, protocol.WorkModeWorkersCode)
	if got, want := r.turn(t), "[agent-net] "+demoWorkModeLine; got != want {
		t.Fatalf("turn text:\n%s\nwant:\n%s", got, want)
	}
}

// The default mode adds nothing to a turn, so a normal prompt costs no tokens.
func TestAgyTurnInTheDefaultModeGetsNoWorkModeLine(t *testing.T) {
	r := startAgyWorkModeRig(t)
	r.setWorkMode(t, protocol.WorkModeOnRequest)
	if got := r.turn(t); got != "" {
		t.Fatalf("on_request injected a line:\n%s", got)
	}
}

// Turns inside the policy cache window read the gateway no more: the first turn
// reads the charter, and the turns after it use that answer.
func TestAgyTurnsInsideTheCacheWindowReadNoMore(t *testing.T) {
	r := startAgyWorkModeRig(t)
	r.setWorkMode(t, protocol.WorkModeWorkersCode)
	r.turn(t)
	before := r.reads()
	r.turn(t)
	r.turn(t)
	if n := r.reads() - before; n != 0 {
		t.Fatalf("two turns in the cache window read the charter %d times, want 0", n)
	}
}

// Claude, Codex and agy read the same work mode line for the same charter: the
// Claude policy answer, the Codex developer instructions and the agy turn.
func TestWorkModeLineIsTheSameForClaudeCodexAndAgy(t *testing.T) {
	r := newGlobalRulesRig(t)
	if err := r.g.gw.Store().SetCharter("demo", protocol.AttrWorkMode, protocol.WorkModeWorkersCode, "owner"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), scaled(20*time.Second))
	defer cancel()

	claude := askPolicy(t, cliClient(t, r.n), protocol.PolicyRequest{Harness: "claude", NativeID: "claude-1", Prompt: "fix it"}).Charter
	if got := protocol.WorkModeTextLine(claude); got != demoWorkModeLine {
		t.Errorf("claude line %q", got)
	}
	codex := r.n.d.codexThreadInstructions(ctx, "demo")
	if got := protocol.WorkModeTextLine(codex); got != demoWorkModeLine {
		t.Errorf("codex line %q in:\n%s", got, codex)
	}
	r.n.d.mu.Lock()
	sid := r.n.d.sessions[key("claude", "claude-1")].sessionID
	r.n.d.mu.Unlock()
	if got := r.n.d.sessionWorkModeLine(sid); got != demoWorkModeLine {
		t.Errorf("agy line %q", got)
	}
}
