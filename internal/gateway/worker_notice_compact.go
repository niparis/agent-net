package gateway

import (
	"context"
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

// Dispatch the notice and the unchanged step tasks separately so the caller
// receives the contract in the task that owns it.
func (g *Gateway) dispatchWorkerHandback(ctx context.Context, m protocol.Message) bool {
	tasks := g.delivery().FlushHandback(m.To, m.From, noticeField(noticeMetadata(m.Body), "change"))
	started := g.dispatch(ctx, m)
	for _, task := range tasks {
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
