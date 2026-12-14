package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/delivery"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestSessionUpsertDoesNotWaitForSlowDispatch(t *testing.T) {
	r := newDeliveryRig(t)
	r.reviewByNode()
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	finished := make(chan error, 1)
	r.g.deliveryOnce.Do(func() {
		r.g.deliveryCoord.Store(delivery.NewCoordinator(r.s.delivery(), delivery.CoordDeps{
			DispatchNudge: func(_ context.Context, _ protocol.Message) {
				select {
				case <-entered:
				default:
					close(entered)
					<-release
				}
			},
		}))
	})
	t.Cleanup(func() { r.g.delivery().Close() })
	go func() {
		_, err := deliveryCall[protocol.ChangeSubmitResult](r, r.a, protocol.FrameChangeSubmit, r.workerSubmit("feature/slow-node", commitA))
		finished <- err
	}()
	<-entered
	defer func() {
		releaseOnce.Do(func() { close(release) })
		if err := <-finished; err != nil {
			t.Error(err)
		}
	}()
	raw, err := json.Marshal(protocol.SessionUpsert{Session: protocol.SessionInfo{
		Harness: "claude", NativeID: "caller", Status: "busy",
		Repo: protocol.RepoInfo{Root: "/code/demo", Project: "demo"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := r.g.handle(context.Background(), &nodeConn{id: r.a}, "session.upsert", raw)
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		releaseOnce.Do(func() { close(release) })
		<-result
		t.Fatal("session.upsert waited for an unrelated dispatch")
	}
}

func TestHandbackNoticeBeforeDispatchKeepsItsStep(t *testing.T) {
	r := newDeliveryRig(t)
	r.reviewByNode()
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	r.g.deliveryOnce.Do(func() {
		r.g.deliveryCoord.Store(delivery.NewCoordinator(r.s.delivery(), delivery.CoordDeps{
			DispatchNudge: r.g.dispatchNudge,
			BeginNudgeBatch: func(ctx context.Context, seed protocol.Message) (context.Context, func()) {
				ctx, flush := r.g.beginNudgeBatch(ctx, seed)
				return ctx, func() {
					select {
					case <-entered:
					default:
						close(entered)
						<-release
					}
					flush()
				}
			},
		}))
	})
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }); r.g.delivery().Close() })
	first := make(chan struct{})
	go func() { defer close(first); r.g.dispatchStepTasks(context.Background()) }()
	<-entered
	c := r.handback("feature/early-notice")
	r.doneNotice(c)
	releaseOnce.Do(func() { close(release) })
	<-first
	r.g.dispatchStepTasks(context.Background())
	got := r.inbox(r.caller)
	if len(got) != 1 || !strings.Contains(got[0], c.ID) || !strings.Contains(got[0], "step:") {
		t.Fatalf("want one hand-back notice with its step, got %q", got)
	}
	if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
		var id string
		if err := r.s.db.QueryRow(`SELECT id FROM messages WHERE recipient=? AND batch_id='' AND state IN ('stored','dispatched')`, r.caller).Scan(&id); err != nil {
			t.Fatal(err)
		}
		m, ok, err := r.s.Message(id)
		if err != nil || !ok {
			t.Fatalf("read hand-back: found=%v err=%v", ok, err)
		}
		m.Body = strings.NewReplacer(c.ID, "ch_fixture", r.worker, "s_fixture").Replace(m.Body)
		m.Batch = nil
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "worker-handback.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDispatchCoalescesBurstAndDeliversEveryTask(t *testing.T) {
	r := newDeliveryRig(t)
	for _, owner := range []struct{ step, node string }{{"review", "reviewer"}, {"test", "tester"}} {
		if err := r.s.AddArchitect(owner.node, "owner"); err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: owner.step, Node: owner.node}, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	passes := make(chan struct{}, 16)
	messages := make(chan protocol.Message, 32)
	r.g.deliveryOnce.Do(func() {
		r.g.deliveryCoord.Store(delivery.NewCoordinator(r.s.delivery(), delivery.CoordDeps{
			LogLine:       func(event string, kv ...any) { t.Log(event, kv) },
			DispatchNudge: func(_ context.Context, m protocol.Message) { messages <- m },
			BeginNudgeBatch: func(ctx context.Context, _ protocol.Message) (context.Context, func()) {
				return ctx, func() {
					select {
					case <-entered:
					default:
						close(entered)
						<-release
					}
					passes <- struct{}{}
				}
			},
		}))
	})
	coordinator := r.g.delivery()
	t.Cleanup(coordinator.Close)
	first := make(chan struct{})
	go func() { defer close(first); r.g.dispatchStepTasks(context.Background()) }()
	<-entered
	defer func() { releaseOnce.Do(func() { close(release) }); <-first }()
	const count = 8
	var changes []string
	for i := range count {
		request := r.workerSubmit(fmt.Sprintf("feature/burst-%d", i), commitA)
		type submitResult struct {
			result protocol.ChangeSubmitResult
			err    error
		}
		done := make(chan submitResult, 1)
		go func() {
			result, err := deliveryCall[protocol.ChangeSubmitResult](r, r.a, protocol.FrameChangeSubmit, request)
			done <- submitResult{result, err}
		}()
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatal(got.err)
			}
			changes = append(changes, got.result.Change.Change.ID)
		case <-time.After(2 * time.Second):
			releaseOnce.Do(func() { close(release) })
			<-done
			t.Fatal("submit waited for the blocked dispatch")
		}
	}
	releaseOnce.Do(func() { close(release) })
	<-first
	<-passes
	select {
	case <-passes:
	case <-time.After(2 * time.Second):
		t.Fatal("burst was not dispatched")
	}
	var total, distinct int
	if err := r.s.db.QueryRow(`SELECT count(*),count(DISTINCT change_id) FROM `+stepNoticesSQL+` WHERE session_id=?`, r.caller).Scan(&total, &distinct); err != nil {
		t.Fatal(err)
	}
	if total != count || distinct != count {
		t.Fatalf("step notices total=%d distinct=%d, want %d of each", total, distinct, count)
	}
	if runs := coordinator.SwapDispatchRuns(); runs != 2 {
		t.Fatalf("dispatch passes=%d, want 2", runs)
	}
	var body strings.Builder
	for len(messages) != 0 {
		body.WriteString((<-messages).Body)
	}
	for _, change := range changes {
		if n := strings.Count(body.String(), change); n != 1 {
			t.Errorf("fake node received change %s %d times, want once", change, n)
		}
	}
}

func TestDispatchCoalescesSustainedWritesAndDeliversLastTask(t *testing.T) {
	r := newDeliveryRig(t)
	for _, owner := range []struct{ step, node string }{{"review", "reviewer"}, {"test", "tester"}} {
		if err := r.s.AddArchitect(owner.node, "owner"); err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: owner.step, Node: owner.node}, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	r.g.stepTaskQuietWindow = 20 * time.Millisecond
	c := r.g.delivery()
	start := time.Now()
	const writes = 20
	var last string
	for i := range writes {
		last = r.submit(r.a, r.workerSubmit(fmt.Sprintf("feature/sustained-%d", i), commitA)).Change.Change.ID
	}
	eventuallyWithin(t, 5*time.Second, "last submitted task", func() bool {
		var count int
		err := r.s.db.QueryRow(`SELECT count(*) FROM `+stepNoticesSQL+` WHERE session_id=? AND change_id=?`, r.caller, last).Scan(&count)
		return err == nil && count == 1
	})
	elapsed := time.Since(start)
	runs, maxRuns := c.SwapDispatchRuns(), int64(3+elapsed/(250*time.Millisecond))
	t.Logf("%d writes, %d dispatch passes, elapsed %s", writes, runs, elapsed)
	if runs > maxRuns {
		t.Fatalf("%d writes caused %d dispatch passes in %s, want at most %d", writes, runs, elapsed, maxRuns)
	}
}

func TestDispatchSeesCommittedSessionUpsert(t *testing.T) {
	r := newDeliveryRig(t)
	seen := make(chan string, 1)
	r.g.deliveryOnce.Do(func() {
		r.g.deliveryCoord.Store(delivery.NewCoordinator(r.s.delivery(), delivery.CoordDeps{
			DueNudgeSessions: func(_ time.Duration, _ ...string) (map[string]bool, error) {
				var status string
				err := r.s.db.QueryRow(`SELECT status FROM sessions WHERE id=?`, r.caller).Scan(&status)
				seen <- status
				return nil, err
			},
		}))
	})
	t.Cleanup(func() { r.g.delivery().Close() })
	raw, err := json.Marshal(protocol.SessionUpsert{Session: protocol.SessionInfo{
		Harness: "claude", NativeID: "caller", Status: "busy",
		Repo: protocol.RepoInfo{Root: "/code/demo", Project: "demo"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.g.handle(context.Background(), &nodeConn{id: r.a}, "session.upsert", raw); err != nil {
		t.Fatal(err)
	}
	select {
	case status := <-seen:
		if status != "busy" {
			t.Fatalf("dispatch saw status %q, want committed status busy", status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dispatch did not observe the upsert")
	}
}
