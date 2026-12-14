package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// ErrNodeOffline says the machine has no connection to the gateway.
var ErrNodeOffline = errors.New("machine is offline")

// ErrNodeGone says the connection to the machine dropped while a call waited.
var ErrNodeGone = errors.New("node is not connected")

// CoordDeps are what the coordinator reaches in the running gateway. Each reads
// the gateway's live field, so a test hook set after start is still seen. Any of
// them may be nil.
type CoordDeps struct {
	LogLine func(event string, kv ...any)

	// NodeOnline reports whether nodeID is connected and supports session Agent
	// selection.
	NodeOnline func(nodeID string) (online, sessionAgents bool)
	// CallNode sends a request frame to nodeID. It answers ErrNodeOffline when
	// the machine is not connected and ErrNodeGone when the connection drops
	// while the call waits.
	CallNode func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error)

	Hostname func(nodeID string) string
	Nodes    func() ([]protocol.NodeView, error)
	Projects func(name string) ([]protocol.ProjectView, error)

	ValidToolOwner func(nodeID, owner string) bool
	Dispatch       func(ctx context.Context, m protocol.Message) bool
	RaiseTrustAsk  func(session, nodeID, hostname, path, project, requester string, servers []string)

	AgentAutonomy      func(a protocol.AgentView) (string, error)
	AgentWakeOnMessage func(a protocol.AgentView) bool
	StepMessageCurrent func(msgID string) (bool, error)
	IsWorkerResuming   func(sessionID string) bool
	ResumeIsQueued     func(sessionID string) (bool, error)
	WaitingNotice      func(m protocol.Message, reason string) (protocol.Message, bool, error)

	// WakeOnlineWait and SessionRelayWait are read live: a test that sets its
	// own clock after the coordinator exists is still seen.
	WakeOnlineWait   func() time.Duration
	SessionRelayWait func() time.Duration
}

// Coordinator serves the session frames and jobs that reach past the store: to
// the connected machines, the log and the gateway's loops.
type Coordinator struct {
	store      *Store
	deps       CoordDeps
	wakeMu     sync.Mutex
	wakeClaims map[string]wakeClaim
	closeOnce  sync.Once
	done       chan struct{}
}

// NewCoordinator returns a coordinator over store.
func NewCoordinator(store *Store, deps CoordDeps) *Coordinator {
	return &Coordinator{store: store, deps: deps, done: make(chan struct{})}
}

// Close is safe to call under the gateway's lock and more than once. It holds
// no mutex: a wake that waits for online sees the closed channel and leaves.
func (c *Coordinator) Close() {
	c.closeOnce.Do(func() { close(c.done) })
}

func (c *Coordinator) logLine(event string, kv ...any) {
	if c.deps.LogLine != nil {
		c.deps.LogLine(event, kv...)
	}
}

func (c *Coordinator) nodeOnline(nodeID string) (online, sessionAgents bool) {
	if c.deps.NodeOnline == nil {
		return false, false
	}
	return c.deps.NodeOnline(nodeID)
}

func (c *Coordinator) callNode(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
	if c.deps.CallNode == nil {
		return nil, ErrNodeOffline
	}
	return c.deps.CallNode(ctx, nodeID, typ, params)
}

func (c *Coordinator) hostname(nodeID string) string {
	if c.deps.Hostname == nil {
		return ""
	}
	return c.deps.Hostname(nodeID)
}

func (c *Coordinator) nodes() ([]protocol.NodeView, error) {
	if c.deps.Nodes == nil {
		return nil, nil
	}
	return c.deps.Nodes()
}

func (c *Coordinator) projects(name string) ([]protocol.ProjectView, error) {
	if c.deps.Projects == nil {
		return nil, nil
	}
	return c.deps.Projects(name)
}

func (c *Coordinator) validToolOwner(nodeID, owner string) bool {
	if c.deps.ValidToolOwner == nil {
		return false
	}
	return c.deps.ValidToolOwner(nodeID, owner)
}

func (c *Coordinator) dispatch(ctx context.Context, m protocol.Message) bool {
	if c.deps.Dispatch == nil {
		return false
	}
	return c.deps.Dispatch(ctx, m)
}

func (c *Coordinator) raiseTrustAsk(session, nodeID, hostname, path, project, requester string, servers []string) {
	if c.deps.RaiseTrustAsk != nil {
		c.deps.RaiseTrustAsk(session, nodeID, hostname, path, project, requester, servers)
	}
}

func (c *Coordinator) agentAutonomy(a protocol.AgentView) (string, error) {
	if c.deps.AgentAutonomy == nil {
		return "", nil
	}
	return c.deps.AgentAutonomy(a)
}

func (c *Coordinator) agentWakeOnMessage(a protocol.AgentView) bool {
	if c.deps.AgentWakeOnMessage == nil {
		return false
	}
	return c.deps.AgentWakeOnMessage(a)
}

func (c *Coordinator) stepMessageCurrent(id string) (bool, error) {
	if c.deps.StepMessageCurrent == nil {
		return false, nil
	}
	return c.deps.StepMessageCurrent(id)
}

func (c *Coordinator) isWorkerResuming(sessionID string) bool {
	if c.deps.IsWorkerResuming == nil {
		return false
	}
	return c.deps.IsWorkerResuming(sessionID)
}

func (c *Coordinator) resumeIsQueued(sessionID string) (bool, error) {
	if c.deps.ResumeIsQueued == nil {
		return false, nil
	}
	return c.deps.ResumeIsQueued(sessionID)
}

func (c *Coordinator) waitingNotice(m protocol.Message, reason string) (protocol.Message, bool, error) {
	if c.deps.WaitingNotice == nil {
		return protocol.Message{}, false, nil
	}
	return c.deps.WaitingNotice(m, reason)
}

func (c *Coordinator) wakeOnlineWait() time.Duration {
	if c.deps.WakeOnlineWait == nil {
		return 0
	}
	return c.deps.WakeOnlineWait()
}

func (c *Coordinator) sessionRelayWait() time.Duration {
	if c.deps.SessionRelayWait != nil {
		if wait := c.deps.SessionRelayWait(); wait > 0 {
			return wait
		}
	}
	return SessionRelayWait
}

// SeedWakeClaims carries the wake claims a caller set up before the
// coordinator existed. The gateway's own store does not need it; a test that
// builds a gateway literal with a claim does.
func (c *Coordinator) SeedWakeClaims(claims map[string]WakeClaim) {
	if len(claims) == 0 {
		return
	}
	c.wakeMu.Lock()
	if c.wakeClaims == nil {
		c.wakeClaims = make(map[string]wakeClaim, len(claims))
	}
	for id, claim := range claims {
		c.wakeClaims[id] = wakeClaim{token: claim.Token, node: claim.Node, native: claim.Native}
	}
	c.wakeMu.Unlock()
}
