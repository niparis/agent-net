package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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

// setCharter sets a repo value and waits until the daemon has heard of it, so a
// turn after it reads the new charter and not the old one.
func (r *agyWorkModeRig) setCharter(t *testing.T, attr, value string) {
	t.Helper()
	before := r.n.d.charterEpoch.Load()
	if err := r.g.gw.Store().SetCharter("demo", attr, value, "owner"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the daemon heard of the charter change", func() bool { return r.n.d.charterEpoch.Load() != before })
}

func (r *agyWorkModeRig) setWorkMode(t *testing.T, mode string) {
	t.Helper()
	r.setCharter(t, protocol.AttrWorkMode, mode)
}

// The first turn of an agy session carries its full charter, with the work mode
// line in it. agy reads no other charter text, so this is its only copy.
func TestAgyFirstTurnGetsTheFullCharter(t *testing.T) {
	r := startAgyWorkModeRig(t)
	r.setWorkMode(t, protocol.WorkModeWorkersCode)
	r.setCharter(t, "rules", "repo house rule: plain English")
	got := r.turn(t)
	if !strings.Contains(got, demoWorkModeLine) || !strings.Contains(got, "repo house rule: plain English") {
		t.Fatalf("first turn lacks the charter:\n%s", got)
	}
	if !strings.HasPrefix(got, "[agent-net]") {
		t.Fatalf("the charter is not marked as agent-net's:\n%s", got)
	}
}

// The charter is in the transcript after the first turn, so later turns carry
// nothing while it stays the same.
func TestAgySecondTurnGetsNoCharter(t *testing.T) {
	r := startAgyWorkModeRig(t)
	r.setWorkMode(t, protocol.WorkModeWorkersCode)
	if got := r.turn(t); got == "" {
		t.Fatal("first turn got no charter")
	}
	if got := r.turn(t); got != "" {
		t.Fatalf("second turn got a charter again:\n%s", got)
	}
}

// A changed charter is sent again, with the change notice before the new text.
func TestAgyChangedCharterIsResentWithTheNotice(t *testing.T) {
	r := startAgyWorkModeRig(t)
	r.setWorkMode(t, protocol.WorkModeWorkersCode)
	r.setCharter(t, "rules", "repo house rule: plain English")
	r.turn(t)
	r.setCharter(t, "rules", "Plain words only.")
	got := r.turn(t)
	if !strings.HasPrefix(got, protocol.CharterChangedNotice) || !strings.Contains(got, "Plain words only.") {
		t.Fatalf("changed charter not resent with the notice:\n%s", got)
	}
	if strings.Contains(got, "repo house rule: plain English") {
		t.Fatalf("the old text came back:\n%s", got)
	}
}

// The charter counts as sent only when the hook's reply is written. A reply that
// failed to write leaves the next turn to send the charter again.
func TestAgyCharterCountsOnlyOnceTheReplyIsWritten(t *testing.T) {
	r := startAgyWorkModeRig(t)
	r.setWorkMode(t, protocol.WorkModeWorkersCode)
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": "PreInvocation", "workspacePaths": []string{r.cwd}, "fullyIdle": false})
	reply, err := r.n.d.prepareAntigravityHook(raw, r.cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reply.value["injectSteps"]; !ok {
		t.Fatal("the first turn injected no charter")
	}
	reply.confirm(errors.New("write failed"))
	if got := r.turn(t); got == "" {
		t.Fatal("a reply that was never written counted as sent")
	}
}

// The default mode adds nothing to a turn, so a normal prompt costs no tokens.
func TestAgyTurnInTheDefaultModeGetsNoWorkModeLine(t *testing.T) {
	r := startAgyWorkModeRig(t)
	r.setWorkMode(t, protocol.WorkModeOnRequest)
	got := r.turn(t)
	if protocol.WorkModeTextLine(got) != "" {
		t.Fatalf("the default mode injected a work mode line:\n%s", got)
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
// Claude policy answer, the Codex developer instructions and the agy charter the
// agy hook sends.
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
	codex := r.n.d.codexStartBlock(ctx, "", "demo", "")
	if got := protocol.WorkModeTextLine(codex); got != demoWorkModeLine {
		t.Errorf("codex line %q in:\n%s", got, codex)
	}
	r.n.d.mu.Lock()
	sid := r.n.d.sessions[key("claude", "claude-1")].sessionID
	r.n.d.mu.Unlock()
	charter, _, ok := r.n.d.agyCharterRead(sid)
	if !ok {
		t.Fatal("agy charter read failed")
	}
	if got := protocol.WorkModeTextLine(charter); got != demoWorkModeLine {
		t.Errorf("agy line %q", got)
	}
}
