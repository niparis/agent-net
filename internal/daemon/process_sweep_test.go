package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestSweepStopsOnlyOldOrphansOfEndedWorkers(t *testing.T) {
	d, st, root := newStateCleanupDaemon(t)
	d.cfg.claudeRosterPath = os.DevNull
	now := time.Now()
	paths := map[int]string{}
	for i, id := range []string{"w_old", "w_live", "w_recent"} {
		path := filepath.Join(root, "worktrees", id)
		ended := now.Add(-2 * time.Hour)
		if id == "w_recent" {
			ended = now.Add(-30 * time.Minute)
		}
		if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`, id, root, path, "agent-net/"+id, ended.UnixNano()); err != nil {
			t.Fatal(err)
		}
		paths[401+i] = filepath.Join(path, "src")
	}
	paths[404] = filepath.Join(root, "elsewhere")
	d.cfg.WorkerTmp = filepath.Join(root, "worker-tmp")
	paths[405], paths[406] = filepath.Join(d.cfg.WorkerTmp, "owned"), filepath.Join(d.cfg.WorkerTmp, "unknown")
	d.sessions = map[string]*localSession{"live": {info: protocol.SessionInfo{PID: 499, Cwd: paths[402]}}}
	table := map[int]procView{}
	live := map[int]bool{}
	for pid := 401; pid <= 406; pid++ {
		table[pid] = procView{PID: pid, PPID: 1, UID: os.Getuid(), EUID: os.Getuid(), Token: fmt.Sprint(pid), Started: now.Add(-3 * time.Hour), Command: "fake process"}
		live[pid] = true
	}
	oldCWDs := processCWDs
	processCWDs = func([]int) map[int]string { return paths }
	t.Cleanup(func() { processCWDs = oldCWDs })
	oldEnv := setProcessEnviron(func(pid int) []string {
		if pid == 405 {
			return []string{"AGENT_NET_WORKER=w_old"}
		}
		return nil
	})
	t.Cleanup(func() { setProcessEnviron(oldEnv) })
	var signalled []int
	var logs []string
	ops := workerCleanupOps{
		self: os.Getpid(), uid: os.Getuid(),
		table: func() (map[int]procView, error) { return table, nil },
		cwds:  func([]int) map[int]string { return paths },
		view:  func(pid int) (procView, error) { return table[pid], nil },
		token: func(pid int) (string, bool) { return table[pid].Token, live[pid] },
		signal: func(pid int, sig syscall.Signal) error {
			if sig != syscall.SIGTERM {
				t.Fatalf("unexpected signal %v", sig)
			}
			signalled = append(signalled, pid)
			live[pid] = false
			return nil
		},
		log: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}
	d.sweepOrphansWith(context.Background(), now, ops)
	sort.Ints(signalled)
	if !reflect.DeepEqual(signalled, []int{401, 405}) {
		t.Fatalf("signalled %v, want old worktree and identified temp orphans", signalled)
	}
	if len(logs) != 2 || !strings.Contains(strings.Join(logs, "\n"), "pid=401") || !strings.Contains(strings.Join(logs, "\n"), "pid=405") || !strings.Contains(logs[0], "w_old") || !strings.Contains(logs[0], "fake process") {
		t.Fatalf("sweep log: %v", logs)
	}
	for _, line := range logs {
		t.Log(line)
	}
}
