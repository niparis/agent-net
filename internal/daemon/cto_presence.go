package daemon

import (
	"context"
	"time"
)

// ctoRunning reports whether the CTO has a live runtime.
func (d *Daemon) ctoRunning() bool {
	return d.codexCTOLive() || d.claudeCTOLive()
}

// A status report can only update the CTO already hosted by this node. It
// cannot register or move the network identity. Serialize reports and read
// the current state inside the lock, so a delayed report cannot undo a newer
// transition.
func (d *Daemon) publishCTOPresence() {
	d.ctoPresenceMu.Lock()
	defer d.ctoPresenceMu.Unlock()
	id := d.ctoSessionID()
	if id == "" {
		return
	}
	status := "dormant"
	if d.ctoRunning() {
		status = "idle"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = d.call(ctx, "cto.presence", map[string]string{"session_id": id, "status": status})
}

func (d *Daemon) scheduleCTOPresence() {
	d.goBackground(d.publishCTOPresence)
}

// ctoStop is the part of a CTO stop that calls other processes: `claude
// stop`, a kill and the wait for the exit, closing a connection. A stop first
// detaches the run from memory under cto.mu, so every reader sees it stopped
// at once, and runs its ctoStop after cto.mu is released (B12). Each step
// acts only on the run it detached: its own process, job and connection.
type ctoStop []func()

// add appends the steps of another stop.
func (s *ctoStop) add(other ctoStop) { *s = append(*s, other...) }

// run runs the steps in order. The caller does not hold cto.mu.
func (s ctoStop) run() {
	for _, step := range s {
		step()
	}
}
