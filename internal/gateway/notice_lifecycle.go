package gateway

import (
	dbmessages "github.com/niparis/agent-net/internal/db/messages"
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
	obsoleteCheck := dbmessages.ObsoleteCheckWhere(ownerBlockedSQL)
	var expired int64
	for _, kind := range []struct {
		where  string
		retire func() (int64, error)
	}{
		{obsoleteCheck, func() (int64, error) { return dbmessages.RetireObsoleteChecks(s.db, obsoleteCheck) }},
		{unlinkedStepWhere, func() (int64, error) { return retireUnlinkedStepMessages(s.db) }},
	} {
		found, err := dbmessages.CheckExists(s.db, kind.where)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		n, err := kind.retire()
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
