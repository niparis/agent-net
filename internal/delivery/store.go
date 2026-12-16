// Package delivery holds the delivery pipeline's store and coordinator:
// changes, revisions, evidence, step tasks and the rules that own and settle a
// step. The store owns the SQL; the coordinator drives it and starts the
// quiet-window timers.
package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
	dbdelivery "github.com/niparis/agent-net/internal/db/delivery"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// DB is the database a Store reads and writes. The sqlc queries of the
// delivery tables take the context methods, which *db.DB and *sql.DB have too.
type DB interface {
	dbdelivery.DBTX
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
	Now         func() time.Time
	Settings    func() (settings.Snapshot, error)
	SettingsTx  func(*sql.Tx) (settings.Snapshot, error)
	RepoContext func(ctx context.Context, project string) (repo string, snap settings.Snapshot, err error)
	ReadStamp   func() uint64
	// ListCache keeps a change list until something it read is written: the
	// load runs every statement with the context it is given.
	ListCache    func(context.Context, protocol.ChangeListRequest, func(context.Context) (protocol.ChangeListResult, error)) (protocol.ChangeListResult, error)
	MachineFacts func(c protocol.Change, session string) string
	LiteView     func(*protocol.ChangeView)
	ETagOf       func(any) string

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
	// ctx is set on the view ForRead makes, which lives for one read.
	ctx context.Context
}

// NewStore makes a Store over db. The writer is the only connection that
// writes; a read runs on the pool db already chooses.
func NewStore(db DB, deps StoreDeps) *Store {
	return &Store{db: db, deps: deps}
}

// ForRead is the store as one kept read sees it: its statements, and the reads
// it asks the gateway for, are recorded by the read recorder of ctx.
func (s *Store) ForRead(ctx context.Context) *Store {
	return &Store{db: storedb.ForRead(ctx, s.db), deps: s.deps, ctx: ctx}
}

func (s *Store) context() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// q is the sqlc queries of the delivery tables over the store's database.
func (s *Store) q() *dbdelivery.Queries { return dbdelivery.New(s.db) }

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
	// reviewerNotice says this is the word a reviewer naming sends, whose
	// task is claimed by the reviewer from the start. Every other notice is
	// only for an unclaimed task.
	reviewerNotice bool
}

// NewTaskTarget makes a target from the fields the gateway's dispatch holds.
func NewTaskTarget(id, owner, session string, revision int, ref protocol.StepRef, urgent bool) TaskTarget {
	return TaskTarget{id: id, owner: owner, session: session, revision: revision, ref: ref, urgent: urgent}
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
func stateSet(q dbdelivery.DBTX, key, value string, updatedAt int64) error {
	return dbdelivery.New(q).SetGatewayState(context.Background(), dbdelivery.SetGatewayStateParams{Key: key, Value: value, UpdatedAt: updatedAt})
}

const ownerItemKeyPrefix = "owner_item:"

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
