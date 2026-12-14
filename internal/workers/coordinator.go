package workers

// The coordinator drives the worker decisions the store records: choosing a
// model, previewing the pick, live profile actions, price refreshes and the
// protocol answers that follow a start. The store owns the SQL; the
// coordinator owns the decision and the gateway callbacks.

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// NodeCall sends one frame to a machine over the connection it was read from,
// so one start talks to one connection. It answers ErrNodeGone when that
// connection ends first.
type NodeCall func(ctx context.Context, method string, payload any) (json.RawMessage, error)

// NodeLoad is the newest load report of a machine, as placement reads it.
type NodeLoad struct {
	// RoomKnown says the report is fresh and says how much room there is.
	RoomKnown bool
	Load      protocol.WorkerLoad
	// Handed counts the starts handed to the machine since the report.
	Handed int
}

// CoordDeps are the gateway callbacks the coordinator calls back into. Each
// reads the gateway's live field, so a test hook set after start is still seen.
type CoordDeps struct {
	Now            func() time.Time
	Logf           func(event string, kv ...any)
	PickerTable    func() *protocol.PickerTable
	OwnerQuotas    func(nodeID string) *protocol.Quotas
	Hostname       func(nodeID string) string
	IsProtected    func(harness, model string, setting protocol.ProtectedProviders) bool
	NodeOnline     func(nodeID string) bool
	NodesWithState func() ([]protocol.NodeView, error)
	Nodes          func() ([]protocol.NodeView, error)
	AgentStored    func(sessionID string) (protocol.AgentView, bool, error)
	Event          func(kind, nodeID, sessionID, messageID, detail string)

	// ModelAuthChecker answers whether a machine's harness is blocked for a
	// model. It is read once per harness in a facts snapshot.
	ModelAuthChecker func(nodeID, harness string) (func(model string) bool, error)

	// PreviewMemoGet and PreviewMemoPut keep the preview of each node outside
	// the coordinator. When they are nil the coordinator keeps it itself.
	PreviewMemoGet func(node string, key [32]byte) (picks, reasons, models map[string]string, ok bool)
	PreviewMemoPut func(node string, key [32]byte, picks, reasons, models map[string]string)

	ProfileCheckLimit func() time.Duration
	LiveModels        func(ctx context.Context, node protocol.NodeView, harness, filter string) (protocol.ModelListResult, error)
	TestModel         func(ctx context.Context, node protocol.NodeView, harness, model, effort string) (protocol.ModelTestResult, error)
	ModelUsage        func(nodeID, harness string, window time.Duration) (map[string]int, error)
	FailedModels      func(nodeID, harness string) (map[string]time.Time, error)
	SucceededModels   func(nodeID, harness string) (map[string]time.Time, error)

	WorkerStopped func(sessionID string) (bool, error)
	SessionNode   func(sessionID string) (string, error)
	EnqueueWorker func(ctx context.Context, nodeID string, frame protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error)

	// The queue counters stay on the gateway, which checks them before it
	// calls in. When they are nil the coordinator keeps its own.
	QueueCount   *atomic.Int64
	QueueRunning *atomic.Bool
	QueueVersion *atomic.Uint64

	// NodeConn is the machine's connection now, or nil when it is away.
	NodeConn                func(nodeID string) NodeCall
	GoBackground            func(fn func(context.Context)) bool
	Dispatch                func(ctx context.Context, m protocol.Message) bool
	OnWorktreeGhostsCleaned func(ctx context.Context)
	NodeLoads               func(now time.Time) map[string]NodeLoad
	NodeInFlight            func(nodeID string) int
	// LaunchSlot counts a start handed to a machine until the returned call.
	LaunchSlot       func(nodeID string) func()
	SkipBriefChecks  func() bool
	RelayWait        func() time.Duration
	ResumeAnswerWait func() time.Duration

	Agent                    func(sessionID string) (protocol.AgentView, bool, error)
	WorkerForContinue        func(ref, owner string) (protocol.AgentView, bool, error)
	DisplayName              func(sessionID string) string
	NodesInfo                func() (protocol.NodesInfo, error)
	Projects                 func(name string) ([]protocol.ProjectView, error)
	WorkerPermissions        func(nodeID, project string) (string, error)
	LastQuotas               func(nodeID string) *protocol.Quotas
	RecordQuotaBlock         func(nodeID string, b protocol.QuotaBlock, detail string) error
	RecordModelFailure       func(nodeID, harness, model string, failure ...string) error
	RecordModelAuthFailure   func(nodeID, harness, model string) error
	RecordModelSuccess       func(nodeID, harness, model string) error
	ModelAuthBlocked         func(nodeID, harness, model string) (bool, error)
	SetWorkerSessionEnded    func(nodeID, sessionID string, generation ...int) error
	SetWorkerRunActive       func(nodeID, sessionID string, generation ...int) error
	SetSessionWorkerRework   func(nodeID, sessionID string, cont, fix int, asked, used string, auto ...int) error
	CleanWorkers             func(nodeID string, age time.Duration, running []string) (int, error)
	CleanWorktreeSessions    func(nodeID, dir string) (int, error)
	StoreMessage             func(p protocol.MsgSend) (protocol.Message, bool, error)
	Withdraw                 func(id, actor string) (protocol.Message, error)
	WithdrawForStoppedWorker func(sessionID string) ([]protocol.Message, error)
	StartReportNotice        func(owner, id, body string) (protocol.Message, bool, error)

	// Gateway rules and formats that code outside the worker moves also uses.
	OwnerSaid            func(p protocol.WorkerStartFrame, owner protocol.AgentView) bool
	ModelNamed           func(model string) bool
	OneLine              func(s string, limit int) string
	NotStartedReasonText func(reason string) string
	MaxNotStartedReason  int
	Pairs                func(kv ...any) string
}

// Coordinator drives the worker decisions of one store. It runs no goroutine
// and starts no timer.
type Coordinator struct {
	store *Store
	deps  CoordDeps

	// rotationMu orders the read and the write of the rotation one start
	// makes, so two starts cannot take the same step. It is a leaf lock.
	rotationMu sync.Mutex

	// resumes counts the restarts under way per session. resumesMu is a leaf
	// lock.
	resumesMu sync.Mutex
	resumes   map[string]int

	localQueueCount   atomic.Int64
	localQueueRunning atomic.Bool
	localQueueVersion atomic.Uint64

	// memo is the preview cache used when the gateway passes no hooks.
	memo PreviewMemo
}

// NewCoordinator makes a coordinator over store. Its deps are the gateway
// callbacks it drives.
func NewCoordinator(store *Store, deps CoordDeps) *Coordinator {
	return &Coordinator{store: store, deps: deps}
}

// Close drops the preview cache the coordinator kept itself.
func (c *Coordinator) Close() {
	c.memo.reset()
}

func (c *Coordinator) now() time.Time {
	if c.deps.Now != nil {
		return c.deps.Now()
	}
	return time.Now()
}

func (c *Coordinator) logf(event string, kv ...any) {
	if c.deps.Logf != nil {
		c.deps.Logf(event, kv...)
	}
}

func (c *Coordinator) pickerTable() *protocol.PickerTable {
	if c.deps.PickerTable != nil {
		return c.deps.PickerTable()
	}
	return c.store.PickerTable()
}

func (c *Coordinator) ownerQuotas(nodeID string) *protocol.Quotas {
	if c.deps.OwnerQuotas != nil {
		return c.deps.OwnerQuotas(nodeID)
	}
	return nil
}

func (c *Coordinator) hostname(nodeID string) string {
	if c.deps.Hostname != nil {
		return c.deps.Hostname(nodeID)
	}
	return ""
}

func (c *Coordinator) isProtected(harness, model string, setting protocol.ProtectedProviders) bool {
	if c.deps.IsProtected != nil {
		return c.deps.IsProtected(harness, model, setting)
	}
	return false
}

func (c *Coordinator) queueCount() *atomic.Int64 {
	if c.deps.QueueCount != nil {
		return c.deps.QueueCount
	}
	return &c.localQueueCount
}

func (c *Coordinator) queueRunning() *atomic.Bool {
	if c.deps.QueueRunning != nil {
		return c.deps.QueueRunning
	}
	return &c.localQueueRunning
}

func (c *Coordinator) queueVersion() *atomic.Uint64 {
	if c.deps.QueueVersion != nil {
		return c.deps.QueueVersion
	}
	return &c.localQueueVersion
}

// IsResuming tells whether a restart of this worker session is under way.
func (c *Coordinator) IsResuming(sessionID string) bool {
	c.resumesMu.Lock()
	defer c.resumesMu.Unlock()
	return c.resumes[sessionID] > 0
}

func (c *Coordinator) conn(nodeID string) NodeCall {
	if c.deps.NodeConn == nil {
		return nil
	}
	return c.deps.NodeConn(nodeID)
}

func (c *Coordinator) goBackground(fn func(context.Context)) bool {
	return c.deps.GoBackground != nil && c.deps.GoBackground(fn)
}

func (c *Coordinator) dispatch(ctx context.Context, m protocol.Message) {
	if c.deps.Dispatch != nil {
		c.deps.Dispatch(ctx, m)
	}
}

func (c *Coordinator) ghostsCleaned(ctx context.Context) {
	if c.deps.OnWorktreeGhostsCleaned != nil {
		c.deps.OnWorktreeGhostsCleaned(ctx)
	}
}

func (c *Coordinator) skipBriefChecks() bool {
	return c.deps.SkipBriefChecks != nil && c.deps.SkipBriefChecks()
}

func (c *Coordinator) stopped(sessionID string) (bool, error) {
	if c.deps.WorkerStopped != nil {
		return c.deps.WorkerStopped(sessionID)
	}
	return c.store.WorkerStopped(sessionID)
}

func (c *Coordinator) enqueue(ctx context.Context, nodeID string, frame protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
	if c.deps.EnqueueWorker != nil {
		return c.deps.EnqueueWorker(ctx, nodeID, frame)
	}
	return c.EnqueueWorker(ctx, nodeID, frame)
}

func decode[T any](raw []byte) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}
