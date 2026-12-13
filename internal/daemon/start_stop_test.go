package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A daemon whose Stop has begun takes no start, so it waits at the gateway for
// the next one. The v0.5.146 install on research launched a start while the old
// daemon was on its way out, and it failed because the plugin could not
// register before the daemon exited (2026-11-26 05:09Z).
func TestStoppingDaemonTakesNoStart(t *testing.T) {
	t.Parallel()
	d := &Daemon{bgClosed: true}
	if why, ok := d.admitStart("opencode", "", ""); ok || why == "" {
		t.Fatalf("admitted while stopping: %q %v", why, ok)
	}
}

// notStartedReason reads the report the stopped daemon left for the next one.
func notStartedReason(t *testing.T, stateDir string) string {
	t.Helper()
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	rows, err := st.readyStartOutcomes()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Kind == outcomeNotStarted {
			var p protocol.WorkerNotStarted
			if err := json.Unmarshal([]byte(row.Payload), &p); err != nil {
				t.Fatal(err)
			}
			return p.Reason
		}
	}
	t.Fatalf("no not-started report: %+v", rows)
	return ""
}

// A stop that interrupts a launch after it began is reported as a restart, not
// as a missing plugin: the harness error a stop causes reads as an install
// problem and sends the caller to run setup on a machine that is fine.
func TestStopDuringALaunchIsReportedAsARestartNotAMissingPlugin(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("FAKE_OC_NOPLUGIN", "1")
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, _ := helloPi(t, w.node, "caller", "/work/caller", true)
	startFrom(t, pi, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "interrupted task", Isolation: protocol.IsolationWorktree})
	// The launch waits for the plugin, which this fake never registers, so the
	// daemon is inside the launch when the stop starts.
	eventually(t, "the launch reached the plugin wait", func() bool {
		trees, _ := filepath.Glob(filepath.Join(w.d.worktreesDir(), "*"))
		return len(trees) == 1 && fakeOpenCodeLocation(trees[0]) != ""
	})
	w.d.Stop()

	reason := notStartedReason(t, w.cfg.StateDir)
	if !strings.Contains(reason, "daemon restart") {
		t.Errorf("reason does not say a restart interrupted the start: %q", reason)
	}
	for _, wrong := range []string{"plugin did not register", "plugin did not load", "live opencode model lookup"} {
		if strings.Contains(reason, wrong) {
			t.Errorf("reason sends the caller to reinstall: %q", reason)
		}
	}
}

// A stop that cuts the task send of a worker that already launched is reported
// the same way. The worker had no task, so it is stopped, and the caller is
// told to start again rather than that the gateway failed.
func TestStopAfterLaunchIsReportedAsARestart(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, func(c *Config) {
		c.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ == "worker.queued_start" {
				<-ctx.Done()
				return nil, true, ctx.Err()
			}
			return nil, false, nil
		}
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, _ := helloPi(t, w.node, "caller", "/work/caller", true)
	startFrom(t, pi, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "interrupted after launch", Isolation: protocol.IsolationWorktree})
	eventually(t, "the worker launched and its task send waits", func() bool {
		return len(w.logs.lines("worker.started")) == 1
	})
	w.d.Stop()

	if reason := notStartedReason(t, w.cfg.StateDir); reason != stopInterruptedStartNote {
		t.Errorf("reason %q, want %q", reason, stopInterruptedStartNote)
	}
}

// fakeOpenCodeLocation is the project folder the fake OpenCode recorded when
// the daemon loaded it, which happens right before the plugin wait.
func fakeOpenCodeLocation(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, "fake-opencode.json"))
	if err != nil {
		return ""
	}
	var rec fakeOCRecord
	if json.Unmarshal(raw, &rec) != nil {
		return ""
	}
	return rec.LocationDir
}

// Starts wait at the gateway until a machine has said it has room. A gateway
// that restarted has heard nothing, so a daemon says so as it connects.
func TestStartRightAfterAGatewayRestartDoesNotWaitForTheUsageReport(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, func(c *Config) { c.UsageReportInterval = time.Hour })
	w.register(t, newRepo(t, "shop"))
	connects := func() int { return strings.Count(w.logs.String(), "connected to gateway") }
	before := connects()
	g.stop()
	g = startGateway(t, g.dir, g.addr)
	eventually(t, "the daemon reconnected", func() bool { return connects() > before })
	// A start that reaches the gateway before the report waits there for it,
	// so only the launch is asserted.
	if _, err := w.start(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the start ran", func() bool { return w.d.workerCount() == 1 })
}

// The queue a daemon kept before the gateway held every wait is dropped at the
// upgrade, and the caller of a start still in it hears that it did not start.
func TestUpgradeReportsStartsLeftInTheOldDaemonQueue(t *testing.T) {
	t.Parallel()
	dir := seededStateDir(t)
	st, err := openState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`CREATE TABLE worker_queue(id TEXT, owner TEXT, project TEXT, harness TEXT);
		INSERT INTO worker_queue VALUES('q_old','s_owner','shop','opencode')`); err != nil {
		t.Fatal(err)
	}
	st.close()
	if why := notStartedReason(t, dir); !strings.Contains(why, "upgraded") {
		t.Fatalf("reason %q", why)
	}
	st, err = openState(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	var tables int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name='worker_queue'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("old queue still there: %d, %v", tables, err)
	}
}
