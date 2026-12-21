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
	root, ok := table[pid]
	if !ok || startToken(root.Token) != token || root.UID != os.Getuid() || root.EUID != os.Getuid() {
		return nil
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
	return out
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
