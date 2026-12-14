package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// autoCompactState is one session's auto-compaction guard. One attempt is made
// per idle stretch, whether it succeeds or fails; a busy turn resets it.
type autoCompactState struct {
	attempted bool
	at        int64
	reason    string
	skip      string // last skip reason logged in this idle stretch
}

// autoCompactOnce compacts persistent non-worker sessions on the harnesses
// that expose a compaction command: OpenCode, Codex and pi. Claude has its own
// adapter loop. The CTO OpenCode session has its own loop.
func (d *Daemon) autoCompactOnce(ctx context.Context) {
	snap := d.SettingsSnapshot()
	now := time.Now()
	if d.autoCompactNow != nil {
		now = d.autoCompactNow()
	}
	for _, t := range d.autoCompactTargets() {
		if ctx.Err() != nil {
			return
		}
		d.autoCompactSession(ctx, snap, t, now)
	}
}

type autoCompactTarget struct {
	harness, native, cwd, model, mode, status string
	lastActive                                int64
	compacter                                 sessionCompacter
	conn                                      *localConn
	contextTokens, contextLimit               int64
}

func (d *Daemon) autoCompactTargets() []autoCompactTarget {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []autoCompactTarget
	for _, ls := range d.sessions {
		info := d.infoLocked(ls)
		compacter, ok := d.sessionHarness(info.Harness).(sessionCompacter)
		if !ok {
			continue
		}
		if info.Worker != nil {
			continue
		}
		// A compaction is a turn. The owner stopped this session, and a turn
		// would count as use and bring it back online.
		if ls.ownerStopped {
			continue
		}
		out = append(out, autoCompactTarget{
			harness: info.Harness, native: info.NativeID, cwd: info.Cwd, model: info.Model,
			mode: info.Mode, status: info.Status, lastActive: info.LastActive, compacter: compacter,
			conn: ls.conn, contextTokens: ls.contextTokens, contextLimit: ls.contextLimit,
		})
	}
	return out
}

func (d *Daemon) autoCompactSession(ctx context.Context, snap settings.Snapshot, t autoCompactTarget, now time.Time) {
	key := t.harness + "/" + t.native
	if t.status == "busy" || t.status == "shell" {
		d.autoCompactMu.Lock()
		delete(d.autoCompact, key)
		d.autoCompactMu.Unlock()
		return
	}
	if t.status != "idle" && t.status != protocol.StatusDormant {
		return
	}
	// A foreground client is attached.
	if t.mode == protocol.ModeForeground {
		return
	}
	d.autoCompactMu.Lock()
	st := d.autoCompact[key]
	if st == nil {
		st = &autoCompactState{}
		d.autoCompact[key] = st
	}
	attempted := st.attempted
	d.autoCompactMu.Unlock()
	if attempted {
		return
	}
	where := settings.Where{Repo: d.repoFor(t.harness, t.native)}
	threshold := snap.Int("sessions.compaction_threshold_percent", where)
	if threshold <= 0 {
		threshold = 80
	}
	idleEnabled := snap.Bool("sessions.idle_compaction", where)
	minTokens := int64(snap.Int("sessions.idle_compaction_min_tokens", where))
	windows := snap.Map("sessions.cache_window_seconds", where)

	tokens, limit, model, busy, known := t.compacter.compactContext(ctx, d, t)
	if !known || busy {
		return
	}
	if model == "" {
		model = t.model
	}
	fill, hasFill := protocol.ContextFill(tokens, limit)
	idleDue := idleEnabled && t.lastActive > 0 && now.Sub(time.Unix(t.lastActive, 0)) >= protocol.CacheIdleAfter(windows, providerOf(model))
	reason := ""
	if hasFill && tokens*100 >= limit*int64(threshold) {
		reason = fmt.Sprintf("fill %d%%", fill)
	} else if idleDue && tokens >= minTokens {
		reason = "idle"
	}
	if reason == "" {
		if idleDue && tokens < minTokens {
			d.autoCompactSkip(key, "small_context")
		}
		return
	}
	record, err := t.compacter.compact(ctx, d, t, reason)
	if err != nil {
		d.Logf("auto compaction %s %s (%s): %v", t.harness, t.native, reason, err)
		d.autoCompactMu.Lock()
		if s := d.autoCompact[key]; s != nil {
			s.attempted = true
		}
		d.autoCompactMu.Unlock()
		return
	}
	d.autoCompactMu.Lock()
	if s := d.autoCompact[key]; s != nil {
		s.attempted = true
		s.reason = reason
		if record {
			s.at = now.Unix()
		}
	}
	d.autoCompactMu.Unlock()
	if record {
		d.noteCompacted(t.harness, t.native, now.Unix(), reason)
	}
	d.Logf("auto compaction %s %s: requested (%s)", t.harness, t.native, reason)
}

func (d *Daemon) autoCompactSkip(key, reason string) {
	d.autoCompactMu.Lock()
	s := d.autoCompact[key]
	if s == nil {
		s = &autoCompactState{}
		d.autoCompact[key] = s
	}
	same := s.skip == reason
	s.skip = reason
	d.autoCompactMu.Unlock()
	if !same {
		d.Logf("auto compaction %s skipped:%s", key, reason)
	}
}

func (d *Daemon) repoFor(harness, nativeID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ls := d.sessions[key(harness, nativeID)]; ls != nil {
		return ls.info.Repo.Project
	}
	return ""
}

func providerOf(model string) string {
	provider, _, ok := strings.Cut(model, "/")
	if ok && provider != "" {
		return provider
	}
	return ""
}

// startAutoCompactionLoop runs the shared loop for OpenCode, Codex and pi.
func (d *Daemon) startAutoCompactionLoop(ctx context.Context) {
	if d.autoCompactEvery <= 0 {
		return
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		ticker := time.NewTicker(d.autoCompactEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.autoCompactOnce(ctx)
			}
		}
	}()
}
