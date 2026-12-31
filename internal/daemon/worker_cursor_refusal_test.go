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

// cursorRefusalLine is the refusal the real cursor-agent 2026.12.23 printed on
// stderr, on the line before its exit.
const cursorRefusalLine = "ActionRequiredError: Muse Ember 1.1 is not included in your weekly usage Buy credits or switch to a Grok model to continue."

// cursorRefuseFirstRun refuses the first run only, whichever model it is for.
// refusal is the shell that prints the refusal and then ends the run. Later
// runs answer with a result.
func cursorRefuseFirstRun(dir, refusal string) string {
	marker := shellQuote(filepath.Join(dir, "refused"))
	pid := shellQuote(filepath.Join(dir, "refused.pid"))
	return `if [ ! -e ` + marker + ` ]; then
  : > ` + marker + `
  echo $$ > ` + pid + `
` + refusal + `fi
printf '%s\n' '{"type":"system","subtype":"init","session_id":"conv-cursor-ok"}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"conv-cursor-ok","result":"Allowed task complete.\ncomplete: yes","usage":{"inputTokens":500,"outputTokens":120,"cacheReadTokens":100,"cacheWriteTokens":20}}'
`
}

// cursorRefuseOnce is the refusal as the real cursor-agent gave it: the line on
// stderr, then exit 1. A helper it had started kept stdout and stderr open, so
// the process ended but its output did not.
func cursorRefuseOnce(dir string) string {
	return cursorRefuseFirstRun(dir, `  printf '%s\n' "`+cursorRefusalLine+`" >&2
  sleep 120 &
  exit 1
`)
}

// cursorRefuseAndStayAlive prints the refusal on stderr and keeps the process
// alive, which the real one did for minutes in an earlier run.
func cursorRefuseAndStayAlive(dir string) string {
	return cursorRefuseFirstRun(dir, `  printf '%s\n' "`+cursorRefusalLine+`" >&2
  exec sleep 120
`)
}

// cursorLeavesChildAfterResult answers with a result, then exits 0. It first
// prints a warning on stderr, which is no refusal. A helper it had started keeps
// stdout and stderr open after the process ends.
const cursorLeavesChildAfterResult = `printf '%s\n' 'warning: a newer cursor-agent is available' >&2
printf '%s\n' '{"type":"system","subtype":"init","session_id":"conv-cursor-child"}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"conv-cursor-child","result":"Allowed task complete.\ncomplete: yes","usage":{"inputTokens":500,"outputTokens":120,"cacheReadTokens":100,"cacheWriteTokens":20}}'
sleep 120 &
`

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
	g, w, dir := startCursorFakeNode(t, cursorRefuseAndStayAlive, "fake-cursor-a", "fake-cursor-b")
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

// A successful run that leaves a child holding its output open hands back at
// once, with its full result. The child must not hold the run open.
func TestCursorSuccessfulRunWithLingeringChildHandsBackAtOnce(t *testing.T) {
	g, w, _ := startCursorFakeNode(t, func(string) string { return cursorLeavesChildAfterResult }, "fake-cursor-a", "fake-cursor-b")
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "cursor", Model: "auto", Task: "Do cursor work", Isolation: protocol.IsolationWorktree})

	var notice string
	eventuallyDetail(t, "the successful run's hand-back notice", func() string {
		return "\nnotice:\n" + notice
	}, func() bool {
		for _, n := range w.messagesOf(t, w.ownerID()) {
			if n.From == res.SessionID && strings.Contains(n.Body, "Allowed task complete.") {
				notice = n.Body
				return true
			}
		}
		return false
	})
	if !strings.Contains(notice, "status: done") {
		t.Errorf("a successful run must hand back as done:\n%s", notice)
	}
	w.workerStopped(t, g, protocol.StopHandback)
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

// appendCursorTestFile appends text to path (creating it if needed).
func appendCursorTestFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// stdout and stderr have a file tail each. A stderr line that arrives in the
// middle of a stdout line must not split it, so the refusal on stdout is still
// read.
func TestCursorStderrDoesNotSplitAStdoutLine(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "cursor-events.jsonl")
	errPath := filepath.Join(dir, "cursor-stderr.log")
	c := &cursorConn{}
	outTail := openCursorFileTail(outPath, 0, cursorStdoutLineMax, func(line []byte, offset int64) {
		c.eventAt(line, offset)
	})
	defer outTail.close()
	errTail := openCursorFileTail(errPath, 0, cursorStderrLineMax, func(line []byte, offset int64) {
		c.plainLineAt(line, true, offset)
	})
	defer errTail.close()

	appendCursorTestFile(t, outPath, "ActionRequiredError: Muse Ember 1.1 is not included in your weekly ")
	outTail.drain()
	appendCursorTestFile(t, errPath, "warning: a newer cursor-agent is available\n")
	errTail.drain()
	appendCursorTestFile(t, outPath, "usage Buy credits or switch to a Grok model to continue.\n")
	outTail.drain()
	errTail.drain()
	errTail.flush()
	outTail.flush()
	if !c.refused {
		t.Fatalf("the stdout refusal was split by a stderr line; failure = %q", c.failure)
	}
	if strings.Contains(c.failure, "newer cursor-agent") {
		t.Errorf("a stderr line leaked into the stdout failure: %q", c.failure)
	}
}

// A refusal on stderr counts when its line ends, and flush reads a last line
// that has no newline. A stderr line that is no refusal is no failure.
func TestCursorStderrRefusalIsReadAtItsEnd(t *testing.T) {
	errPath := filepath.Join(t.TempDir(), "cursor-stderr.log")
	c := &cursorConn{}
	errTail := openCursorFileTail(errPath, 0, cursorStderrLineMax, func(line []byte, offset int64) {
		c.plainLineAt(line, true, offset)
	})
	defer errTail.close()

	appendCursorTestFile(t, errPath, "warning: a newer cursor-agent is available\n")
	errTail.drain()
	if c.refused || c.failure != "" {
		t.Fatalf("a warning on stderr marked the run: refused=%v failure=%q", c.refused, c.failure)
	}
	appendCursorTestFile(t, errPath, cursorRefusalLine)
	errTail.drain()
	if c.refused {
		t.Fatal("a refusal line without its newline must wait for the newline or the flush")
	}
	errTail.flush()
	if !c.refused || !strings.Contains(c.failure, "not included in your weekly usage") {
		t.Errorf("the flushed refusal: refused=%v failure=%q", c.refused, c.failure)
	}
}

// A turn that has its result is not refused. A helper that outlives the result
// can still print to stderr, and a line there is no refusal of the model.
func TestCursorLineAfterTheResultIsNoRefusal(t *testing.T) {
	errPath := filepath.Join(t.TempDir(), "cursor-stderr.log")
	c := &cursorConn{completed: true}
	errTail := openCursorFileTail(errPath, 0, cursorStderrLineMax, func(line []byte, offset int64) {
		c.plainLineAt(line, true, offset)
	})
	defer errTail.close()

	appendCursorTestFile(t, errPath, cursorRefusalLine+"\n")
	errTail.drain()
	errTail.flush()
	if c.refused || c.failure != "" {
		t.Errorf("a line after the result marked the completed turn: refused=%v failure=%q", c.refused, c.failure)
	}
}

// stderr keeps no line longer than cursorStderrLineMax, so a stream of text
// without newlines cannot grow the buffer. Such a line is no refusal.
func TestCursorStderrDropsAnOverlongLine(t *testing.T) {
	errPath := filepath.Join(t.TempDir(), "cursor-stderr.log")
	c := &cursorConn{}
	errTail := openCursorFileTail(errPath, 0, cursorStderrLineMax, func(line []byte, offset int64) {
		c.plainLineAt(line, true, offset)
	})
	defer errTail.close()

	long := strings.Repeat("x", cursorStderrLineMax+1)
	appendCursorTestFile(t, errPath, long+" "+cursorRefusalLine+"\n")
	errTail.drain()
	if c.refused {
		t.Fatal("an overlong stderr line was read as a refusal")
	}
	if len(errTail.partial) != 0 {
		t.Errorf("the stderr tail keeps %d bytes after its line ended", len(errTail.partial))
	}
	if errTail.drop {
		t.Error("the stderr tail stayed in drop mode after its line ended")
	}
}

// A tail opened at a saved offset reads only the lines written after it.
func TestCursorFileTailReadsFromSavedOffset(t *testing.T) {
	errPath := filepath.Join(t.TempDir(), "cursor-stderr.log")
	first := cursorRefusalLine + "\n"
	second := "warning: after restart\n"
	appendCursorTestFile(t, errPath, first+second)

	c := &cursorConn{}
	var seen []string
	errTail := openCursorFileTail(errPath, int64(len(first)), cursorStderrLineMax, func(line []byte, offset int64) {
		seen = append(seen, string(line))
		c.plainLineAt(line, true, offset)
	})
	defer errTail.close()

	errTail.drain()
	errTail.flush()
	if len(seen) != 1 || seen[0] != "warning: after restart" {
		t.Fatalf("seen = %q, want only [\"warning: after restart\"]", seen)
	}
	if c.refused || c.failure != "" {
		t.Errorf("line before saved offset was read: refused=%v failure=%q", c.refused, c.failure)
	}
	if c.stderrOffset != int64(len(first)+len(second)) {
		t.Errorf("stderrOffset = %d, want %d", c.stderrOffset, len(first)+len(second))
	}
}
