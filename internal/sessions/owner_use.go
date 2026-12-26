package sessions

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
)

// DecayOwnerUses is a daily-halving score, bounded so it cannot overflow. The
// stored score is as of owner_used_at; reads decay it to the current day.
func DecayOwnerUses(count int, used, now int64) int {
	if used <= 0 || now <= used {
		return count
	}
	days := (now - used) / int64((24*time.Hour)/time.Second)
	if days >= 30 {
		return 0
	}
	return count >> uint(days)
}

// RecordOwnerUse counts one use inside q, which may be a transaction.
func RecordOwnerUse(q Execer, id string, now time.Time) error {
	r, err := dbsessions.On(q).RecordOwnerUse(stmtCtx, dbsessions.RecordOwnerUseParams{Now: now.UnixNano(), Day: int64(24 * time.Hour), ID: id})
	return ownerUseResult(r, err)
}

func ownerUseResult(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return reject("unknown session")
	}
	return nil
}

func (s *Store) RecordOwnerUse(id string) error { return RecordOwnerUse(s.db, id, s.now()) }

// SessionNodeAndHarness is what a prompt report is checked against. It reads
// no more, since it runs for every prompt the owner types.
func (s *Store) SessionNodeAndHarness(id string) (node, harness string, ok bool, err error) {
	row, err := dbsessions.On(s.db).LiveNodeAndHarness(stmtCtx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return row.NodeID, row.Harness, err == nil, err
}

// RecordOwnerPromptUse counts a prompt the owner typed: a use, and the time
// the owner last typed. Viewing or attaching does not call it. One write does
// both.
func (s *Store) RecordOwnerPromptUse(id string) error {
	r, err := dbsessions.On(s.db).RecordOwnerPromptUse(stmtCtx, dbsessions.RecordOwnerPromptUseParams{Now: s.now().UnixNano(), Day: int64(24 * time.Hour), ID: id})
	return ownerUseResult(r, err)
}

func (s *Store) SetSessionPin(id string, pinned bool) error {
	stamp := int64(0)
	if pinned {
		stamp = s.now().UnixNano()
	}
	r, err := dbsessions.On(s.db).SetSessionPin(stmtCtx, dbsessions.SetSessionPinParams{Stamp: stamp, ID: id})
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return reject("unknown session")
	}
	return nil
}

// TempSessionFolder tells whether folder is one of the temp roots the automatic
// archive may clear without asking.
func TempSessionFolder(folder string) bool {
	if !filepath.IsAbs(folder) {
		return false
	}
	folder = filepath.Clean(folder)
	for _, base := range []string{os.TempDir(), "/tmp", "/var/folders", "/private/tmp", "/private/var/folders"} {
		base = filepath.Clean(base)
		if base == "/" || base == "." {
			continue
		}
		if folder == base || strings.HasPrefix(folder, base+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// AutoArchiveAfter is how long a session stays offline and unused before
// AutoArchiveSessions archives it. The tree self-check (rule I4) reads it too.
const AutoArchiveAfter = 7 * 24 * time.Hour

// AutoArchiveSessions makes the selection and updates under the same lock.
func (s *Store) AutoArchiveSessions() ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := s.now()
	cutoff := now.Add(-AutoArchiveAfter).UnixNano()
	q := dbsessions.On(tx)
	candidates, err := q.AutoArchiveCandidates(stmtCtx, cutoff)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, c := range candidates {
		active := c.Active
		if s.deps.PendingHeartbeat != nil {
			seen, lastActive, _ := s.deps.PendingHeartbeat(c.ID)
			active = max(active, seen, lastActive)
		}
		if TempSessionFolder(c.Cwd) || active < cutoff {
			ids = append(ids, c.ID)
		}
	}
	for _, id := range ids {
		if err = q.SetArchivedAt(stmtCtx, dbsessions.SetArchivedAtParams{ArchivedAt: now.UnixNano(), ID: id}); err != nil {
			return nil, err
		}
		// I4: an archived lead hands its lead to a live session in the
		// same transaction.
		if err = s.keepLeadOfSessionTx(tx, id); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}
