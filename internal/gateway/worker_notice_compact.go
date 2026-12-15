package gateway

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

func noticeMetadata(body string) string {
	metadata, _, _ := strings.Cut(body, protocol.ReportMarker)
	return metadata
}

func doneWorkerNotice(body string) bool {
	if !strings.HasPrefix(body, "[agent-net worker notice]\n") {
		return false
	}
	metadata := noticeMetadata(body)
	status := noticeField(metadata, "status")
	return (status == "done" || strings.HasPrefix(status, "done,")) && noticeField(metadata, "change") != ""
}

func noticeField(body, key string) string {
	_, value, ok := strings.Cut(body, "\n"+key+": ")
	if !ok {
		return ""
	}
	value, _, _ = strings.Cut(value, "\n")
	return value
}

// compactHandback keeps the step contract verbatim and removes only facts
// already printed there. The worker's report and its trust marker stay intact.
func compactHandback(step, notice string) (string, bool) {
	if !doneWorkerNotice(notice) || !strings.HasPrefix(step, "[agent-net step task") {
		return "", false
	}
	if i := strings.LastIndex(notice, "\n"+protocol.ChecklistMarker+" "); i >= 0 {
		before, tail := notice[:i], notice[i+1:]
		_, tail, _ = strings.Cut(tail, "\n")
		if strings.HasPrefix(tail, "Report the accept step of ") {
			_, tail, _ = strings.Cut(tail, "\n")
		}
		notice = strings.TrimRight(before, "\n")
		if tail != "" {
			notice += "\n" + tail
		}
	}
	metadata, report, hasReport := strings.Cut(notice, protocol.ReportMarker)
	change := noticeField(metadata, "change")
	if !strings.Contains(step, "\nchange: "+change+"\n") && !strings.Contains(step, "\nchange: "+change+" |") {
		return "", false
	}
	status := noticeField(metadata, "status")
	metadata = strings.TrimPrefix(metadata, "[agent-net worker notice]\n")
	metadata = strings.Replace(metadata, "change: "+change+"\n", "", 1)
	branch := noticeField(step, "branch")
	metadata = strings.Replace(metadata, " (branch "+branch+")\n", "\n", 1)
	head := noticeField(metadata, "head")
	if head != "" && strings.HasPrefix(noticeField(step, "commit"), head) {
		metadata = strings.Replace(metadata, "head: "+head+"\n", "", 1)
	}
	_, stat, found := strings.Cut(metadata, "changes (git diff --stat):\n")
	if found {
		stat, _, _ = strings.Cut(stat, "\n\n")
		stat = strings.TrimRight(stat, "\n")
		if strings.Contains(step, "\ndiff stat:\n"+stat+"\n") {
			metadata = strings.Replace(metadata, "changes (git diff --stat):\n"+stat+"\n", "", 1)
		}
	}
	_, stepBody, _ := strings.Cut(step, "\n")
	metadata = strings.TrimPrefix(metadata, "status: "+status+"\n")
	body := "[agent-net worker notice]\nstatus: " + status + "\n" + stepBody + "\n\nworker result:\n" + strings.TrimRight(metadata, "\n")
	if hasReport {
		body += "\n\n" + protocol.ReportMarker + report
	}
	return body, true
}

// Keep the worker notice as the carrier so its reply, retry key and file
// routes retain their IDs. Step tasks retain their own durable audit rows.
func (s *Store) combineWorkerHandback(ms []protocol.Message) (protocol.Message, bool, error) {
	if len(ms) != 2 {
		return protocol.Message{}, false, nil
	}
	step, notice := ms[0], ms[1]
	if doneWorkerNotice(step.Body) {
		step, notice = notice, step
	}
	if step.From != "agent-net" || step.To != notice.To {
		return protocol.Message{}, false, nil
	}
	body, ok := compactHandback(step.Body, notice.Body)
	if !ok {
		return protocol.Message{}, false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.Message{}, false, err
	}
	defer tx.Rollback()
	// A dispatcher may have taken either message while this pass collected it.
	var available bool
	if err = tx.QueryRow(`SELECT COUNT(*)=2 FROM messages WHERE id IN (?,?) AND state='stored' AND batch_id=''`, step.ID, notice.ID).Scan(&available); err != nil || !available {
		return protocol.Message{}, false, err
	}
	stored, err := scanMessage(tx.QueryRow(msgSelect+` WHERE m.id=?`, notice.ID))
	if err != nil {
		return protocol.Message{}, false, err
	}
	// The notice snapshot preserves reply matching and lets a queued
	// delivery drop a step that was completed while it waited.
	stored.Batch = []protocol.Message{step, stored}
	stored.Body = body
	raw, err := json.Marshal(stored.Batch)
	if err != nil {
		return protocol.Message{}, false, err
	}
	if _, err = tx.Exec(`UPDATE messages SET body=?,batch_json=? WHERE id=?`, body, string(raw), notice.ID); err != nil {
		return protocol.Message{}, false, err
	}
	if _, err = tx.Exec(`UPDATE messages SET batch_id=?,state='dispatched' WHERE id=?`, notice.ID, step.ID); err != nil {
		return protocol.Message{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return protocol.Message{}, false, err
	}
	return stored, true, nil
}

// The submit already queued the caller's targets. Flush this change's targets
// from that queue directly instead of scanning every project's tasks again for
// each worker's notice. The done notice carries the first of them, so the
// caller reads one message.
func (g *Gateway) dispatchWorkerHandback(ctx context.Context, m protocol.Message) bool {
	tasks := g.delivery().FlushHandback(m.To, m.From, noticeField(noticeMetadata(m.Body), "change"))
	carrier, joined := m, ""
	for _, task := range tasks {
		if combined, ok, err := g.store.combineWorkerHandback([]protocol.Message{task, carrier}); err != nil {
			g.logLine("error", "where", "combine worker hand-back", "err", err)
		} else if ok {
			carrier, joined = combined, task.ID
			break
		}
	}
	started := g.dispatch(ctx, carrier)
	for _, task := range tasks {
		if task.ID == joined {
			continue
		}
		started = g.dispatch(ctx, task) || started
	}
	return started
}

// currentHandback rechecks the step folded into a worker's done notice. A step
// completed while the notice waited is dropped, so the notice goes alone.
func (s *Store) currentHandback(m protocol.Message) (protocol.Message, bool, error) {
	if !doneWorkerNotice(m.Body) || len(m.Batch) != 2 || m.Batch[1].ID != m.ID {
		return m, true, nil
	}
	current, err := s.stepMessageCurrent(m.Batch[0].ID)
	if err != nil {
		return m, false, err
	}
	if !current {
		m.Body = m.Batch[1].Body
		m.Batch = nil
	}
	return m, true, nil
}
