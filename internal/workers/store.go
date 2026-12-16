// Package workers holds the worker store and its coordinator: the picker
// table, prices, run and unavailable caches, worker log, starts, ratings,
// defects and assessments. It runs no goroutine and starts no timer; the
// gateway drives it.
package workers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// DB is the database a Store reads and writes. It has the sqlc statement
// methods of the workers domain, so the store hands its own connection to the
// domain package as it stands.
type DB interface {
	dbworkers.DBTX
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

// Rejection is a refusal that the gateway sends back to the caller as is.
type Rejection string

func (r Rejection) Error() string { return string(r) }

func reject(format string, args ...any) error { return Rejection(fmt.Sprintf(format, args...)) }

// OpenChangeDiff is one open change's branch and changed files, for the brief
// overlap check. The gateway reads it from the delivery tables.
type OpenChangeDiff struct {
	Kind   string
	ID     string
	Branch string
	Paths  []string
}

// ReleaseTag is one released tag and the time it was recorded, for the weekly
// scores. The gateway reads it from the delivery evidence.
type ReleaseTag struct {
	Tag string
	At  int64
}

// StoreDeps are the gateway callbacks the store calls back into. Each reads
// the gateway's live field, so a test hook set after start is still seen.
type StoreDeps struct {
	Now  func() time.Time
	Logf func(event string, kv ...any)

	Settings       func() (settings.Snapshot, error)
	SettingsTx     func(*sql.Tx) (settings.Snapshot, error)
	SetOwnerTx     func(tx *sql.Tx, key string, v any, actor string) (bool, error)
	SettingsNotify func()

	Agents     func(protocol.QueryAgents) ([]protocol.AgentView, error)
	AgentsBase func(protocol.QueryAgents) ([]protocol.AgentView, error)

	OpenChangeDiffs func(project string) ([]OpenChangeDiff, error)
	LookupChangeTx  func(tx *sql.Tx, id string) (protocol.Change, bool, error)
	OrderAbove      func(q Querier, sender, recipient string, now time.Time) (protocol.OrderInfo, bool, error)

	FailedStepsBySession func() (map[string]map[string]int, error)
	WeeklyReleases       func(start, end int64) ([]ReleaseTag, error)

	Hostname func(nodeID string) string
	// EventTx and Event write a gateway event, inside and outside a transaction.
	EventTx func(tx *sql.Tx, kind, nodeID, sessionID, messageID, detail string)
	Event   func(kind, nodeID, sessionID, messageID, detail string)
}

// Store is the worker SQL store.
type Store struct {
	db   DB
	deps StoreDeps

	picker pickerState
	prices priceState

	runsMu sync.Mutex
	runs   *RunsSnapshot

	// unavailable holds the models each machine could not run at launch,
	// until its next harness inventory (model_unavailable.go).
	unavailableMu sync.Mutex
	unavailable   map[string]map[string]string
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

func (s *Store) logf(event string, kv ...any) {
	if s.deps.Logf != nil {
		s.deps.Logf(event, kv...)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// stateGet returns the value of key, and false when it is not set.
func stateGet(q dbworkers.DBTX, key string) (string, bool, error) {
	v, err := dbworkers.GatewayStateValue(q, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// ownerRaw reads the stored JSON of an owner value. ok is false when the owner
// never set it.
func ownerRaw(q dbworkers.DBTX, key string) (raw string, ok bool, err error) {
	raw, err = dbworkers.OwnerSettingValue(q, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return raw, err == nil, err
}

func ownerJSON(q dbworkers.DBTX, key string, v any) (bool, error) {
	raw, ok, err := ownerRaw(q, key)
	return decodeStored(raw, ok, err, v)
}

func stateJSON(q dbworkers.DBTX, key string, v any) (bool, error) {
	raw, ok, err := stateGet(q, key)
	return decodeStored(raw, ok, err, v)
}

func decodeStored(raw string, ok bool, err error, v any) (bool, error) {
	if err != nil || !ok {
		return false, err
	}
	return true, json.Unmarshal([]byte(raw), v)
}

// stateSet writes key. updatedAt is a Unix nanosecond stamp.
func stateSet(q dbworkers.DBTX, key, value string, updatedAt int64) error {
	return dbworkers.SetGatewayState(q, key, value, updatedAt)
}
