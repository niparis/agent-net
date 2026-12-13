package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

const ctoHistoryLimit = 500

type ctoHistoryEntry struct {
	at      int64
	message json.RawMessage
	action  protocol.CTOAction
	isMsg   bool
}

// snapshotCTOHarness saves the conversation a harness holds before it is ended
// (cto_new, a fallback to a new conversation), so the harness's timeline still
// shows it. A Codex or OpenCode harness that runs is
// read with no lock held; one that is down is read the way a timeline read
// does. A harness with no conversation has nothing to save.
func (d *Daemon) snapshotCTOHarness(ctx context.Context, harness string) error {
	conversation, err := d.ctoConversation(harness)
	if err != nil || conversation == "" {
		return err
	}
	var events protocol.CTOEvents
	switch harness {
	case "claude":
		events, err = (claudeCTOHarness{}).events(ctx, d, 0)
	case "codex":
		if events, err = d.codexCTORunningEvents(ctx); errors.Is(err, errCTONotRunning) {
			events, err = d.codexCTOEvents(ctx, 0)
		}
	default:
		if events, err = d.openCodeCTORunningEvents(ctx); errors.Is(err, errCTONotRunning) {
			events, err = d.openCodeCTOEvents(ctx, 0)
		}
	}
	if err != nil {
		return err
	}
	return d.saveCTOHistory(harness, events)
}

// saveCTOHistory replaces the saved copy of the harness's current
// conversation in one transaction, so a failed save leaves the earlier one as
// it was. The rows of the harness's earlier conversations stay: they are the
// only copy once a new conversation has replaced them.
func (d *Daemon) saveCTOHistory(harness string, events protocol.CTOEvents) error {
	sessionID, err := d.ctoConversation(harness)
	if err != nil {
		return err
	}
	tx, err := d.st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM cto_history WHERE harness=? AND session_id=? AND kind IN ('message','action')`, harness, sessionID); err != nil {
		return err
	}
	for _, message := range events.Messages {
		if _, err = tx.Exec(`INSERT INTO cto_history(harness,session_id,kind,at,payload) VALUES(?,?,'message',?,?)`, harness, sessionID, ctoMessageAt(message), string(message)); err != nil {
			return err
		}
	}
	for _, action := range events.Actions {
		payload, e := json.Marshal(action)
		if e != nil {
			return e
		}
		if _, err = tx.Exec(`INSERT INTO cto_history(harness,session_id,kind,at,payload) VALUES(?,?,'action',?,?)`, harness, sessionID, action.At, string(payload)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func ctoMessageAt(raw json.RawMessage) int64 {
	var message struct {
		Time struct {
			Created int64 `json:"created"`
		} `json:"time"`
	}
	if json.Unmarshal(raw, &message) != nil {
		return 0
	}
	return message.Time.Created * int64(time.Millisecond)
}

// mergeCTOHistory joins a harness's timeline with the saved rows of the same
// harness. The saved copy of the conversation read live is left out. Another
// harness's rows are never shown: a switch starts fresh.
func (d *Daemon) mergeCTOHistory(out protocol.CTOEvents, harness, live string, index int) (protocol.CTOEvents, error) {
	if index == -int(^uint(0)>>1)-1 {
		return out, errors.New("invalid CTO history index")
	}
	entries := make([]ctoHistoryEntry, 0, len(out.Messages)+len(out.Actions))
	for _, message := range out.Messages {
		entries = append(entries, ctoHistoryEntry{at: ctoMessageAt(message), message: message, isMsg: true})
	}
	for _, action := range out.Actions {
		entries = append(entries, ctoHistoryEntry{at: action.At, action: action})
	}
	rows, err := d.st.db.Query(`SELECT kind,at,payload FROM cto_history WHERE harness=? AND session_id<>? AND kind IN ('message','action') ORDER BY id`, harness, live)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		var kind, payload string
		if err = rows.Scan(&kind, &at, &payload); err != nil {
			return out, err
		}
		if kind == "message" {
			entries = append(entries, ctoHistoryEntry{at: at, message: json.RawMessage(payload), isMsg: true})
			continue
		}
		var action protocol.CTOAction
		if err = json.Unmarshal([]byte(payload), &action); err != nil {
			return out, err
		}
		entries = append(entries, ctoHistoryEntry{at: at, action: action})
	}
	if err = rows.Err(); err != nil {
		return out, err
	}

	sort.SliceStable(entries, func(i, j int) bool { return entries[i].at < entries[j].at })
	start, end := 0, len(entries)
	switch {
	case index < 0:
		end = min(-index, len(entries))
		start = max(end-ctoHistoryLimit, 0)
	case index == 0:
		start = max(len(entries)-ctoHistoryLimit, 0)
	case index > 0:
		start = min(index, len(entries))
		end = min(start+ctoHistoryLimit, len(entries))
	}
	out.Messages = []json.RawMessage{}
	out.Actions = []protocol.CTOAction{}
	out.Next = len(entries)
	out.Older = start
	for i := start; i < end; i++ {
		entry := entries[i]
		if entry.isMsg {
			out.Messages = append(out.Messages, entry.message)
		} else {
			out.Actions = append(out.Actions, entry.action)
		}
	}
	return out, nil
}
