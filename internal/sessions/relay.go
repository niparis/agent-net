package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// Owner sessions on another machine (docs/design/start-sessions.md, build plan
// part 8). The gateway never runs anything: it checks the caller, finds the
// machine that holds the project or session, and asks its daemon. The daemon
// checks the owner flag again against this gateway before it acts.

const (
	// SessionRelayWait is how long the gateway waits for the other machine to
	// answer a start, resume, stop or status question.
	SessionRelayWait = 60 * time.Second
)

func IsSessionRelay(typ string) bool {
	switch typ {
	case protocol.FrameSessionStart, protocol.FrameSessionProposalStart, protocol.FrameSessionProposalClone, protocol.FrameSessionResume, protocol.FrameSessionStop, protocol.FrameSessionGet:
		return true
	}
	return false
}

// HandleSessionRelay serves "session.start", "session.resume", "session.stop"
// and "session.get" from the owner's machine.
func (c *Coordinator) HandleSessionRelay(ctx context.Context, nodeID, typ string, raw []byte) (any, error) {
	var relay struct {
		protocol.SessionStartRequest
		Owner         string `json:"owner_session"`
		NodeID        string `json:"node_id,omitempty"`
		SessionID     string `json:"session_id,omitempty"`
		StartID       string `json:"start_id,omitempty"`
		Restart       bool   `json:"restart,omitempty"`
		ResumeOffline bool   `json:"resume_offline,omitempty"`
	}
	if json.Unmarshal(raw, &relay) != nil {
		return nil, reject("bad %s", typ)
	}
	if relay.Owner == "" {
		return nil, reject("a session relay needs the owner session")
	}
	owner, ok, err := c.store.agent(relay.Owner)
	if err != nil {
		return nil, err
	}
	if !ok || owner.NodeID != nodeID || !protocol.IsOwner(owner.Harness) || owner.Worker != nil {
		return nil, reject("only the owner session of this machine may start, resume or stop a session")
	}

	selected := strings.TrimSpace(relay.NodeID)
	if selected != "" {
		if selected, err = c.SessionRelayNode(selected); err != nil {
			return nil, err
		}
	}
	sessionID := strings.TrimSpace(relay.SessionID)
	switch typ {
	case protocol.FrameSessionStart, protocol.FrameSessionProposalStart, protocol.FrameSessionProposalClone:
		if selected == "" {
			if selected, err = c.SessionStartNode(relay.SessionStartRequest); err != nil {
				return nil, err
			}
		}
	case protocol.FrameSessionResume, protocol.FrameSessionStop:
		if sessionID == "" {
			return nil, reject("%s needs session_id", typ)
		}
		a, ok, err := c.store.agent(sessionID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, reject("unknown session %q", sessionID)
		}
		selected = a.NodeID
	case protocol.FrameSessionGet:
		if relay.StartID == "" {
			return nil, reject("session.get needs id")
		}
		if selected == "" {
			return nil, reject("session.get needs the machine that holds the start")
		}
	}
	if selected == "" {
		return nil, reject("cannot tell which machine holds this session")
	}

	host := c.hostname(selected)
	online, sessionAgents := c.nodeOnline(selected)
	if !online {
		return nil, reject("machine %s is offline", org.FirstNonEmpty(host, selected))
	}
	if relay.AgentID != "" && !sessionAgents {
		return nil, reject("target daemon does not support Agent selection; upgrade it before starting this session")
	}
	frame := protocol.SessionOwnerRequest{Owner: relay.Owner, FromNode: nodeID,
		SessionStartRequest: relay.SessionStartRequest, SessionID: sessionID, StartID: relay.StartID, Restart: relay.Restart, ResumeOffline: relay.ResumeOffline}
	frameType := map[string]string{
		protocol.FrameSessionStart:         protocol.FrameSessionOwnerStart,
		protocol.FrameSessionProposalStart: protocol.FrameSessionOwnerProposalStart,
		protocol.FrameSessionProposalClone: protocol.FrameSessionOwnerProposalClone,
		protocol.FrameSessionResume:        protocol.FrameSessionOwnerResume,
		protocol.FrameSessionStop:          protocol.FrameSessionOwnerStop,
		protocol.FrameSessionGet:           protocol.FrameSessionOwnerGet,
	}[typ]
	cctx, cancel := context.WithTimeout(ctx, c.sessionRelayWait())
	defer cancel()
	data, err := c.callNode(cctx, selected, frameType, frame)
	if err != nil {
		where := org.FirstNonEmpty(host, selected)
		switch {
		case errors.Is(err, ErrNodeGone), errors.Is(err, ErrNodeOffline), errors.Is(err, context.DeadlineExceeded):
			return nil, reject("machine %s did not answer the session request: %v", where, err)
		case strings.Contains(err.Error(), "unknown frame type"):
			return nil, reject("machine %s runs an older agent-net: upgrade it there", where)
		}
		return nil, reject("machine %s refused the session: %v", where, err)
	}
	switch typ {
	case protocol.FrameSessionStart, protocol.FrameSessionProposalStart, protocol.FrameSessionProposalClone, protocol.FrameSessionResume:
		var res protocol.StartedSession
		if err := json.Unmarshal(data, &res); err != nil {
			return nil, reject("machine %s answered without a start", org.FirstNonEmpty(host, selected))
		}
		res.NodeID, res.Hostname = selected, org.FirstNonEmpty(host, selected)
		if res.Status == "needs_trust" && res.Path != "" {
			// The owner gets one ask, deduped by machine and folder, instead of
			// an agent granting trust for itself.
			c.raiseTrustAsk(relay.SessionID, selected, res.Hostname, res.Path, res.Project, relay.Owner, res.TrustMCPServers)
		}
		if res.Status == "failed" {
			return res, nil
		}
		c.logLine("session.started", "node", selected, "host", res.Hostname, "owner", relay.Owner,
			"from_node", nodeID, "harness", res.Harness, "project", res.Project)
		c.store.event("session.started", selected, res.SessionID, "", strings.TrimPrefix(c.store.formatPairs(
			"owner", relay.Owner, "from_node", nodeID, "harness", res.Harness, "project", res.Project), " "))
		return res, nil
	case protocol.FrameSessionStop:
		var res protocol.SessionStopResult
		if err := json.Unmarshal(data, &res); err != nil {
			return nil, reject("machine %s answered without a stop", org.FirstNonEmpty(host, selected))
		}
		c.logLine("session.stopped", "node", selected, "host", org.FirstNonEmpty(host, selected),
			"owner", relay.Owner, "from_node", nodeID, "session", sessionID)
		c.store.event("session.stopped", selected, sessionID, "", strings.TrimPrefix(c.store.formatPairs(
			"owner", relay.Owner, "from_node", nodeID), " "))
		return res, nil
	case protocol.FrameSessionGet:
		var res protocol.StartedSession
		if err := json.Unmarshal(data, &res); err != nil {
			return nil, reject("machine %s answered without a start", org.FirstNonEmpty(host, selected))
		}
		res.NodeID, res.Hostname = selected, org.FirstNonEmpty(host, selected)
		return res, nil
	}
	return nil, reject("unknown session relay %q", typ)
}

// SessionRelayNode accepts a node ID or a host name for a machine.
func (c *Coordinator) SessionRelayNode(machine string) (string, error) {
	nodes, err := c.nodes()
	if err != nil {
		return "", err
	}
	for _, n := range nodes {
		if n.NodeID == machine || strings.EqualFold(n.Hostname, machine) {
			return n.NodeID, nil
		}
	}
	return "", reject("no machine named %q", machine)
}

// SessionStartNode finds the one machine that holds a project.
func (c *Coordinator) SessionStartNode(p protocol.SessionStartRequest) (string, error) {
	name := strings.TrimSpace(p.Project)
	if name == "" {
		return "", reject("session_start needs project")
	}
	projects, err := c.projects("")
	if err != nil {
		return "", err
	}
	nodes := map[string]bool{}
	for _, v := range projects {
		hit := false
		if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "~") {
			hit = v.Path == name
			for _, w := range v.Worktrees {
				hit = hit || w == name
			}
		} else {
			hit = strings.EqualFold(v.Name, name)
		}
		if hit {
			nodes[v.NodeID] = true
		}
	}
	switch len(nodes) {
	case 0:
		return "", reject("no project named %q is known on any machine", name)
	case 1:
		for node := range nodes {
			return node, nil
		}
	}
	return "", reject("project %q is on more than one machine: name the machine", name)
}

func ParseReleaseVersion(v string) ([3]int, bool) {
	var out [3]int
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// folderRelayTarget runs the checks both folder relays share: the caller is
// the owner session of its machine, and the machine that holds the folder is
// online and new enough to serve relays. what names the action in refusals.
func (c *Coordinator) folderRelayTarget(nodeID, ownerID, node, what string) (target string, selected, host string, err error) {
	if ownerID == "" {
		return "", "", "", reject("a session relay needs the owner session")
	}
	owner, ok, err := c.store.agent(ownerID)
	if err != nil {
		return "", "", "", err
	}
	if !ok || owner.NodeID != nodeID || !protocol.IsOwner(owner.Harness) || owner.Worker != nil {
		return "", "", "", reject("only the owner session of this machine may %s", what)
	}
	selected = strings.TrimSpace(node)
	if selected == "" {
		return "", "", "", reject("%s needs the machine that holds the folder", what)
	}
	if selected, err = c.SessionRelayNode(selected); err != nil {
		return "", "", "", err
	}
	host = c.hostname(selected)
	if online, _ := c.nodeOnline(selected); !online {
		return "", "", "", reject("machine %s is offline", org.FirstNonEmpty(host, selected))
	}
	return selected, selected, host, nil
}

// folderRelayCall asks the machine that holds the folder and turns its failures
// into refusals the owner can read. An older machine does not know the frame.
func (c *Coordinator) folderRelayCall(ctx context.Context, target, frameType string, frame any, host, nodeID, what string) (json.RawMessage, error) {
	cctx, cancel := context.WithTimeout(ctx, c.sessionRelayWait())
	defer cancel()
	data, err := c.callNode(cctx, target, frameType, frame)
	if err != nil {
		where := org.FirstNonEmpty(host, nodeID)
		switch {
		case errors.Is(err, ErrNodeGone), errors.Is(err, ErrNodeOffline), errors.Is(err, context.DeadlineExceeded):
			return nil, reject("machine %s did not answer the %s: %v", where, what, err)
		case strings.Contains(err.Error(), "unknown frame type"):
			return nil, reject("machine %s runs an older agent-net: upgrade it there", where)
		}
		return nil, reject("machine %s refused the %s: %v", where, what, err)
	}
	return data, nil
}

// HandleFolderTrustRelay serves "session.trust_folder": the owner's request to
// trust a folder for Claude Code on another machine. Like a session start, the
// gateway checks that the caller is the owner session of its machine and asks
// the machine that holds the folder, which checks the owner flag again.
func (c *Coordinator) HandleFolderTrustRelay(ctx context.Context, nodeID string, raw []byte) (any, error) {
	var relay protocol.SessionFolderTrustRelay
	if json.Unmarshal(raw, &relay) != nil {
		return nil, reject("bad %s", protocol.FrameSessionTrustFolder)
	}
	target, selected, host, err := c.folderRelayTarget(nodeID, relay.Owner, relay.NodeID, "trust a folder")
	if err != nil {
		return nil, err
	}
	frame := protocol.SessionOwnerFolderTrust{Owner: relay.Owner, FromNode: nodeID, FolderTrustRequest: relay.FolderTrustRequest}
	frame.NodeID = selected
	data, err := c.folderRelayCall(ctx, target, protocol.FrameSessionOwnerTrustFolder, frame, host, selected, "folder trust")
	if err != nil {
		return nil, err
	}
	var res protocol.FolderTrustResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, reject("machine %s answered without a result", org.FirstNonEmpty(host, selected))
	}
	res.NodeID, res.Hostname = selected, org.FirstNonEmpty(host, selected)
	c.logLine("session.folder_trust", "node", selected, "host", res.Hostname, "owner", relay.Owner, "from_node", nodeID, "remove", relay.Remove)
	c.store.event("session.folder_trust", selected, "", "", strings.TrimPrefix(c.store.formatPairs("owner", relay.Owner, "from_node", nodeID), " "))
	return res, nil
}

// HandleFolderMCPRelay serves "session.mcp_servers": the owner's choice for the
// .mcp.json servers of a folder on another machine. It has its own frames, so a
// gateway or machine that does not know them refuses and never runs a plain
// folder trust instead.
func (c *Coordinator) HandleFolderMCPRelay(ctx context.Context, nodeID string, raw []byte) (any, error) {
	var relay protocol.SessionFolderMCPRelay
	if json.Unmarshal(raw, &relay) != nil {
		return nil, reject("bad %s", protocol.FrameSessionMCPServers)
	}
	target, selected, host, err := c.folderRelayTarget(nodeID, relay.Owner, relay.NodeID, "choose MCP servers")
	if err != nil {
		return nil, err
	}
	frame := protocol.SessionOwnerFolderMCP{Owner: relay.Owner, FromNode: nodeID, FolderMCPRequest: relay.FolderMCPRequest}
	frame.NodeID = selected
	data, err := c.folderRelayCall(ctx, target, protocol.FrameSessionOwnerMCPServers, frame, host, selected, "MCP server choice")
	if err != nil {
		return nil, err
	}
	var res protocol.FolderMCPResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, reject("machine %s answered without a result", org.FirstNonEmpty(host, selected))
	}
	res.NodeID, res.Hostname = selected, org.FirstNonEmpty(host, selected)
	c.logLine("session.folder_mcp", "node", selected, "host", res.Hostname, "owner", relay.Owner, "from_node", nodeID, "choice", res.Choice, "undo", relay.Undo != nil)
	c.store.event("session.folder_mcp", selected, "", "", strings.TrimPrefix(c.store.formatPairs("owner", relay.Owner, "from_node", nodeID, "choice", res.Choice), " "))
	return res, nil
}
