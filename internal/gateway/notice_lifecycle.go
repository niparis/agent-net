package gateway

import (
	"fmt"
)

// retireObsoleteNotices finalizes checks that no longer represent the current
// question, and step notices with no remaining current task association. A
// check for a session that waits on its owner never represents it. A batch
// with any current association is kept for delivery.
func (s *Store) retireObsoleteNotices() error {
	// A task whose phase ended must be closed before its notices are judged,
	// or a claimed task keeps a notice alive forever.
	if err := s.retireObsoleteStepTasks(); err != nil {
		return err
	}
	// This runs on every pending read and every minute tick, and mostly there is
	// nothing to retire. Each kind is looked for on the read pool first, so a
	// quiet run takes no turn on the writer.
	var expired int64
	for _, kind := range []struct {
		where  string
		retire func(sqlExecer) (int64, error)
	}{
		{obsoleteCheckWhere, retireObsoleteCheckMessages},
		{unlinkedStepWhere, retireUnlinkedStepMessages},
		{emptyNudgeWhere, retireEmptyNudgeBatches},
	} {
		var found bool
		if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE ` + kind.where + `)`).Scan(&found); err != nil {
			return err
		}
		if !found {
			continue
		}
		n, err := kind.retire(s.db)
		if err != nil {
			return err
		}
		expired += n
	}
	if expired > 0 {
		s.logf("notices.retired", "count", expired)
	}
	return nil
}

// obsoleteCheckWhere matches a check that no longer asks the current question.
var obsoleteCheckWhere = fmt.Sprintf(`sender='agent-net' AND state IN ('stored','dispatched') AND
 (idem_key GLOB 'check:*' AND (NOT EXISTS (
   SELECT 1 FROM sessions c WHERE c.id=messages.recipient AND c.check_waiting=1
   AND messages.idem_key='check:' || c.id || ':' || c.check_day || ':' || c.check_day_count)
   OR `+ownerBlockedSQL+`))`, "messages.recipient")

func retireObsoleteCheckMessages(ex sqlExecer) (int64, error) {
	res, err := ex.Exec(`UPDATE messages SET state='expired' WHERE ` + obsoleteCheckWhere)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
