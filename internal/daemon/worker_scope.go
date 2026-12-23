package daemon

import "github.com/niparis/agent-net/internal/lowprio"

// containWorker puts the worker process into a scope of its own in the workers'
// slice, which carries the memory limit, so a runaway worker is the one that
// the kernel kills and the gateway, the daemon and journald keep their memory
// (decision 0242). A machine without a user systemd runs the worker where it
// is; the daemon says so once.
func (d *Daemon) containWorker(w *worker, pid int) {
	err := lowprio.Contain(w.id, pid)
	if err == nil {
		return
	}
	d.scopeNote.Do(func() {
		d.Logf("worker.scope_unavailable worker=%s error=%v: workers on this machine run without the workers slice and its memory limit; this is logged once", w.id, err)
	})
}
