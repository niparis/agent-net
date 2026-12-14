package gateway

import (
	"bytes"
	"log"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSlowStepDispatchCount(t *testing.T) {
	t.Parallel()
	g, logs := loggedGateway(t)
	g.delivery().SetDispatchRuns(60)
	g.logStepDispatchCount()
	if strings.Contains(logs.String(), "step.dispatch_count") {
		t.Fatal(logs.String())
	}
	logs.Reset()
	g.delivery().SetDispatchRuns(61)
	g.logStepDispatchCount()
	if !strings.Contains(logs.String(), "event=step.dispatch_count level=debug count=61") {
		t.Fatal(logs.String())
	}
	if g.delivery().SwapDispatchRuns() != 0 {
		t.Fatal("count not reset")
	}
}

func TestSlowRequestAndLoopLog(t *testing.T) {
	t.Parallel()
	g, logs := loggedGateway(t)
	logs.Reset()
	g.slowRequest("graph.view", "test-node", time.Now().Add(-250*time.Millisecond))
	if strings.Count(logs.String(), "event=slow") != 1 || !strings.Contains(logs.String(), "method=graph.view ms=") || !strings.Contains(logs.String(), "node=test-node") {
		t.Fatal(logs.String())
	}
	logs.Reset()
	g.slowLoop("expiry", time.Now().Add(-250*time.Millisecond))
	if strings.Count(logs.String(), "event=slow") != 1 || !strings.Contains(logs.String(), "loop=expiry ms=") {
		t.Fatal(logs.String())
	}
}

func TestSlowExpiryNamesStep(t *testing.T) {
	t.Parallel()
	g, logs := loggedGateway(t)
	// A write held elsewhere makes the first step that writes the slow one.
	tx, err := g.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	release := time.AfterFunc(400*time.Millisecond, func() { _ = tx.Rollback() })
	defer release.Stop()
	g.expiryTick(t.Context())
	if !regexp.MustCompile(`event=slow loop=expiry ms=\d+ step=[a-z_]+:\d+ms`).MatchString(logs.String()) {
		t.Fatal(logs.String())
	}
}

// logBuffer is a log sink the tests can read while the gateway still writes.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *logBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func loggedGateway(t *testing.T) (*Gateway, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	g, err := New(Options{DataDir: filepath.Join(t.TempDir(), "gateway"), Version: "v0.4.145", Logger: log.New(logs, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	return g, logs
}
