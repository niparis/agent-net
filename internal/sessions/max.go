package sessions

import (
	"database/sql"
	"sync"
	"sync/atomic"
	"time"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// startHolds track sessions being started: launch provenance
// (ReserveRepoStart) and the owner's Agent choice (ReserveSessionAgent), with
// the choices that failed. No session row exists before the harness registers,
// so they live in memory, and a gateway restart drops them. mu guards only the
// maps: code that holds it never waits on the database, because a registration
// takes it while its transaction holds the one write connection.
type startHolds struct {
	mu      sync.Mutex
	version atomic.Uint64
	repo    map[[2]string]*repoHold   // machine, start reference
	agents  map[[3]string]*agentStart // machine, harness, native ID ('' until known)
	failed  map[[2]string]*agentStart // machine, start reference
}

// HoldsVersion returns a counter that moves whenever a start hold is added or removed.
func (s *Store) HoldsVersion() uint64 { return s.holds.version.Load() }

type repoHold struct {
	repo, harness, native string
	expires               time.Time
}

// ReserveRepoStart records launch provenance until the harness registers.
// Registration itself remains unrestricted, including terminal sessions.
func (s *Store) ReserveRepoStart(node string, p protocol.RepoStartReservation) (protocol.RepoStartResult, error) {
	var out protocol.RepoStartResult
	if err := s.requireMachineOwner(node, p.Owner, "session start requires the owner of this machine"); err != nil {
		return out, err
	}
	if p.Ref == "" {
		return out, reject("session start needs a reference")
	}
	online, err := dbsessions.On(s.db).RunningRepoStart(stmtCtx, dbsessions.RunningRepoStartParams{NodeID: node, Harness: p.Harness, NativeID: p.NativeID})
	if err != nil && err != sql.ErrNoRows {
		return out, err
	}
	h, key, now := &s.holds, [2]string{node, p.Ref}, s.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if p.Release || p.NativeID != "" {
		if hold := h.repo[key]; hold != nil && !p.Release && !online {
			hold.native = p.NativeID
		} else {
			delete(h.repo, key)
		}
		return out, nil
	}
	for k, hold := range h.repo {
		if !now.Before(hold.expires) {
			delete(h.repo, k)
		}
	}
	if out.Reserved = h.repo[key] != nil; out.Reserved {
		return out, nil
	}
	if !p.Check {
		if h.repo == nil {
			h.repo = map[[2]string]*repoHold{}
		}
		h.repo[key] = &repoHold{repo: p.Project, harness: p.Harness, expires: now.Add(2 * time.Minute)}
		out.Reserved = true
	}
	return out, nil
}

// ReleaseRepoHold ends the hold a registering session used and says whether it
// had one with its native ID.
func (s *Store) ReleaseRepoHold(node, harness, native, repo string) bool {
	return s.holds.releaseRepoHold(node, harness, native, repo)
}

// releaseRepoHold ends the hold a registering session used and says whether
// it had one with its native ID. Without one, a repo given here (a new
// session: Codex can hand a terminal over before it has a native ID) ends the
// oldest unnamed hold of its harness and repo.
func (h *startHolds) releaseRepoHold(node, harness, native, repo string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	var oldest [2]string
	for k, hold := range h.repo {
		if k[0] != node || hold.harness != harness {
			continue
		}
		if native != "" && hold.native == native {
			delete(h.repo, k)
			return true
		}
		if repo != "" && hold.native == "" && hold.repo == repo && (oldest[0] == "" || hold.expires.Before(h.repo[oldest].expires)) {
			oldest = k
		}
	}
	delete(h.repo, oldest)
	return false
}

// requireMachineOwner is the check every start path runs.
func (s *Store) requireMachineOwner(node, owner, refusal string) error {
	return requireOwner(s.db, node, owner, refusal)
}
