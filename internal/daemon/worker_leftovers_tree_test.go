package daemon

import (
	"reflect"
	"sort"
	"testing"
)

func fakeLeftoverTree(cwd string) (map[int]procView, map[int]string) {
	table := map[int]procView{}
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
