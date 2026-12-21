package daemon

import (
	"os"
	"syscall"
	"time"
)

// workerDescendants takes the tree before a harness stop can reparent it.
func (d *Daemon) workerDescendants(w *worker) []procView {
	d.wmu.Lock()
	pid, token := w.pid, w.token
	d.wmu.Unlock()
	if pid <= 1 || token == "" {
		return nil
	}
	table, err := processTable()
	if err != nil {
		d.Logf("worker.process_tree worker=%s error=%v", w.id, err)
		return nil
	}
	procs, _ := workerTreeFromTable(table, pid, token)
	return procs
}

func workerTreeFromTable(table map[int]procView, pid int, token string) ([]procView, bool) {
	root, ok := table[pid]
	if !ok || startToken(root.Token) != token || root.UID != os.Getuid() || root.EUID != os.Getuid() {
		return nil, false
	}
	children := map[int][]int{}
	for id, p := range table {
		children[p.PPID] = append(children[p.PPID], id)
	}
	seen := map[int]bool{pid: true}
	var out []procView
	var walk func(int)
	walk = func(parent int) {
		for _, id := range children[parent] {
			p := table[id]
			if seen[id] || id <= 1 || id == os.Getpid() || p.UID != os.Getuid() || p.EUID != os.Getuid() || p.Zombie || p.Token == "" {
				continue
			}
			seen[id] = true
			p.Token = startToken(p.Token)
			out = append(out, p)
			walk(id)
		}
	}
	walk(pid)
	return out, true
}

// observeWorkerTrees shares one process listing across the worker check. Keep
// only captured runs that still exist, including children already reparented.
func (d *Daemon) observeWorkerTrees(workers []*worker) {
	type scan struct {
		w        *worker
		pid      int
		token    string
		previous []procView
		done     chan struct{}
	}
	var scans []scan
	d.wmu.Lock()
	for _, w := range workers {
		if w.stopping || w.pid <= 1 || w.token == "" || w.treeScan != nil {
			continue
		}
		s := scan{w: w, pid: w.pid, token: w.token, done: make(chan struct{})}
		if w.treePID == s.pid && w.treeToken == s.token {
			s.previous = append([]procView(nil), w.treeProcesses...)
		}
		w.treeScan = s.done
		scans = append(scans, s)
	}
	d.wmu.Unlock()
	if len(scans) == 0 {
		return
	}
	table, err := processTable()
	for _, s := range scans {
		var current []procView
		var ok bool
		if err == nil {
			current, ok = workerTreeFromTable(table, s.pid, s.token)
		}
		if ok {
			for _, p := range s.previous {
				v, exists := table[p.PID]
				if exists && !v.Zombie && v.UID == os.Getuid() && v.EUID == os.Getuid() && startToken(v.Token) == p.Token {
					current = append(current, p)
				}
			}
			current = distinctWorkerProcesses(current)
		}
		d.wmu.Lock()
		if s.w.treeScan == s.done {
			if ok && s.w.pid == s.pid && s.w.token == s.token {
				s.w.treePID, s.w.treeToken, s.w.treeProcesses = s.pid, s.token, current
			}
			s.w.treeScan = nil
			close(s.done)
		}
		d.wmu.Unlock()
	}
}

func distinctWorkerProcesses(procs []procView) []procView {
	seen := map[int]bool{}
	out := make([]procView, 0, len(procs))
	for _, p := range procs {
		if !seen[p.PID] {
			seen[p.PID] = true
			out = append(out, p)
		}
	}
	return out
}

func (d *Daemon) workerEndDescendants(w *worker, scan <-chan struct{}) []procView {
	if scan != nil {
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-scan:
		case <-timer.C:
		}
		timer.Stop()
	}
	d.wmu.Lock()
	var previous []procView
	if w.treePID == w.pid && w.treeToken == w.token {
		previous = append(previous, w.treeProcesses...)
	}
	d.wmu.Unlock()
	return distinctWorkerProcesses(append(d.workerDescendants(w), previous...))
}

func sameWorkerDescendant(p procView) bool {
	token, alive := procToken(p.PID)
	return alive && token == p.Token
}

// signalWorkerDescendants signals individual captured processes, never an
// unrelated process that joined one of their groups.
func signalWorkerDescendants(procs []procView, sig syscall.Signal) {
	for _, p := range procs {
		if sameWorkerDescendant(p) {
			_ = syscall.Kill(p.PID, sig)
		}
	}
}

func (d *Daemon) finishWorkerDescendants(procs []procView, deadline time.Time) {
	wait := func(until time.Time) bool {
		for time.Now().Before(until) {
			live := false
			for _, p := range procs {
				live = live || sameWorkerDescendant(p)
			}
			if !live {
				return true
			}
			time.Sleep(25 * time.Millisecond)
		}
		return false
	}
	if wait(deadline) {
		return
	}
	signalWorkerDescendants(procs, syscall.SIGKILL)
	wait(time.Now().Add(processKillWait))
}
