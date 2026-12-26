package gateway

import (
	"sync"

	dbmessages "github.com/niparis/agent-net/internal/db/messages"
)

var (
	stepTasksNoticeKeys     = []string{"delivery_changes", "delivery_step_tasks"}
	obsoleteCheckNoticeKeys = []string{"messages", "sessions.waiting", "sessions.check_waiting", "sessions.check_day", "sessions.check_day_count"}
	unlinkedStepNoticeKeys  = []string{"messages", "delivery_step_tasks", "delivery_changes"}
)

type cleanStamp struct {
	clean bool
	stamp uint64
}

// noticeCheckState remembers the last stamp at which each obsolete-notice scan
// found nothing to retire, so quiet ticks and pending reads avoid disk scans.
type noticeCheckState struct {
	mu        sync.Mutex
	stepTasks cleanStamp
	checks    [2]cleanStamp
}

// retireObsoleteNotices finalizes checks that no longer represent the current
// question, and step notices with no remaining current task association. A
// check for a session that waits on its owner never represents it. A batch
// with any current association is kept for delivery.
func (s *Store) retireObsoleteNotices() error {
	// A task whose phase ended must be closed before its notices are judged,
	// or a claimed task keeps a notice alive forever.
	if s.connector != nil {
		stamp := s.readStamp(stepTasksNoticeKeys)
		s.noticeCache.mu.Lock()
		skip := s.noticeCache.stepTasks.clean && s.noticeCache.stepTasks.stamp == stamp
		s.noticeCache.mu.Unlock()
		if !skip {
			if err := s.retireObsoleteStepTasks(); err != nil {
				return err
			}
			clean := s.readStamp(stepTasksNoticeKeys) == stamp
			s.noticeCache.mu.Lock()
			s.noticeCache.stepTasks = cleanStamp{clean: clean, stamp: stamp}
			s.noticeCache.mu.Unlock()
		}
	} else if err := s.retireObsoleteStepTasks(); err != nil {
		return err
	}
	// This runs on every pending read and every minute tick, and mostly there is
	// nothing to retire. Each kind is looked for on the read pool first, so a
	// quiet run takes no turn on the writer.
	obsoleteCheck := dbmessages.ObsoleteCheckWhere(ownerBlockedSQL)
	var expired int64
	for i, kind := range []struct {
		where  string
		keys   []string
		retire func() (int64, error)
	}{
		{obsoleteCheck, obsoleteCheckNoticeKeys, func() (int64, error) { return dbmessages.RetireObsoleteChecks(s.db, obsoleteCheck) }},
		{unlinkedStepWhere, unlinkedStepNoticeKeys, func() (int64, error) { return retireUnlinkedStepMessages(s.db) }},
	} {
		var stamp uint64
		if s.connector != nil {
			stamp = s.readStamp(kind.keys)
			s.noticeCache.mu.Lock()
			skip := s.noticeCache.checks[i].clean && s.noticeCache.checks[i].stamp == stamp
			s.noticeCache.mu.Unlock()
			if skip {
				continue
			}
		}
		found, err := dbmessages.CheckExists(s.db, kind.where)
		if err != nil {
			return err
		}
		if !found {
			if s.connector != nil {
				clean := s.readStamp(kind.keys) == stamp
				s.noticeCache.mu.Lock()
				s.noticeCache.checks[i] = cleanStamp{clean: clean, stamp: stamp}
				s.noticeCache.mu.Unlock()
			}
			continue
		}
		n, err := kind.retire()
		if err != nil {
			return err
		}
		if s.connector != nil {
			s.noticeCache.mu.Lock()
			s.noticeCache.checks[i] = cleanStamp{}
			s.noticeCache.mu.Unlock()
		}
		expired += n
	}
	if expired > 0 {
		s.logf("notices.retired", "count", expired)
	}
	return nil
}
