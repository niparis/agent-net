package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// cursorFakeScript builds a fake cursor-agent. Each run appends the model it
// was started with to dir/models.log, then runs body. The prompt may span
// lines, so the log keeps only the model, one line per run.
func cursorFakeScript(dir, body string) string {
	return "#!/bin/sh\n" + `model=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then model="$2"; fi
  shift
done
echo "$model" >> ` + shellQuote(filepath.Join(dir, "models.log")) + "\n" + body
}

// cursorRefuseOnce refuses the first run only, whichever model it is for. The
// refusal is the plain line the real cursor-agent prints, and the process then
// stays alive, as the real one did for minutes. Later runs answer with a
// result.
func cursorRefuseOnce(dir string) string {
	marker := shellQuote(filepath.Join(dir, "refused"))
	pid := shellQuote(filepath.Join(dir, "refused.pid"))
	return `if [ ! -e ` + marker + ` ]; then
  : > ` + marker + `
  echo $$ > ` + pid + `
  echo "ActionRequiredError: Muse Ember 1.1 is not included in your weekly usage Buy credits or switch to a Grok model to continue."
  exec sleep 30
fi
echo '{"type":"system","subtype":"init","session_id":"conv-cursor-ok"}'
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"conv-cursor-ok","result":"Allowed task complete.\ncomplete: yes","usage":{"inputTokens":500,"outputTokens":120,"cacheReadTokens":100,"cacheWriteTokens":20}}'
`
}

// cursorFailsOnTheWay ends every run with an error result. The error is not a
// refusal.
const cursorFailsOnTheWay = `echo '{"type":"result","subtype":"error","is_error":true,"session_id":"conv-cursor-broken","result":"Tool crashed"}'
exit 0
`

// startCursorFakeNode starts a worker node whose cursor-agent is the fake that
// script builds, with the given models in its inventory. Each model gets a
// profile and the same score. It returns the gateway, the node and the fake's
// folder.
func startCursorFakeNode(t *testing.T, script func(dir string) string, models ...string) (*testGateway, *workerNode, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "cursor-agent")
	writeExecutable(t, bin, cursorFakeScript(dir, script(dir)))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.StartTimeout = scaled(20 * time.Second)
	// The idle limit must not be what ends a refused run. The fake stays alive
	// after the refusal, so a run that waits for its process never ends here.
	set.Idle = 10 * time.Minute
	w := startWorkerNodeWithDetect(t, g, set, cursorInventoryWith(models...), func(c *Config) {
		c.HarnessPaths = map[string]string{"cursor": bin}
	})
	w.register(t, newRepo(t, "shop"))
	score := 42.3
	for _, m := range models {
		if err := g.gw.Store().AddWorkerProfile(protocol.WorkerProfile{Name: m, Harness: "cursor", Model: m, AddedBy: w.ownerID()}, "owner"); err != nil {
			t.Fatal(err)
		}
		w.cli.mustCall(protocol.OpScoresSet, protocol.ScoreSetRequest{Model: m, Score: &score})
	}
	return g, w, dir
}

func cursorInventoryWith(models ...string) func(context.Context) []protocol.HarnessInfo {
	return func(context.Context) []protocol.HarnessInfo {
		return []protocol.HarnessInfo{{Name: "cursor", SignedIn: "yes", Models: models}}
	}
}

// cursorRefusedProcess returns the process ID of the refused run. The fake
// writes it before it prints the refusal.
func cursorRefusedProcess(t *testing.T, dir string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "refused.pid"))
	if err != nil {
		t.Fatalf("read refused run's pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("refused run's pid %q: %v", raw, err)
	}
	return pid
}

// cursorProcessGone waits until the process has exited. A refused run that
// the daemon ends must not leave cursor-agent alive.
func cursorProcessGone(t *testing.T, pid int) {
	t.Helper()
	eventually(t, "the refused cursor-agent process is gone", func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
}

// cursorRunModels returns the model of each cursor-agent run, in order.
func cursorRunModels(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "models.log"))
	if err != nil {
		t.Fatalf("read models log: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// A refused automatic start moves to the next model at once. cursor-agent
// prints the refusal and stays alive, so the daemon must act on the line, not
// wait for the process to end.
func TestCursorRefusedAutomaticStartMovesToTheNextModelAtOnce(t *testing.T) {
	g, w, dir := startCursorFakeNode(t, cursorRefuseOnce, "fake-cursor-a", "fake-cursor-b")
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "cursor", Model: "auto", Task: "Do cursor work", Isolation: protocol.IsolationWorktree})
	w.workerStopped(t, g, protocol.StopModelFails)
	cursorProcessGone(t, cursorRefusedProcess(t, dir))

	var first, next string
	eventuallyDetail(t, "the refused start's notice and the next model's report", func() string {
		return "\nfirst notice:\n" + first + "\nnext report:\n" + next
	}, func() bool {
		for _, n := range w.messagesOf(t, w.ownerID()) {
			switch {
			case n.From == res.SessionID && strings.Contains(n.Body, "not included in your weekly usage"):
				first = n.Body
			case n.From != res.SessionID && strings.Contains(n.Body, "Allowed task complete."):
				next = n.Body
			}
		}
		return first != "" && next != ""
	})
	if !strings.Contains(first, movedToNextModelNote) {
		t.Errorf("the refused start does not say it moves on:\n%s", first)
	}
	runs := cursorRunModels(t, dir)
	if len(runs) != 2 || runs[0] != res.Model || runs[1] == res.Model {
		t.Errorf("cursor-agent runs = %q, want the refused model %q, then another model", runs, res.Model)
	}
}

// An explicit model cannot move, so its refused run ends at once with the
// refusal as its failure. It does not wait for the process to end.
func TestCursorRefusedExplicitStartEndsAtOnce(t *testing.T) {
	g, w, dir := startCursorFakeNode(t, cursorRefuseOnce, "fake-cursor-a", "fake-cursor-b")
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "cursor", Model: "fake-cursor-a", Task: "Do cursor work", Isolation: protocol.IsolationWorktree})
	w.workerStopped(t, g, protocol.StopModelFails)
	cursorProcessGone(t, cursorRefusedProcess(t, dir))

	var notice string
	eventuallyDetail(t, "the refused start's failure notice", func() string {
		return "\nnotice:\n" + notice
	}, func() bool {
		for _, n := range w.messagesOf(t, w.ownerID()) {
			if n.From == res.SessionID && strings.Contains(n.Body, "not included in your weekly usage") {
				notice = n.Body
				return true
			}
		}
		return false
	})
	if !strings.Contains(notice, "status: failed") || strings.Contains(notice, movedToNextModelNote) {
		t.Errorf("an explicit refused start must end as failed without a move:\n%s", notice)
	}
}

// A run that fails for another reason, an error result that is no refusal,
// hands back as failed and does not move to another model, as before.
func TestCursorRunThatFailsForAnotherReasonDoesNotMove(t *testing.T) {
	_, w, _ := startCursorFakeNode(t, func(string) string { return cursorFailsOnTheWay }, "fake-cursor-a", "fake-cursor-b")
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "cursor", Model: "auto", Task: "Do cursor work", Isolation: protocol.IsolationWorktree})

	var notice string
	eventuallyDetail(t, "the failed run's hand-back notice", func() string {
		return "\nnotice:\n" + notice
	}, func() bool {
		for _, n := range w.messagesOf(t, w.ownerID()) {
			if n.From == res.SessionID && strings.Contains(n.Body, "cursor-agent result: Tool crashed") {
				notice = n.Body
				return true
			}
		}
		return false
	})
	if !strings.Contains(notice, "status: failed") || strings.Contains(notice, movedToNextModelNote) {
		t.Errorf("a run that fails for another reason must hand back as failed without a move:\n%s", notice)
	}
}
