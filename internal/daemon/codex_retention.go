package daemon

// Keep the resume connection subscribed while the background session is idle.
// Discovery deliberately uses a separate, read-only connection.
type ownerCodexSubscription interface{ close() }

func (d *Daemon) retainOwnerCodex(thread string, rpc ownerCodexSubscription) {
	d.ownerCodexMu.Lock()
	old := d.ownerCodex[thread]
	if !d.ownerCodexClosed {
		if d.ownerCodex == nil {
			d.ownerCodex = make(map[string]ownerCodexSubscription)
		}
		d.ownerCodex[thread] = rpc
	} else {
		old = rpc
	}
	d.ownerCodexMu.Unlock()
	if old != nil {
		old.close()
	}
}

func (d *Daemon) releaseOwnerCodex(thread string) bool {
	d.ownerCodexMu.Lock()
	rpc := d.ownerCodex[thread]
	delete(d.ownerCodex, thread)
	d.ownerCodexMu.Unlock()
	if rpc == nil {
		return false
	}
	rpc.close()
	return true
}

func (d *Daemon) closeOwnerCodex() {
	d.ownerCodexMu.Lock()
	d.ownerCodexClosed = true
	held := d.ownerCodex
	d.ownerCodex = nil
	d.ownerCodexMu.Unlock()
	for _, rpc := range held {
		rpc.close()
	}
}
