package org

import (
	"context"
	"encoding/json"
	"errors"
)

// ErrNodeOffline says the machine has no connection to the gateway.
var ErrNodeOffline = errors.New("machine is offline")

// CoordDeps are what the coordinator reaches in the running gateway. Each reads
// the gateway's live field, so a test hook set after start is still seen. Any of
// them may be nil.
type CoordDeps struct {
	// LogLine is the gateway's log. The store's own log is StoreDeps.Logf.
	LogLine        func(event string, kv ...any)
	ConnectedNodes func() []string
	// WriteNode and CallNode answer ErrNodeOffline for a machine with no
	// connection.
	WriteNode         func(ctx context.Context, nodeID string, frame []byte) error
	CallNode          func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error)
	DispatchStepTasks func(ctx context.Context)
	// Done is closed when the gateway stops.
	Done      func() <-chan struct{}
	StartLoop func(name string) func()
}

// Coordinator serves the org frames and jobs that reach past the store: to the
// connected machines, the log and the gateway's loops.
type Coordinator struct {
	store *Store
	deps  CoordDeps
}

// NewCoordinator returns a coordinator over store.
func NewCoordinator(store *Store, deps CoordDeps) *Coordinator {
	return &Coordinator{store: store, deps: deps}
}

// Close is safe to call under the gateway's lock: the coordinator holds nothing
// to release.
func (c *Coordinator) Close() {}

func (c *Coordinator) logLine(event string, kv ...any) {
	if c.deps.LogLine != nil {
		c.deps.LogLine(event, kv...)
	}
}

func (c *Coordinator) connectedNodes() []string {
	if c.deps.ConnectedNodes == nil {
		return nil
	}
	return c.deps.ConnectedNodes()
}

func (c *Coordinator) writeNode(ctx context.Context, nodeID string, frame []byte) error {
	if c.deps.WriteNode == nil {
		return ErrNodeOffline
	}
	return c.deps.WriteNode(ctx, nodeID, frame)
}

func (c *Coordinator) callNode(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
	if c.deps.CallNode == nil {
		return nil, ErrNodeOffline
	}
	return c.deps.CallNode(ctx, nodeID, typ, params)
}

func (c *Coordinator) dispatchStepTasks(ctx context.Context) {
	if c.deps.DispatchStepTasks != nil {
		c.deps.DispatchStepTasks(ctx)
	}
}

func (c *Coordinator) done() <-chan struct{} {
	if c.deps.Done == nil {
		return nil
	}
	return c.deps.Done()
}

func (c *Coordinator) startLoop(name string) func() {
	if c.deps.StartLoop == nil {
		return func() {}
	}
	return c.deps.StartLoop(name)
}
