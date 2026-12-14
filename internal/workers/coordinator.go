package workers

// The coordinator drives the worker decisions the store records: choosing a
// model, previewing the pick, live profile actions, price refreshes and the
// protocol answers that follow a start. The store owns the SQL; the
// coordinator owns the decision and the gateway callbacks.

import (
	"context"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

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
}

// Coordinator drives the worker decisions of one store. It runs no goroutine
// and starts no timer.
type Coordinator struct {
	store *Store
	deps  CoordDeps

	// rotationMu orders the read and the write of the rotation one start
	// makes, so two starts cannot take the same step. It is a leaf lock.
	rotationMu sync.Mutex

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
