package sessions

import (
	"crypto/sha256"
	"encoding/json"
	"time"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// SessionKeepalive is how long a report that repeats the last one may be
// skipped. A daemon sends a report on every activity change, and most repeat
// what the gateway stores. After this time the gateway writes the row again,
// so last_seen stays fresh and a column some other path changed is restored.
//
// Liveness does not depend on this: a session goes offline when its daemon
// removes it, when a sync leaves it out and when its node disconnects.
const SessionKeepalive = 2 * time.Minute

// sessionSeen is the last report written for one session.
type sessionSeen struct {
	hash        [sha256.Size]byte
	stableHash  [sha256.Size]byte
	id          string
	lastSeen    int64  // the last_seen value that write left in the row
	columns     string // the report columns of the row after that write
	stableStamp uint64 // stamp of non-heartbeat sessions columns when recorded
	online      bool
}

func sessionSeenKey(nodeID string, in protocol.SessionInfo) string {
	return nodeID + "\x00" + in.Harness + "\x00" + in.NativeID
}

// stableHeartbeatHash hashes in without volatile heartbeat timestamps, so a
// report that only advances last_active or harness_activity matches the last
// committed row.
func stableHeartbeatHash(in protocol.SessionInfo) ([sha256.Size]byte, error) {
	in.LastActive = 0
	in.HarnessActivity = 0
	raw, err := json.Marshal(in)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(raw), nil
}

// skipSessionReport says whether a report repeats the one already written and
// the row still looks as that write left it. A row that went offline, was
// archived or lost its harness, or whose last_seen moved, is written again.
func (s *Store) skipSessionReport(key string, hash [sha256.Size]byte) (string, bool) {
	v, ok := s.upsertSeen.Load(key)
	if !ok {
		return "", false
	}
	seen := v.(sessionSeen)
	if seen.hash != hash {
		return "", false
	}
	if s.now().UnixNano()-seen.lastSeen >= int64(SessionKeepalive) {
		return "", false
	}
	if s.deps.SessionsStableStamp != nil {
		if seen.stableStamp == s.deps.SessionsStableStamp() {
			return seen.id, true
		}
		return "", false
	}
	// The row must still be what that write left, in every column the report
	// sets: a column changed by another path (a name repair, an offline mark)
	// is put right by writing again.
	if lastSeen, err := dbsessions.On(s.db).SessionLastSeen(stmtCtx, seen.id); err != nil || lastSeen != seen.lastSeen {
		return "", false
	}
	if cols, err := dbsessions.ReportColumnsByID(s.db, seen.id); err != nil || cols != seen.columns {
		return "", false
	}
	return seen.id, true
}

// UpsertSessionReport is UpsertSession that also says whether the report
// changed what the delivery sweeps read (a new session, one that came online,
// a new status, wait, project, folder or limit). A report that only moves the
// activity time does not, and the caller may skip those sweeps.
func (s *Store) UpsertSessionReport(nodeID string, in protocol.SessionInfo) (id string, relevant bool, err error) {
	id, relevant, _, err = s.UpsertSessionReportOnline(nodeID, in)
	return id, relevant, err
}

// UpsertSessionReportOnline is UpsertSessionReport that also says whether the
// session was offline before this report and is online now. A machine that has
// just reconnected reports such a session after its sync, and the messages sent
// to the old link for it are still waiting.
func (s *Store) UpsertSessionReportOnline(nodeID string, in protocol.SessionInfo) (id string, relevant, cameOnline bool, err error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return "", false, false, err
	}
	key, hash := sessionSeenKey(nodeID, in), sha256.Sum256(raw)
	if id, ok := s.skipSessionReport(key, hash); ok {
		return id, false, false, nil
	}
	stableHash, err := stableHeartbeatHash(in)
	if err != nil {
		return "", false, false, err
	}
	// A keepalive repeat or activity-only heartbeat for an already-online
	// session does not need to wait on the single SQLite writer. Update the
	// in-memory state, enqueue a batched heartbeat flush, and answer at once.
	if s.deps.EnqueueHeartbeat != nil && s.deps.SessionsStableStamp != nil && in.Status != "exited" {
		if v, ok := s.upsertSeen.Load(key); ok {
			seen := v.(sessionSeen)
			if seen.online && seen.stableHash == stableHash && seen.stableStamp == s.deps.SessionsStableStamp() {
				now := s.now().UnixNano()
				lastActive := in.LastActive * int64(time.Second)
				harnessActivity := max(in.HarnessActivity*int64(time.Second), BusyInitialActivity(in.Status, now))
				seen.hash = hash
				seen.lastSeen = now
				s.upsertSeen.Store(key, seen)
				s.deps.EnqueueHeartbeat(nodeID, seen.id, now, lastActive, harnessActivity)
				return seen.id, false, false, nil
			}
		}
	}
	if _, err := s.ExpireSessionAgentStarts(); err != nil {
		return "", false, false, err
	}
	started := s.now().UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, false, err
	}
	defer tx.Rollback()
	before, err := dbsessions.ReportColumns(tx, nodeID, in.Harness, in.NativeID)
	if err != nil {
		return "", false, false, err
	}
	id, created, err := s.upsertSessionTx(tx, nodeID, in)
	if err != nil {
		return "", false, false, err
	}
	after, err := dbsessions.ReportColumns(tx, nodeID, in.Harness, in.NativeID)
	if err != nil {
		return "", false, false, err
	}
	lastSeen, err := dbsessions.On(tx).SessionLastSeen(stmtCtx, id)
	if err != nil {
		return "", false, false, err
	}
	if err = tx.Commit(); err != nil {
		return "", false, false, err
	}
	var stableStamp uint64
	if s.deps.SessionsStableStamp != nil {
		stableStamp = s.deps.SessionsStableStamp()
	}
	if created {
		s.logNewSession(id, nodeID, in)
	}
	if lastSeen >= started {
		s.upsertSeen.Store(key, sessionSeen{
			hash:        hash,
			stableHash:  stableHash,
			id:          id,
			lastSeen:    lastSeen,
			columns:     after,
			stableStamp: stableStamp,
			online:      reportOnline(after),
		})
	} else {
		s.upsertSeen.Delete(key)
	}
	return id, created || before != after, !created && !reportOnline(before) && reportOnline(after), nil
}

// reportOnline reads the online flag from the columns of reportColumns, a JSON
// array that holds the session ID first and the online flag second.
func reportOnline(columns string) bool {
	var cols []json.RawMessage
	if json.Unmarshal([]byte(columns), &cols) != nil || len(cols) < 2 {
		return false
	}
	return string(cols[1]) == "1"
}
