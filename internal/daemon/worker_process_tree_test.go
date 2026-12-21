package daemon

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func separateGroupWorker(t *testing.T) (*workerNode, protocol.WorkerStartResult, fakeOCRecord) {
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
	w := startWorkerNode(t, g, shortSet, nil)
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
