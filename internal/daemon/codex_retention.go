package daemon

import (
	"context"
	"encoding/json"
	"time"
)

// Keep the resume connection subscribed while the background session is idle.
// Discovery deliberately uses a separate, read-only connection.
type ownerCodexSubscription interface{ close() }

func (d *Daemon) retainOwnerCodex(thread string, rpc ownerCodexSubscription) {
	// A stop can race the resume request during adoption.
	d.mu.Lock()
	_, stopped := d.ownerStopped[key("codex", thread)]
	d.ownerCodexMu.Lock()
	old := d.ownerCodex[thread]
	if !d.ownerCodexClosed && !stopped {
		if d.ownerCodex == nil {
			d.ownerCodex = make(map[string]ownerCodexSubscription)
		}
		d.ownerCodex[thread] = rpc
	} else {
		old = rpc
	}
	d.ownerCodexMu.Unlock()
	d.mu.Unlock()
	if old != nil {
		old.close()
	}
}

func (d *Daemon) releaseOwnerCodex(thread string) bool {
	// Keep an explicit stop across daemon restarts, even when a viewer still
	// has the thread loaded on the shared server.
	at := time.Now().UnixMilli()
	d.mu.Lock()
	if d.ownerStopped == nil {
		d.ownerStopped = make(map[string]int64)
	}
	d.ownerStopped[key("codex", thread)] = at
	d.mu.Unlock()
	if d.st != nil {
		if err := d.st.saveOwnerStopped("codex", thread, at); err != nil {
			d.Logf("codex: keeping stop of %s: %v", thread, err)
		}
	}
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

// holdsOwnerCodex says whether the subscription to a thread is still open.
func (d *Daemon) holdsOwnerCodex(thread string) bool {
	d.ownerCodexMu.Lock()
	sub := d.ownerCodex[thread]
	d.ownerCodexMu.Unlock()
	if rpc, ok := sub.(*codexRPC); ok {
		return !rpc.isDead()
	}
	return sub != nil
}

// Adopt live threads without reviving entries whose Core runtime has shut down.
// A background resume can keep its original CLI or IDE source.
func (d *Daemon) adoptOwnerCodex(ctx context.Context) {
	if d.cfg.CodexHome == "" {
		return
	}
	rpc, err := dialCodexSocket(ctx, codexSocketPath(d.cfg.CodexHome), d.helloVersion(), nil)
	if err != nil {
		d.Logf("codex: adopting live threads: %v", err)
		return
	}
	defer rpc.close()
	if d.sessionIgnored(rpc.pid) {
		return
	}
	d.adoptOwnerCodexOn(ctx, rpc, func(ctx context.Context) (ownerCodexRPC, error) {
		return dialCodexSocketWithAnswer(ctx, codexSocketPath(d.cfg.CodexHome), d.helloVersion(), nil, leaveCodexRequestUnanswered)
	})
}

func (d *Daemon) adoptOwnerCodexOn(ctx context.Context, rpc ownerCodexRPC, dial func(context.Context) (ownerCodexRPC, error)) {
	ids, err := codexLoadedThreads(ctx, rpc)
	if err != nil {
		d.Logf("codex: adopting live threads: %v", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if _, stopped := d.ownerStoppedAt("codex", id); stopped || d.workerByNative("codex", id) != nil {
			continue
		}
		d.ownerCodexMu.Lock()
		held, closed := d.ownerCodex[id], d.ownerCodexClosed
		d.ownerCodexMu.Unlock()
		if closed {
			return
		}
		if live, ok := held.(*codexRPC); ok {
			select {
			case <-live.dead:
			default:
				continue
			}
		} else if held != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		raw, err := rpc.call(cctx, "thread/read", map[string]any{"threadId": id, "includeTurns": false})
		var tr codexThreadRead
		if err != nil || json.Unmarshal(raw, &tr) != nil || !tr.livePeer() {
			cancel()
			continue
		}
		// Each thread needs its own connection, so stopping one does not drop
		// the subscriptions of the other sessions. Adoption applies the same
		// full-session policy as an explicit resume.
		sub, err := dial(cctx)
		if err == nil {
			params := codexResumeParams(id)
			params["cwd"] = tr.Thread.Cwd
			codexFullAccess(params)
			_, err = sub.call(cctx, "thread/resume", params)
			if err == nil {
				d.retainOwnerCodex(id, sub)
			} else {
				sub.close()
			}
		}
		cancel()
		if err != nil {
			d.Logf("codex: retaining live thread %s: %v", id, err)
		}
	}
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
