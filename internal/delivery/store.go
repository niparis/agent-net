// Package delivery holds the delivery pipeline's store and coordinator:
// changes, revisions, evidence, step tasks and the rules that own and settle a
// step. The store owns the SQL; the coordinator drives it and starts the
// quiet-window timers.
package delivery

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

// Querier is a *sql.DB or a *sql.Tx.
type Querier interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

// Execer is anything that runs one statement.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Rejection is a refusal that the gateway sends back to the caller as is.
type Rejection string

func (r Rejection) Error() string { return string(r) }

func reject(format string, args ...any) error { return Rejection(fmt.Sprintf(format, args...)) }

// StoreDeps are the gateway callbacks the store calls back into. Each reads
// the gateway's live field, so a test hook set after start is still seen.
type StoreDeps struct {
	Now            func() time.Time
	Settings       func() (settings.Snapshot, error)
	SettingsTx     func(*sql.Tx) (settings.Snapshot, error)
	RepoContext    func(project string) (repo string, snap settings.Snapshot, err error)
	ReadStamp      func() uint64
	ListCache      func(protocol.ChangeListRequest, func() (protocol.ChangeListResult, error)) (protocol.ChangeListResult, error)
	BarRules       func(project string) ([]protocol.BarRule, error)
	SessionProject func(session string) (string, error)
	MachineFacts   func(c protocol.Change, session string) string
	LiteView       func(*protocol.ChangeView)
	ETagOf         func(any) string
	// NudgeLookahead is how far before its due time a reminder may be sent.
	NudgeLookahead time.Duration

	// MergerLeads resolves the parent session of each merger in the tree.
	MergerLeads           func(q Querier, caller string) (map[string]string, error)
	MergerLeadsForCallers func(q Querier, callers []string) (map[string]string, error)
	// TopSession is the network's CTO session, or "" before one is registered.
	TopSession func() (string, error)

	SendToCTO         func(tx *sql.Tx, from, ref, body string) (protocol.Message, bool, error)
	SendToLeadOrCTOTx func(tx *sql.Tx, project, excludeSession, ref, body string) (protocol.Message, bool, error)
	LiveSession       func(q Querier, id string) (string, bool, error)
	GraphKind         func(tx *sql.Tx, name string) (string, error)

	StartDone              func(session string) []string
	FixDefectTx            func(tx *sql.Tx, fixed string, severity int) (bool, error)
	RefreshAfterAutoDefect func()
	FindOwnerWords         func(quote string) (protocol.OwnerWordsFound, error)
	RefreshPickerLogged    func()
	LogMessage             func(m protocol.Message)
	PickerStepCounts       func(step, result string) bool
	AutoDefectFromReport   func(tx *sql.Tx, c protocol.Change, e protocol.Evidence) (bool, error)
	NoteReworkCauseTx      func(tx *sql.Tx, c protocol.Change, e protocol.Evidence) error
	InsertFrictionTx       func(tx *sql.Tx, q protocol.FrictionReportRequest, at int64) error
}

// Store is the delivery pipeline's SQL store.
type Store struct {
	db   DB
	deps StoreDeps
}

// NewStore makes a Store over db. The writer is the only connection that
// writes; a read runs on the pool db already chooses.
func NewStore(db DB, deps StoreDeps) *Store {
	return &Store{db: db, deps: deps}
}

func (s *Store) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now()
	}
	return time.Now()
}

// topSession is the network's CTO session, or "" with no TopSession hook.
func (s *Store) topSession() (string, error) {
	if s.deps.TopSession == nil {
		return "", nil
	}
	return s.deps.TopSession()
}

func (s *Store) logMessage(m protocol.Message) {
	if s.deps.LogMessage != nil {
		s.deps.LogMessage(m)
	}
}

// TaskTarget is one queued step task that a dispatch may hand out. The
// gateway keeps its own target type and converts it here.
type TaskTarget struct {
	id, owner, session string
	revision           int
	ref                protocol.StepRef
	urgent             bool
	createdAt          int64
	isReminder         bool
	wasNotified        bool // Includes expired notices; a pause must not reclassify these as first notices.
	pullForward        bool
	noticeDue          int64
	// reviewerNotice says this is the word a reviewer naming sends, whose
	// task is claimed by the reviewer from the start. Every other notice is
	// only for an unclaimed task.
	reviewerNotice bool
}

// NewTaskTarget makes a target from the fields the gateway's dispatch holds.
func NewTaskTarget(id, owner, session string, revision int, ref protocol.StepRef, urgent bool, createdAt int64, isReminder, wasNotified, pullForward bool, noticeDue int64) TaskTarget {
	return TaskTarget{id: id, owner: owner, session: session, revision: revision, ref: ref, urgent: urgent, createdAt: createdAt, isReminder: isReminder, wasNotified: wasNotified, pullForward: pullForward, noticeDue: noticeDue}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// stateSet writes key. updatedAt is a Unix nanosecond stamp.
func stateSet(q interface {
	Exec(string, ...any) (sql.Result, error)
}, key, value string, updatedAt int64) error {
	_, err := q.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, updatedAt)
	return err
}

const ownerItemKeyPrefix = "owner_item:"

// sessionRepoSQL is shared with queries that run inside a transaction, where
// calling the resolver on the store's single database connection would block.
const sessionRepoSQL = `COALESCE(s.repo_id,NULLIF(s.repo_project,''),s.announced_project)`

// mergerSessionSQL is true when session alias s is the merger registered for
// change alias c: the repo's one merger session. The change's machine does
// not matter, since every change branch is pushed to origin.
func mergerSessionSQL(s string) string {
	return `EXISTS(SELECT 1 FROM repos pm WHERE pm.id=c.project AND pm.merger_session=` + s + `.id)`
}

// repoTopAgentOfSQL is the lead of the Repo named by a SQL expression.
func repoTopAgentOfSQL(repo string) string {
	return `COALESCE((SELECT lead_agent_id FROM repos lr WHERE lr.id=` + repo + `),'')`
}

func repoTopAgentQ(q Querier, repo string) (string, error) {
	var v string
	err := q.QueryRow(`SELECT `+repoTopAgentOfSQL("repos.id")+` FROM repos WHERE id=?`, repo).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return v, err
}

// ctoOpCallText is the exact CTO call an owner item or log line names:
// cto_op with the method and its arguments.
func ctoOpCallText(method string, args map[string]any) string {
	return "cto_op " + callArgsText(struct {
		Method string         `json:"method"`
		Args   map[string]any `json:"args"`
	}{method, args})
}

// callArgsText is the JSON of a call an agent is asked to make. It leaves <, >
// and & as typed: the reader is an agent, not a web page.
func callArgsText(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}
