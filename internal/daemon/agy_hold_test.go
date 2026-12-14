package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// agyScreenTranscriptHint is an idle prompt under a finished reply that happens
// to name one of agy's working hints. The footer's left side is blank, as it is
// while background tasks run.
const agyScreenTranscriptHint = "● The dialog closes with esc to cancel.\r\n\r\n" +
	agyRule + "\r\n> \r\n" + agyRule + "\r\n" +
	"                           auto · Gemini 4 Neon · high · 1 task(s) · /tasks\r\n"

// backgroundRig is idleRig with work still running: the screen has to prove the
// main prompt is idle before anything is typed.
func backgroundRig(t *testing.T, screen string) *agyHerdrRig {
	t.Helper()
	r := idleRig(t)
	r.hook(t, "Stop", false)
	r.setScreen(t, screen)
	return r
}

// The transcript stays on the screen for as long as the session is idle, so a
// working hint read from it held every message until the owner typed.
func TestAgyTypesWhenTheTranscriptNamesAWorkingHint(t *testing.T) {
	r := backgroundRig(t, agyScreenTranscriptHint)
	if res := r.deliver("m_hint", "step reminder"); !typedOK(res) {
		t.Fatalf("delivery: %+v", res)
	}
}

// A message with a tab can only go with a hook. It must not keep the messages
// behind it from being typed, because an idle agy sends no hook by itself.
func TestAgyUntypeableMessageDoesNotBlockTheQueue(t *testing.T) {
	r := idleRig(t)
	r.queueDirect("m_tab", "a\tb")
	r.queueDirect("m_plain", "plain words")
	eventually(t, "the message behind it is typed", func() bool {
		r.adapter().refresh()
		return strings.Contains(r.typed(), "plain words")
	})
}

// A skip that wakes the discovery loop makes the loop skip and wake again, with
// no pause, for as long as the hold lasts.
func TestAgyHeldMessageDoesNotStartAnotherPass(t *testing.T) {
	r := idleRig(t)
	r.setScreen(t, agyScreenDraft)
	// An adapter that is not started keeps what would wake its loop.
	a := newAgyAdapter(r.n.d)
	select {
	case <-a.kick:
	default:
	}
	a.pending["main"] = []protocol.Message{{ID: "m_held", Body: "held"}}
	a.typeQueued(protocol.SessionInfo{Harness: "agy", NativeID: "main", PID: r.cmd.Process.Pid, Status: "idle"}, false)
	if r.screenReads() == 0 || len(a.kick) != 0 {
		t.Fatalf("screen reads %d, passes asked for %d, want some and none", r.screenReads(), len(a.kick))
	}
}

func TestAgyHeldDeliverySaysWhy(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		rig              func(*testing.T) *agyHerdrRig
	}{
		{name: "draft", want: "waiting: the input box shows a draft", rig: func(t *testing.T) *agyHerdrRig {
			r := idleRig(t)
			r.setScreen(t, agyScreenDraft)
			return r
		}},
		{name: "no input box", want: "waiting: no input box on the screen", rig: func(t *testing.T) *agyHerdrRig {
			return backgroundRig(t, "agy is drawing\r\n")
		}},
		{name: "working", want: "waiting: the screen shows agy working", rig: func(t *testing.T) *agyHerdrRig {
			return backgroundRig(t, agyScreenStaleHintWorking)
		}},
		{name: "control characters", body: "a\tb", want: "waiting: the message has control characters that cannot be typed", rig: idleRig},
		{name: "the owner's herdr", want: "waiting: no pane of agent-net's herdr runs this session", rig: func(t *testing.T) *agyHerdrRig {
			r := startAgyInHerdr(t, false)
			r.hook(t, "SessionStart", false)
			r.hook(t, "Stop", true)
			r.settle(t)
			return r
		}},
		{name: "herdr fails", want: "waiting: herdr did not answer", rig: func(t *testing.T) *agyHerdrRig {
			r := idleRig(t)
			if err := os.Remove(filepath.Join(r.f.dir, "panes")); err != nil {
				t.Fatal(err)
			}
			return r
		}},
		{name: "unreadable screen", want: "waiting: cannot read the pane's screen", rig: func(t *testing.T) *agyHerdrRig {
			r := idleRig(t)
			if err := os.Remove(filepath.Join(r.f.dir, "screen")); err != nil {
				t.Fatal(err)
			}
			return r
		}},
		{name: "suspended", want: "waiting: agy is not in the foreground of its pane", rig: func(t *testing.T) *agyHerdrRig {
			r := idleRig(t)
			r.suspend(t)
			return r
		}},
		{name: "another process", want: "waiting: the last Stop hook is from another agy process", rig: func(t *testing.T) *agyHerdrRig {
			r := idleRig(t)
			// A discovery pass finds the live process again and puts its start
			// back. Hold the passes off until the case ends. This cleanup runs
			// before the daemon's stop, which waits for the pass.
			a := r.adapter()
			a.refreshMu.Lock()
			t.Cleanup(a.refreshMu.Unlock)
			d := r.n.d
			d.mu.Lock()
			defer d.mu.Unlock()
			e := d.agyEvents["main"]
			e.ProcessStart = "another"
			d.agyEvents["main"] = e
			return r
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.rig(t)
			body := tc.body
			if body == "" {
				body = "step reminder"
			}
			res := r.deliver("m_why", body)
			if !res.Queued || res.Detail != tc.want || r.typed() != "" {
				t.Fatalf("delivery %+v, typed %q, want detail %q", res, r.typed(), tc.want)
			}
		})
	}
}

// sendToAgy stores a message from another node's session to the rig's agy
// session and hands it to the rig's daemon, as the gateway does.
func sendToAgy(t *testing.T, r *agyHerdrRig, body string) protocol.Message {
	t.Helper()
	var id string
	eventually(t, "agy registered", func() bool { id = r.n.d.SessionID("agy", "main"); return id != "" })
	fa := &fakeAdapter{harness: "fake"}
	sender := startNode(t, r.g, nodeOpts{adapter: fa})
	fa.setSessions(fakeSession("sender", "sender"))
	eventually(t, "sender registered", func() bool { return sender.d.SessionID("fake", "sender") != "" })
	sent, _, err := r.g.gw.Store().StoreMessage(protocol.MsgSend{Sender: sender.d.SessionID("fake", "sender"), Recipient: id, Body: body, IdempotencyKey: "held-reason"})
	if err != nil {
		t.Fatal(err)
	}
	r.n.d.onDeliver(context.Background(), sent)
	return sent
}

// The sender reads why the message waits, and the daemon log has one line each
// time that reason changes, not one per discovery pass.
func TestAgyHeldReasonReachesTheSenderAndTheLogOncePerChange(t *testing.T) {
	r := backgroundRig(t, agyScreenDraft)
	sent := sendToAgy(t, r, "step reminder")
	detail := func() string {
		m, _, err := r.g.gw.Store().Message(sent.ID)
		if err != nil {
			t.Fatal(err)
		}
		return m.DeliveryDetail
	}
	waits := func(why string) {
		t.Helper()
		eventually(t, "the sender reads "+why, func() bool {
			r.adapter().refresh()
			return detail() == "waiting: "+why
		})
		r.adapter().refresh()
		if n := strings.Count(r.n.logs.String(), "agy pid "+itoa(r.cmd.Process.Pid)+"): "+why); n != 1 {
			t.Fatalf("%d log lines for %q, want 1:\n%s", n, why, r.n.logs.String())
		}
	}
	waits("the input box shows a draft")
	r.setScreen(t, "agy is drawing\r\n")
	waits("no input box on the screen")
	r.setScreen(t, agyScreenEmpty)
	eventually(t, "typed once the prompt is idle", func() bool {
		r.adapter().refresh()
		return detail() == agyTypedDetail && strings.Contains(r.typed(), "step reminder")
	})
}

// The owner clears the draft in agy's input box and nothing tells the daemon:
// no hook fires for a screen. The held message is typed on the adapter's own
// read of the pane, with no discovery pass to make it happen.
func TestAgyTypesAfterTheDraftClearsWithNoHook(t *testing.T) {
	r := idleRig(t)
	a := r.adapter()
	// Hold every discovery pass off, so only the scheduled read can type. The
	// cleanup unlocks before the daemon stop that waits for the pass.
	a.refreshMu.Lock()
	t.Cleanup(a.refreshMu.Unlock)
	r.setScreen(t, agyScreenDraft)
	if res := r.deliver("m_draft", "held words"); res.Detail != agyHoldDraft {
		t.Fatalf("delivery while the box has a draft: %+v", res)
	}
	r.setScreen(t, agyScreenEmpty)
	eventually(t, "the message is typed once the draft is gone", func() bool {
		return strings.Contains(r.typed(), "held words")
	})
	eventually(t, "the read stops once nothing waits", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.rechecks) == 0 && len(a.pending["main"]) == 0
	})
}

// An agy process whose Stop hook never came looks busy for ever, and no pass
// reads its pane again: the owner sees an idle window with an empty box while
// the message waits. The scheduled read proves the prompt idle from the screen
// and types.
func TestAgyTypesWhenTheStopHookNeverCame(t *testing.T) {
	r := idleRig(t)
	r.hook(t, "PreInvocation", false)
	if res := r.deliver("m_lost", "after a lost Stop"); res.Detail != agyWaitingDetail {
		t.Fatalf("delivery to a busy session: %+v", res)
	}
	eventually(t, "the message is typed although no Stop came", func() bool {
		return strings.Contains(r.typed(), "after a lost Stop")
	})
}

// A hold that lasts must not be read in a loop, and a session with nothing
// waiting must not be read at all. The read doubles its wait each time.
func TestAgyHeldRecheckBacksOffAndStops(t *testing.T) {
	r := backgroundRig(t, agyScreenDraft)
	a := r.adapter()
	if res := r.deliver("m_draft", "held words"); res.Detail != agyHoldDraft {
		t.Fatalf("delivery while the box has a draft: %+v", res)
	}
	wait := func() time.Duration {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.rechecks["main"] == nil {
			return 0
		}
		return a.rechecks["main"].wait
	}
	if got := wait(); got != agyRecheckFirst {
		t.Fatalf("first read waits %v, want %v", got, agyRecheckFirst)
	}
	eventually(t, "the next read waits twice as long", func() bool { return wait() == 2*agyRecheckFirst })
	r.setScreen(t, agyScreenEmpty)
	eventually(t, "the message is typed", func() bool { return strings.Contains(r.typed(), "held words") })
	eventually(t, "no read is scheduled once nothing waits", func() bool { return wait() == 0 })
	a.recheckLater("main")
	if got := wait(); got != 0 {
		t.Fatalf("a read was scheduled with nothing waiting: %v", got)
	}
}
