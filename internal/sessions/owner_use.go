package sessions

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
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
	r, err := q.Exec(`UPDATE sessions SET `+OwnerUseSetSQL+` WHERE id=?`, now.UnixNano(), int64(24*time.Hour), now.UnixNano(), id)
	return ownerUseResult(r, err)
}

// OwnerUseSetSQL counts one use. Its parameters are now, one day and now, the
// times in Unix nanoseconds.
const OwnerUseSetSQL = `owner_uses=MIN(1000000, (owner_uses >> MIN(30, MAX(0, (? - owner_used_at) / ?))) + 1), owner_used_at=?`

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
	err = s.db.QueryRow(`SELECT node_id,harness FROM sessions WHERE id=? AND archived_at=0`, id).Scan(&node, &harness)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return node, harness, err == nil, err
}

// RecordOwnerPromptUse counts a prompt the owner typed: a use, and the time
// the owner last typed. Viewing or attaching does not call it. One write does
// both.
func (s *Store) RecordOwnerPromptUse(id string) error {
	now := s.now().UnixNano()
	r, err := s.db.Exec(`UPDATE sessions SET `+OwnerUseSetSQL+`, owner_typed_at=? WHERE id=?`, now, int64(24*time.Hour), now, now, id)
	return ownerUseResult(r, err)
}

func (s *Store) SetSessionPin(id string, pinned bool) error {
	stamp := int64(0)
	if pinned {
		stamp = s.now().UnixNano()
	}
	r, err := s.db.Exec(`UPDATE sessions SET pinned_at=CASE WHEN ?<>0 AND pinned_at<>0 THEN pinned_at ELSE ? END WHERE id=? AND archived_at=0`, stamp, stamp, id)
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
	rows, err := tx.Query(`SELECT s.id,s.cwd,MAX(s.last_active,s.last_seen,s.created_at) FROM sessions s WHERE s.archived_at=0 AND s.online=0 AND s.pinned_at=0 AND s.owner_used_at<? AND s.harness NOT IN ('owner','cto','bot') AND s.id<>COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'') AND NOT EXISTS(SELECT 1 FROM repos WHERE merger_session=s.id) ORDER BY s.id`, cutoff)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id, cwd string
		var active int64
		if err = rows.Scan(&id, &cwd, &active); err != nil {
			rows.Close()
			return nil, err
		}
		if TempSessionFolder(cwd) || active < cutoff {
			ids = append(ids, id)
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, id := range ids {
		if _, err = tx.Exec(`UPDATE sessions SET archived_at=? WHERE id=?`, now.UnixNano(), id); err != nil {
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
