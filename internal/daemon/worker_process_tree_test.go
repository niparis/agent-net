package daemon

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func separateGroupWorker(t *testing.T, settings ...WorkerSettings) (*workerNode, protocol.WorkerStartResult, fakeOCRecord) {
	t.Helper()
	childDir := t.TempDir()
	t.Setenv("FAKE_OC_SEPARATE_CHILD_DIR", childDir)
	var root, child atomic.Int64
	oldList, oldTable := processList, processTable
	processList = func() []int { return []int{int(root.Load()), int(child.Load())} }
	processTable = func() (map[int]procView, error) {
		table := map[int]procView{}
		for _, pid := range processList() {
			if pid > 1 {
				if v, err := readProcView(pid); err == nil {
					table[pid] = v
				}
			}
		}
		return table, nil
	}
	t.Cleanup(func() { processList, processTable = oldList, oldTable })
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.Tick = time.Hour
	if len(settings) > 0 {
		set = settings[0]
	}
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "say ok"})
	rec := readFake(t, repo)
	root.Store(int64(rec.Pid))
	child.Store(int64(rec.ChildPid))
	if rec.ChildPid <= 1 {
		t.Fatal("fake worker did not start its child")
	}
	token, _ := procToken(rec.ChildPid)
	t.Cleanup(func() {
		if now, alive := procToken(rec.ChildPid); alive && now == token {
			_ = syscall.Kill(rec.ChildPid, syscall.SIGKILL)
		}
	})
	if pgid, err := syscall.Getpgid(rec.ChildPid); err != nil || pgid != rec.ChildPid {
		t.Fatalf("child group = %d, %v", pgid, err)
	}
	eventually(t, "child ignores TERM", func() bool { _, err := os.Stat(filepath.Join(childDir, "ready")); return err == nil })
	return w, res, rec
}

func TestWorkerStopKillsChildInSeparateProcessGroup(t *testing.T) {
	w, res, rec := separateGroupWorker(t)
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res.SessionID})
	eventually(t, "child in a separate group is gone", func() bool { return !alive(rec.ChildPid) })
	eventually(t, "worker is gone", func() bool { return !alive(rec.Pid) })
}

func TestWorkerHandbackKillsChildInSeparateProcessGroup(t *testing.T) {
	w, res, rec := separateGroupWorker(t)
	worker := w.d.workerBySession(res.SessionID)
	if worker == nil {
		t.Fatal("worker is missing")
	}
	w.d.endWorker(worker, protocol.StopHandback)
	eventually(t, "child in a separate group is gone", func() bool { return !alive(rec.ChildPid) })
	eventually(t, "worker is gone", func() bool { return !alive(rec.Pid) })
}

func TestWorkerStopKeepsDescendantsWhenHarnessExitsDuringStats(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "exit-on-stats")
	t.Setenv("FAKE_OC_EXIT_ON_STATS_FILE", gate)
	set := shortSet
	set.Tick = time.Hour
	w, res, rec := separateGroupWorker(t, set)
	worker := w.d.workerBySession(res.SessionID)
	if worker == nil {
		t.Fatal("worker is missing")
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	releaseWrite := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseWrite)
	w.d.wmu.Lock()
	hold := w.d.workerWrites.next(func() { close(entered); <-release })
	w.d.wmu.Unlock()
	go hold()
	<-entered
	stopped := make(chan error, 1)
	go func() {
		_, err := w.cli.call("worker_stop", protocol.WorkerStopRequest{Session: res.SessionID})
		stopped <- err
	}()
	eventually(t, "the worker begins stopping", func() bool {
		w.d.wmu.Lock()
		defer w.d.wmu.Unlock()
		return worker.stopping
	})
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	releaseWrite()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	eventually(t, "the worker end completes", func() bool { return w.d.workerCount() == 0 })
	if alive(rec.Pid) {
		t.Fatalf("harness %d did not exit during stats", rec.Pid)
	}
	if alive(rec.ChildPid) {
		t.Fatalf("child %d survived when its harness exited during stats", rec.ChildPid)
	}
}

func TestWorkerEndKillsDescendantsAfterHarnessExits(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "exit-on-stats")
	t.Setenv("FAKE_OC_EXIT_ON_STATS_FILE", gate)
	set := shortSet
	set.Tick = time.Hour
	w, _, rec := separateGroupWorker(t, set)
	w.d.checkWorkers(t.Context())
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	w.d.checkWorkers(t.Context())
	eventually(t, "the harness exits", func() bool { return !alive(rec.Pid) })
	w.d.checkWorkers(t.Context())
	eventually(t, "the worker end completes", func() bool { return w.d.workerCount() == 0 })
	if alive(rec.ChildPid) {
		t.Fatalf("child %d survived after its harness exited", rec.ChildPid)
	}
}
