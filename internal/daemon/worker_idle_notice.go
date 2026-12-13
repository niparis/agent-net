package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
	"github.com/niparis/agent-net/internal/protocol"
)

// resetIdleNotice starts a new period when the harness starts another turn.
func (d *Daemon) resetIdleNotice(w *worker) {
	d.wmu.Lock()
	write := d.resetIdleNoticeLocked(w)
	d.wmu.Unlock()
	write()
}

// resetIdleNoticeLocked is resetIdleNotice for a caller that already holds
// wmu. The caller releases wmu and then runs the result (see writeOrder).
func (d *Daemon) resetIdleNoticeLocked(w *worker) (write func()) {
	if w.idleNoticeCancel != nil {
		w.idleNoticeCancel()
		w.idleNoticeCancel = nil
	}
	w.idleNoticeSince = time.Time{}
	w.idleNoticeSent = false
	w.idleNoticePending = false
	w.idleNoticeReport = ""
	w.idleNoticeKey = ""
	w.idleNoticeGeneration++
	id := w.id
	return d.workerWrites.next(func() {
		if err := d.st.deleteWorkerIdleNotice(id); err != nil {
			d.Logf("worker %s: reset idle notice: %v", id, err)
		}
	})
}

// prepareIdleNoticeLocked takes w's idle period as it is now, like
// prepareWorkerSaveLocked. With forget, a period that could not be stored is
// dropped, so the next check starts it again.
func (d *Daemon) prepareIdleNoticeLocked(w *worker, key, report string, forget bool) (write func()) {
	id, since, sent := w.id, w.idleNoticeSince, w.idleNoticeSent
	return d.workerWrites.next(func() {
		err := d.st.saveWorkerIdleNotice(id, since, key, report, sent)
		if err == nil {
			return
		}
		d.Logf("worker %s: save idle notice: %v", id, err)
		if !forget {
			return
		}
		d.wmu.Lock()
		if w.idleNoticeKey == key {
			w.idleNoticeSince, w.idleNoticeKey, w.idleNoticeSent = time.Time{}, "", false
		}
		d.wmu.Unlock()
	})
}

// noteCodexIdle keeps the final text if an automatic hand-back failed, so
// adoption can still report it. The notice itself applies the same size limit.
// told means the caller already has a notice for this idle period.
func (d *Daemon) noteCodexIdle(w *worker, report string, told bool) {
	if strings.TrimSpace(report) == "" {
		report = "(Codex ended the turn with no message.)"
	}
	report = trimWorkerReport(report)
	d.wmu.Lock()
	if w.stopping {
		d.wmu.Unlock()
		return
	}
	w.idleNoticeReport = report
	w.idleNoticeSince = time.Now()
	w.idleNoticeKey = protocol.NewID("k")
	w.idleNoticeSent = told
	write := d.prepareIdleNoticeLocked(w, w.idleNoticeKey, report, true)
	d.wmu.Unlock()
	write()
}

// checkIdleNotice only acts on harnesses with a known end of turn. Codex
// normally hands back automatically; it can remain idle if that send failed.
// Claude reports the same idle status in its session file, and keeps it across
// a daemon restart, so an adopted Claude worker gets the notice too.
func (d *Daemon) checkIdleNotice(ctx context.Context, w *worker, now time.Time, delay time.Duration, stats workerStats) {
	d.wmu.Lock()
	harness, native := w.harness, w.nativeID
	d.wmu.Unlock()
	if harness != "opencode" && harness != "codex" && harness != "agy" && harness != "claude" {
		return
	}
	d.mu.Lock()
	ls := d.sessions[key(harness, native)]
	idle := ls != nil && (ls.info.Status == "idle" || ls.info.Status == "dormant")
	busy := ls != nil && ls.info.Status == "busy"
	d.mu.Unlock()
	d.wmu.Lock()
	// OpenCode and Claude can start a turn the daemon does not see, so a busy
	// session starts a new period here. The daemon starts every Codex and agy
	// turn and resets the period there. Their sessions stay busy for a while
	// after a turn ended, while the daemon saves that turn as handled, and a
	// reset here would delete that mark.
	if busy && (harness == "opencode" || harness == "claude") && !w.idleNoticeSince.IsZero() {
		reset := d.resetIdleNoticeLocked(w)
		d.wmu.Unlock()
		reset()
		d.wmu.Lock()
	}
	eligible := idle && !w.stopping && !w.handbackPending && w.doneStatus == "" && w.taskMsg != "" &&
		((harness == "opencode" && !w.turnActive && !w.turnAwaitingStart && len(w.turnQueue) == 0) ||
			harness == "claude" ||
			((harness == "codex" || harness == "agy") && w.idleNoticeReport != ""))
	if !eligible {
		d.wmu.Unlock()
		return
	}
	store := func() {}
	if w.idleNoticeSince.IsZero() {
		w.idleNoticeSince = now
		w.idleNoticeKey = protocol.NewID("k")
		store = d.prepareIdleNoticeLocked(w, w.idleNoticeKey, w.idleNoticeReport, true)
	}
	if w.idleNoticeSent || w.idleNoticePending || now.Sub(w.idleNoticeSince) < delay {
		d.wmu.Unlock()
		store()
		return
	}
	w.idleNoticePending = true
	generation, report, base, pass, version, identity, noticeKey, cwd := w.idleNoticeGeneration, w.idleNoticeReport, w.apiBase, w.apiPass, w.apiVersion, w.apiIdentity, w.idleNoticeKey, w.path
	noticeCtx, cancelNotice := context.WithCancel(ctx)
	w.idleNoticeCancel = cancelNotice
	d.wmu.Unlock()
	store()
	d.goBackground(func() {
		defer cancelNotice()
		if harness == "opencode" {
			readCtx, cancel := context.WithTimeout(noticeCtx, 3*time.Second)
			report = d.openCodeLastAssistant(readCtx, base, pass, version, identity, native)
			cancel()
		}
		if harness == "claude" {
			report = d.claudeWorkerLastAssistant(native, cwd)
		}
		if strings.TrimSpace(report) == "" {
			report = "(No assistant message was available.)"
		}
		d.wmu.Lock()
		valid := d.workers[w.id] == w && !w.stopping && !w.handbackPending && w.doneStatus == "" && w.idleNoticeGeneration == generation && w.idleNoticePending
		d.wmu.Unlock()
		if !valid {
			return
		}
		// The worker stopped early without a hand-back: send it our own
		// continue, up to the limit, instead of telling the caller yet.
		if d.tryAutoContinue(ctx, w) {
			return
		}
		n := d.notice(w, "idle without hand-back", "This is the worker's last assistant message, not a hand-back. The worker is still running.", stats)
		d.wmu.Lock()
		valid = d.workers[w.id] == w && !w.stopping && !w.handbackPending && w.doneStatus == "" && w.idleNoticeGeneration == generation && w.idleNoticePending
		d.wmu.Unlock()
		if !valid {
			return
		}
		_, err := d.sendNoticeToKey(noticeCtx, w, n, report, "", "", noticeKey, false)
		record := func() {}
		d.wmu.Lock()
		if w.idleNoticeGeneration == generation && !w.stopping {
			w.idleNoticeCancel = nil
			w.idleNoticePending = false
			if err == nil {
				w.idleNoticeSent = true
				record = d.prepareIdleNoticeLocked(w, noticeKey, "", false)
			}
		}
		d.wmu.Unlock()
		record()
		if err != nil {
			d.Logf("worker %s: idle notice: %v", w.id, err)
		}
	})
}

func openCodeLastAssistant(ctx context.Context, base, pass, native string) string {
	return (*Daemon)(nil).openCodeLastAssistant(ctx, base, pass, "", "", native)
}

func (d *Daemon) openCodeLastAssistant(ctx context.Context, base, pass, version, identity, native string) string {
	text, _ := d.openCodeLastAssistantErr(ctx, base, pass, version, identity, native)
	return text
}

func (d *Daemon) openCodeLastAssistantErr(ctx context.Context, base, pass, version, identity, native string) (string, error) {
	path, err := d.openCodePath(ctx, base, pass, version, identity, opencodeapi.Messages, native)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, opencodeapi.Messages.Method(), strings.TrimRight(base, "/")+path+"?type=assistant&limit=1", nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth("opencode", pass)
	resp, err := openCodeHTTPClient(10 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var page struct {
		Data []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&page) != nil {
		return "", nil
	}
	for _, message := range page.Data {
		if message.Type != "assistant" {
			continue
		}
		var parts []string
		for _, part := range message.Content {
			if part.Type == "text" && strings.TrimSpace(part.Text) != "" {
				parts = append(parts, part.Text)
			}
		}
		return strings.Join(parts, "\n"), nil
	}
	return "", nil
}
