package daemon

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"syscall"
	"testing"
)

func fakeLeftoverTree(cwd string) (map[int]procView, map[int]string) {
	table := map[int]procView{1: {PID: 1, UID: 0}}
	for pid := 10; pid <= 14; pid++ {
		table[pid] = procView{PID: pid, PPID: pid - 1, UID: 42, Token: "token"}
	}
	table[10] = procView{PID: 10, PPID: 1, UID: 42, Token: "token"}
	return table, map[int]string{10: cwd}
}

func TestWorkerLeftoverTree(t *testing.T) {
	for _, cwd := range []string{"/workers/w_one", "/workers/w_one (deleted)"} {
		table, cwds := fakeLeftoverTree(cwd)
		got := workerLeftoverTree(table, cwds, "/workers/w_one", 42, 999, nil)
		sort.Ints(got)
		if !reflect.DeepEqual(got, []int{10, 11, 12, 13, 14}) {
			t.Fatalf("cwd %q: got %v", cwd, got)
		}
	}
}

func TestWorkerLeftoverTreeProtectsLive(t *testing.T) {
	table, cwds := fakeLeftoverTree("/workers/w_one")
	got := workerLeftoverTree(table, cwds, "/workers/w_one", 42, 999, map[int]bool{12: true})
	sort.Ints(got)
	if !reflect.DeepEqual(got, []int{10, 11}) {
		t.Fatalf("got %v", got)
	}
}

func TestWorkerLeftoverTreeOutsideWorktree(t *testing.T) {
	table, cwds := fakeLeftoverTree("/workers/w_other")
	if got := workerLeftoverTree(table, cwds, "/workers/w_one", 42, 999, nil); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestWorkerLeftoverContinuingWorktree(t *testing.T) {
	d := &Daemon{workers: map[string]*worker{"new": {id: "new", worktree: "/workers/w_one"}}}
	if !d.workerWorktreeInUse(workerRow{ID: "old", Worktree: "/workers/w_one"}) {
		t.Fatal("continuing worker must protect its worktree")
	}
}

func TestWorkerLeftoverOtherUser(t *testing.T) {
	table, cwds := fakeLeftoverTree("/workers/w_one")
	v := table[12]
	v.UID = 43
	table[12] = v
	got := workerLeftoverTree(table, cwds, "/workers/w_one", 42, 999, nil)
	sort.Ints(got)
	if !reflect.DeepEqual(got, []int{10, 11}) {
		t.Fatalf("got %v", got)
	}
}

func fakeCleanupOps() (workerCleanupOps, *[]int, *[]string) {
	table, cwds := fakeLeftoverTree("/workers/w_one")
	table[20] = procView{PID: 20, PPID: 1, UID: 42, Token: "token"}
	table[21] = procView{PID: 21, PPID: 1, UID: 42, Token: "token"}
	table[22] = procView{PID: 22, PPID: 1, UID: 42, Token: "token"}
	cwds[20] = "/workers/w_other"
	cwds[21] = "/home/user"
	cwds[22] = "/home/user"
	var signals []int
	var logs []string
	alive := map[int]bool{}
	for pid := range table {
		alive[pid] = true
	}
	return workerCleanupOps{
		self: 999, uid: 42,
		list:  func() []int { return []int{10, 11, 12, 13, 14, 20, 21, 22} },
		table: func() (map[int]procView, error) { return table, nil },
		cwds:  func([]int) map[int]string { return cwds },
		args: func(pid int) []string {
			if pid == 21 || pid == 22 {
				return []string{"view", "session"}
			}
			return nil
		},
		view:    func(pid int) (procView, error) { return table[pid], nil },
		active:  func(int) bool { return false },
		started: func(pid int) bool { return pid == 22 },
		token:   func(pid int) (string, bool) { return "token", alive[pid] },
		signal: func(pid int, sig syscall.Signal) error {
			if sig != syscall.SIGTERM {
				panic("unexpected signal")
			}
			signals = append(signals, pid)
			alive[pid] = false
			return nil
		},
		log: func(s string, args ...any) { logs = append(logs, fmt.Sprintf(s, args...)) },
	}, &signals, &logs
}

func TestWorkerLeftoverSignals(t *testing.T) {
	ops, signals, _ := fakeCleanupOps()
	n := killWorkerLeftoverWith(workerRow{Worktree: "/workers/w_one", NativeID: "session"}, ops)
	sort.Ints(*signals)
	if n != 6 || !reflect.DeepEqual(*signals, []int{10, 11, 12, 13, 14, 22}) {
		t.Fatalf("ended %d, signals %v", n, *signals)
	}
}

func TestWorkerLeftoverLiveAncestor(t *testing.T) {
	ops, signals, _ := fakeCleanupOps()
	oldTable := ops.table
	ops.table = func() (map[int]procView, error) {
		table, err := oldTable()
		table[9] = procView{PID: 9, PPID: 1, UID: 42, Token: "token"}
		root := table[10]
		root.PPID = 9
		table[10] = root
		return table, err
	}
	ops.active = func(pid int) bool { return pid == 9 }
	killWorkerLeftoverWith(workerRow{Worktree: "/workers/w_one"}, ops)
	if len(*signals) != 0 {
		t.Fatalf("live worker descendants signaled: %v", *signals)
	}
}

func TestWorkerLeftoverTableError(t *testing.T) {
	ops, signals, logs := fakeCleanupOps()
	ops.table = func() (map[int]procView, error) { return nil, errors.New("scan failed") }
	if n := killWorkerLeftoverWith(workerRow{Worktree: "/workers/w_one", NativeID: "session"}, ops); n != 0 || len(*signals) != 0 || len(*logs) != 1 {
		t.Fatalf("ended %d, signals %v, logs %v", n, *signals, *logs)
	}
}

func BenchmarkWorkerLeftoverScan(b *testing.B) {
	table := make(map[int]procView, 1500)
	cwds := make(map[int]string, 1500)
	for i := 10; i < 1510; i++ {
		table[i] = procView{PID: i, PPID: 1, UID: 42, Token: "token"}
		cwds[i] = "/other"
	}
	cwds[10] = "/workers/w_one"
	b.Run("before", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for pid := range table {
				_ = sessionLeftover(nil, cwds[pid], "", "/workers/w_one")
			}
		}
	})
	b.Run("after", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			workerLeftoverTree(table, cwds, "/workers/w_one", 42, 999, nil)
			workerLeftoverTree(table, cwds, "/workers/w_one", 42, 999, nil)
		}
	})
}
