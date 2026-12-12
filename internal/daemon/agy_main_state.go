package daemon

import (
	"encoding/json"
	"slices"
	"time"
)

// agyMainsSchema keeps each registered agy main session across a daemon
// restart. agy sends SessionStart only on the first prompt of a process, so a
// running agy never reports itself again after the daemon forgets it. The
// last hook and its idle flag are kept too: an idle agy sends no hook until
// the owner types, so without them a restart would hold its messages.
const agyMainsSchema = `CREATE TABLE IF NOT EXISTS agy_main_sessions (
	conversation_id TEXT PRIMARY KEY, pid INTEGER NOT NULL, process_start TEXT NOT NULL,
	workspace_paths TEXT NOT NULL CHECK(json_valid(workspace_paths)), start_ref TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL,
	last_event TEXT NOT NULL DEFAULT '', fully_idle INTEGER NOT NULL DEFAULT 0)`

// agyMainsColumns are the columns added to agy_main_sessions after it shipped.
var agyMainsColumns = []struct{ name, spec string }{
	{"last_event", "last_event TEXT NOT NULL DEFAULT ''"},
	{"fully_idle", "fully_idle INTEGER NOT NULL DEFAULT 0"},
}

// agyMainRow is one registered agy conversation and the process that runs it.
type agyMainRow struct {
	ConversationID string
	PID            int
	ProcessStart   string
	WorkspacePaths []string
	StartRef       string
	At             time.Time
	Event          string
	FullyIdle      bool
}

func agyMainOf(id string, e antigravityEvent) agyMainRow {
	return agyMainRow{ConversationID: id, PID: e.PID, ProcessStart: e.ProcessStart, WorkspacePaths: e.WorkspacePaths, StartRef: e.StartRef, At: e.Time,
		Event: e.Event, FullyIdle: e.FullyIdle}
}

// event is the hook event the row keeps, as the daemon holds it in memory.
func (r agyMainRow) event() antigravityEvent {
	return antigravityEvent{ConversationID: r.ConversationID, WorkspacePaths: r.WorkspacePaths, Time: r.At,
		StartRef: r.StartRef, Started: true, PID: r.PID, ProcessStart: r.ProcessStart, Event: r.Event, FullyIdle: r.FullyIdle}
}

// same compares to the second, as the row is saved. The time counts: after a
// restart it decides which conversation of a process is in the pane.
func (r agyMainRow) same(o agyMainRow) bool {
	return r.ConversationID == o.ConversationID && r.PID == o.PID && r.ProcessStart == o.ProcessStart &&
		r.StartRef == o.StartRef && slices.Equal(r.WorkspacePaths, o.WorkspacePaths) && r.Event == o.Event && r.FullyIdle == o.FullyIdle && r.At.Unix() == o.At.Unix()
}

func (s *state) agyMains() ([]agyMainRow, error) {
	rows, err := s.db.Query(`SELECT conversation_id,pid,process_start,workspace_paths,start_ref,at,last_event,fully_idle FROM agy_main_sessions ORDER BY conversation_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []agyMainRow
	for rows.Next() {
		var r agyMainRow
		var paths string
		var at int64
		if err := rows.Scan(&r.ConversationID, &r.PID, &r.ProcessStart, &paths, &r.StartRef, &at, &r.Event, &r.FullyIdle); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(paths), &r.WorkspacePaths); err != nil {
			return nil, err
		}
		r.At = time.Unix(at, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *state) saveAgyMain(r agyMainRow) error {
	paths, err := json.Marshal(append([]string{}, r.WorkspacePaths...))
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO agy_main_sessions(conversation_id,pid,process_start,workspace_paths,start_ref,at,last_event,fully_idle) VALUES(?,?,?,?,?,?,?,?)
ON CONFLICT(conversation_id) DO UPDATE SET pid=excluded.pid, process_start=excluded.process_start, workspace_paths=excluded.workspace_paths, start_ref=excluded.start_ref, at=excluded.at,
	last_event=excluded.last_event, fully_idle=excluded.fully_idle`,
		r.ConversationID, r.PID, r.ProcessStart, string(paths), r.StartRef, r.At.Unix(), r.Event, r.FullyIdle)
	return err
}

// dropAgyMain removes the row only while it still names that process, so a
// newer agy process of the same conversation keeps its row.
func (s *state) dropAgyMain(r agyMainRow) error {
	_, err := s.db.Exec(`DELETE FROM agy_main_sessions WHERE conversation_id=? AND pid=? AND process_start=?`, r.ConversationID, r.PID, r.ProcessStart)
	return err
}

// agyMainLive reports whether pid is still the agy process that was saved.
func agyMainLive(pid int, processStart string) bool {
	return pid > 1 && processStart != "" && agyProcess(pid) && agyProcessStart(pid) == processStart
}

// loadAgyMains brings back the agy main sessions an earlier daemon registered
// whose process still runs, and forgets the others. New calls it.
func (d *Daemon) loadAgyMains() error {
	if d.st == nil {
		return nil
	}
	rows, err := d.st.agyMains()
	if err != nil {
		return err
	}
	for _, r := range rows {
		if !agyMainLive(r.PID, r.ProcessStart) {
			if err := d.st.dropAgyMain(r); err != nil {
				return err
			}
			continue
		}
		d.mu.Lock()
		if d.agyEvents == nil {
			d.agyEvents = make(map[string]antigravityEvent)
		}
		d.agyEvents[r.ConversationID] = r.event()
		d.mu.Unlock()
	}
	return nil
}

// saveAgyMains saves the rows of the registered sessions. A pass can skip a
// live agy for a while, so a saved row goes only when its process ended or left
// says it is no main session any more. Only changes are written. It runs in
// refresh, outside the daemon locks.
func (a *agyAdapter) saveAgyMains(events map[string]antigravityEvent, registered map[string]bool, left func(string) bool) {
	st := a.d.st
	if st == nil {
		return
	}
	want := map[string]agyMainRow{}
	for id := range registered {
		want[id] = agyMainOf(id, events[id])
	}
	for id, old := range a.saved {
		if _, ok := want[id]; ok {
			continue
		}
		if !left(id) {
			if e := events[id]; e.Started && agyMainLive(e.PID, e.ProcessStart) {
				want[id] = agyMainOf(id, e)
				continue
			}
			if agyMainLive(old.PID, old.ProcessStart) {
				continue
			}
		}
		if err := st.dropAgyMain(old); err != nil {
			a.d.Logf("agy: cannot forget saved session %s: %v", id, err)
			continue
		}
		delete(a.saved, id)
	}
	for id, r := range want {
		if old, ok := a.saved[id]; ok && old.same(r) {
			continue
		}
		if err := st.saveAgyMain(r); err != nil {
			a.d.Logf("agy: cannot save session %s: %v", id, err)
			continue
		}
		a.saved[id] = r
	}
}

// agyTypedSchema keeps each message agent-net typed into an idle agy pane
// until a hook of that conversation shows the turn it started. The gateway
// still holds such a message as dispatched and sends it again after a daemon
// restart; this row stops the new daemon from typing it a second time.
const agyTypedSchema = `CREATE TABLE IF NOT EXISTS agy_typed (
	message_id TEXT PRIMARY KEY, conversation_id TEXT NOT NULL, at INTEGER NOT NULL)`

// agyTypedRow is one typed message that no hook has confirmed yet.
type agyTypedRow struct {
	MessageID      string
	ConversationID string
	At             time.Time
}

func (s *state) agyTyped() ([]agyTypedRow, error) {
	rows, err := s.db.Query(`SELECT message_id,conversation_id,at FROM agy_typed ORDER BY at, message_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []agyTypedRow
	for rows.Next() {
		var r agyTypedRow
		var at int64
		if err := rows.Scan(&r.MessageID, &r.ConversationID, &at); err != nil {
			return nil, err
		}
		r.At = time.Unix(at, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *state) saveAgyTyped(r agyTypedRow) error {
	_, err := s.db.Exec(`INSERT INTO agy_typed(message_id,conversation_id,at) VALUES(?,?,?)
ON CONFLICT(message_id) DO UPDATE SET conversation_id=excluded.conversation_id, at=excluded.at`, r.MessageID, r.ConversationID, r.At.Unix())
	return err
}

func (s *state) dropAgyTyped(id string) error {
	_, err := s.db.Exec(`DELETE FROM agy_typed WHERE message_id=?`, id)
	return err
}
