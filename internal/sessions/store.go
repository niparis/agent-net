// Package sessions holds the gateway's session lifecycle store: registration,
// replacement, naming, start holds, the stall sweep, archiving and the CTO and
// bot records. The store owns the SQL; the gateway supplies the calls that
// reach past it, such as the org graph, settings and delivery.
package sessions

import (
	"database/sql"
	"fmt"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// DB is the database a Store reads and writes.
type DB interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
	Begin() (*sql.Tx, error)
}

// Queryer is a store or a transaction that reads rows.
type Queryer interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

// RowQueryer is a store, a transaction or a cached read that answers one row.
type RowQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

// AskDB is what both a store and a transaction offer.
type AskDB interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Execer is anything that runs one statement.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Rejection is a refusal that the gateway sends back to the caller as is.
type Rejection string

func (r Rejection) Error() string { return string(r) }

func reject(format string, args ...any) error { return Rejection(fmt.Sprintf(format, args...)) }

// DefaultGraphRefGateSQL is the typed Graph gate the identity checks read. The
// gateway passes its own copy of the same subquery.
const DefaultGraphRefGateSQL = `(SELECT value FROM gateway_state WHERE key='graph_ref_gate')`

// DefaultSessionRepoSQL is the repo a session speaks for, resolved the same way
// every reader resolves it. The gateway passes its own copy of the subquery.
const DefaultSessionRepoSQL = `COALESCE(s.repo_id,NULLIF(s.repo_project,''),s.announced_project)`

// StoreDeps are the gateway callbacks the store calls back into. Each reads the
// gateway's live field, so a test hook set after start is still seen.
type StoreDeps struct {
	Now  func() time.Time
	Logf func(event string, kv ...any)

	Event           func(kind, nodeID, sessionID, messageID, detail string)
	EventTx         func(q Execer, kind, nodeID, sessionID, messageID, detail string)
	BumpStateTopics func(topics ...string)

	KeepLeadTx                  func(q AskDB, agent string) error
	KeepLeadOfSessionTx         func(q AskDB, session string) error
	AgentLeadsAnythingQ         func(q Queryer, agent string) (bool, error)
	AssignDefaultSessionAgentsQ func(q AskDB, where string, args ...any) error

	Agent              func(sessionID string) (protocol.AgentView, bool, error)
	QueryAgentsTx      func(q Queryer, where string, args ...any) ([]protocol.AgentView, error)
	QueryMessages      func(suffix string, args ...any) ([]protocol.Message, error)
	SessionDisplayName func(id string) (string, error)
	UpsertSessionTx    func(q AskDB, nodeID string, in protocol.SessionInfo, cto ...bool) (id string, created bool, err error)
	LogNewSession      func(id, node string, in protocol.SessionInfo)
	CopyAgentNotesTx   func(q AskDB, from, to string, now time.Time) (copied, kept []string, err error)
	ChooseSessionName  func(q Queryer, nodeID, sessionID, current string, replaced bool, in protocol.SessionInfo) (string, error)

	RetireObsoleteNotices func() error
	SettingsSnapshot      func() (settings.Snapshot, error)
	ParseCheckAnswer      func(task string) (kind, line string)
	SessionLabelTx        func(q RowQueryer, id string) string
	SendToLeadOrCTOTx     func(q AskDB, project, excludeSession, ref, body string) (protocol.Message, bool, error)
	FormatPairs           func(kv ...any) string
	StoreAutomaticMessage func(p protocol.MsgSend) (protocol.Message, bool, error)

	GraphRefGateSQL string
	SessionRepoSQL  string
}

// Store is the session lifecycle's SQLite store.
type Store struct {
	db         DB
	deps       StoreDeps
	holds      startHolds
	upsertSeen sync.Map
}

// NewStore returns a store over db.
func NewStore(db DB, deps StoreDeps) *Store {
	if deps.GraphRefGateSQL == "" {
		deps.GraphRefGateSQL = DefaultGraphRefGateSQL
	}
	if deps.SessionRepoSQL == "" {
		deps.SessionRepoSQL = DefaultSessionRepoSQL
	}
	return &Store{db: db, deps: deps}
}

func (s *Store) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now()
	}
	return time.Now()
}

func (s *Store) logf(event string, kv ...any) {
	if s.deps.Logf != nil {
		s.deps.Logf(event, kv...)
	}
}

func (s *Store) event(kind, nodeID, sessionID, messageID, detail string) {
	if s.deps.Event != nil {
		s.deps.Event(kind, nodeID, sessionID, messageID, detail)
	}
}

// eventTx records an event on q, which is an open transaction or another
// executor. It never reaches s.db, so it is safe inside a transaction.
func (s *Store) eventTx(q Execer, kind, nodeID, sessionID, messageID, detail string) {
	if s.deps.EventTx != nil {
		s.deps.EventTx(q, kind, nodeID, sessionID, messageID, detail)
	}
}

func (s *Store) bumpStateTopics(topics ...string) {
	if s.deps.BumpStateTopics != nil {
		s.deps.BumpStateTopics(topics...)
	}
}

func (s *Store) keepLeadTx(q AskDB, agent string) error {
	if s.deps.KeepLeadTx == nil {
		return nil
	}
	return s.deps.KeepLeadTx(q, agent)
}

func (s *Store) keepLeadOfSessionTx(q AskDB, session string) error {
	if s.deps.KeepLeadOfSessionTx == nil {
		return nil
	}
	return s.deps.KeepLeadOfSessionTx(q, session)
}

func (s *Store) agentLeadsAnythingQ(q Queryer, agent string) (bool, error) {
	if s.deps.AgentLeadsAnythingQ == nil {
		return false, nil
	}
	return s.deps.AgentLeadsAnythingQ(q, agent)
}

func (s *Store) assignDefaultSessionAgentsQ(q AskDB, where string, args ...any) error {
	if s.deps.AssignDefaultSessionAgentsQ == nil {
		return nil
	}
	return s.deps.AssignDefaultSessionAgentsQ(q, where, args...)
}

func (s *Store) agent(sessionID string) (protocol.AgentView, bool, error) {
	if s.deps.Agent == nil {
		return protocol.AgentView{}, false, nil
	}
	return s.deps.Agent(sessionID)
}

func (s *Store) queryAgentsTx(q Queryer, where string, args ...any) ([]protocol.AgentView, error) {
	if s.deps.QueryAgentsTx == nil {
		return nil, nil
	}
	return s.deps.QueryAgentsTx(q, where, args...)
}

func (s *Store) queryMessages(suffix string, args ...any) ([]protocol.Message, error) {
	if s.deps.QueryMessages == nil {
		return nil, nil
	}
	return s.deps.QueryMessages(suffix, args...)
}

func (s *Store) sessionDisplayName(id string) (string, error) {
	if s.deps.SessionDisplayName == nil {
		return "", nil
	}
	return s.deps.SessionDisplayName(id)
}

func (s *Store) upsertSessionTx(q AskDB, nodeID string, in protocol.SessionInfo, cto ...bool) (string, bool, error) {
	if s.deps.UpsertSessionTx == nil {
		return "", false, nil
	}
	return s.deps.UpsertSessionTx(q, nodeID, in, cto...)
}

func (s *Store) logNewSession(id, node string, in protocol.SessionInfo) {
	if s.deps.LogNewSession != nil {
		s.deps.LogNewSession(id, node, in)
	}
}

func (s *Store) copyAgentNotesTx(q AskDB, from, to string, now time.Time) (copied, kept []string, err error) {
	if s.deps.CopyAgentNotesTx == nil {
		return nil, nil, nil
	}
	return s.deps.CopyAgentNotesTx(q, from, to, now)
}

func (s *Store) chooseSessionName(q Queryer, nodeID, sessionID, current string, replaced bool, in protocol.SessionInfo) (string, error) {
	if s.deps.ChooseSessionName == nil {
		return "", nil
	}
	return s.deps.ChooseSessionName(q, nodeID, sessionID, current, replaced, in)
}

func (s *Store) retireObsoleteNotices() error {
	if s.deps.RetireObsoleteNotices == nil {
		return nil
	}
	return s.deps.RetireObsoleteNotices()
}

func (s *Store) settingsSnapshot() (settings.Snapshot, error) {
	if s.deps.SettingsSnapshot == nil {
		return settings.Snapshot{}, nil
	}
	return s.deps.SettingsSnapshot()
}

func (s *Store) parseCheckAnswer(task string) (kind, line string) {
	if s.deps.ParseCheckAnswer == nil {
		return "", ""
	}
	return s.deps.ParseCheckAnswer(task)
}

func (s *Store) sessionLabelTx(q RowQueryer, id string) string {
	if s.deps.SessionLabelTx == nil {
		return ""
	}
	return s.deps.SessionLabelTx(q, id)
}

func (s *Store) sendToLeadOrCTOTx(q AskDB, project, excludeSession, ref, body string) (protocol.Message, bool, error) {
	if s.deps.SendToLeadOrCTOTx == nil {
		return protocol.Message{}, false, nil
	}
	return s.deps.SendToLeadOrCTOTx(q, project, excludeSession, ref, body)
}

func (s *Store) formatPairs(kv ...any) string {
	if s.deps.FormatPairs == nil {
		var out string
		for i := 0; i+1 < len(kv); i += 2 {
			out += fmt.Sprint(kv[i], "=", kv[i+1], " ")
		}
		return out
	}
	return s.deps.FormatPairs(kv...)
}

func (s *Store) storeAutomaticMessage(p protocol.MsgSend) (protocol.Message, bool, error) {
	if s.deps.StoreAutomaticMessage == nil {
		return protocol.Message{}, false, nil
	}
	return s.deps.StoreAutomaticMessage(p)
}

func (s *Store) graphRefGateSQL() string {
	if s.deps.GraphRefGateSQL != "" {
		return s.deps.GraphRefGateSQL
	}
	return DefaultGraphRefGateSQL
}

func (s *Store) sessionRepoSQL() string {
	if s.deps.SessionRepoSQL != "" {
		return s.deps.SessionRepoSQL
	}
	return DefaultSessionRepoSQL
}
