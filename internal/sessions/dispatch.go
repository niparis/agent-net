package sessions

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// decode reads one frame into T and ignores fields T does not have. The body
// lives in internal/org.
func decode[T any](raw []byte) (T, error) { return org.Decode[T](raw) }

// decodeOperator reads one operator method's arguments into T and keeps the
// refusal a caller can read, mapped back to this package's own type. The body
// lives in internal/org.
func decodeOperator[T any](raw []byte) (T, error) {
	v, err := org.DecodeOperator[T](raw)
	var rej org.Rejection
	if errors.As(err, &rej) {
		return v, Rejection(rej.Error())
	}
	return v, err
}

// Dispatch serves the session frames that reach past the store. ok is false
// when the frame is not one of them, so the gateway keeps looking.
func (c *Coordinator) Dispatch(ctx context.Context, nodeID, typ string, raw []byte) (any, bool, error) {
	st := c.store
	switch typ {
	case "cto.session.register", "cto.session.restore":
		p, err := decode[struct {
			Owner string `json:"owner"`
		}](raw)
		if err != nil || !c.validToolOwner(nodeID, p.Owner) {
			return nil, true, reject("owner authority required")
		}
		if typ == "cto.session.restore" {
			id, err := st.CTOSessionID()
			if err != nil {
				return nil, true, err
			}
			if id != "" {
				agent, found, err := st.agent(id)
				if err != nil {
					return nil, true, err
				}
				if found && agent.NodeID != nodeID {
					return nil, true, reject("CTO is registered on another machine")
				}
				if found {
					return map[string]string{"session_id": id}, true, nil
				}
			}
		}
		id, err := st.RegisterCTOSession(nodeID)
		return map[string]string{"session_id": id}, true, err

	case protocol.FrameSessionStart, protocol.FrameSessionProposalStart, protocol.FrameSessionProposalClone, protocol.FrameSessionResume, protocol.FrameSessionStop, protocol.FrameSessionGet:
		data, err := c.HandleSessionRelay(ctx, nodeID, typ, raw)
		return data, true, err

	case protocol.FrameSessionTrustFolder:
		data, err := c.HandleFolderTrustRelay(ctx, nodeID, raw)
		return data, true, err

	case protocol.FrameSessionMCPServers:
		data, err := c.HandleFolderMCPRelay(ctx, nodeID, raw)
		return data, true, err

	case protocol.FrameSessionStopProcess:
		data, err := c.HandleProcessStopRelay(ctx, nodeID, raw)
		return data, true, err

	case "cto.presence":
		var p struct {
			SessionID string `json:"session_id"`
			Status    string `json:"status"`
		}
		if json.Unmarshal(raw, &p) != nil || p.SessionID == "" || (p.Status != "idle" && p.Status != "dormant") {
			return nil, true, reject("bad CTO presence")
		}
		// Only the host of the registered CTO can report its runtime state.
		return struct{}{}, true, st.SetCTOPresence(nodeID, p.SessionID, p.Status)

	case "session.agent.status":
		p, err := decode[protocol.SessionAgentReservation](raw)
		if err != nil {
			return nil, true, reject("bad session.agent.status")
		}
		data, err := st.SessionAgentStartStatus(nodeID, p.Owner, p.Ref)
		return data, true, err
	case "session.repo.reserve":
		p, err := decode[protocol.RepoStartReservation](raw)
		if err != nil {
			return nil, true, reject("bad repo start reservation")
		}
		data, err := st.ReserveRepoStart(nodeID, p)
		return data, true, err
	case "session.agent.reserve":
		p, err := decode[protocol.SessionAgentReservation](raw)
		if err != nil {
			return nil, true, reject("bad session.agent.reserve")
		}
		return struct{}{}, true, st.ReserveSessionAgent(nodeID, p)

	case "session.start.failed":
		p, err := decode[protocol.SessionStartFailure](raw)
		if err != nil {
			return nil, true, reject("bad session.start.failed")
		}
		if err := st.RecordSessionStartFailure(nodeID, p); err != nil {
			return nil, true, err
		}
		if m, err := st.SessionStartFailureNotice(p); err != nil {
			c.logLine("error", "where", "session start failure notice", "err", err)
		} else if m.ID != "" {
			c.dispatch(ctx, m)
		}
		c.logLine("session.start_failed", "node", nodeID, "host", c.hostname(nodeID), "owner", p.Owner,
			"start", p.StartID, "project", p.Project, "harness", p.Harness, "error", p.Error)
		return struct{}{}, true, nil

	case protocol.FrameSessionStopped:
		p, err := decode[protocol.SessionRemove](raw)
		if err != nil || p.SessionID == "" {
			return nil, true, reject("bad " + protocol.FrameSessionStopped)
		}
		return nil, true, c.StandDownStopped(ctx, nodeID, p.SessionID)

	case "session.archive":
		p, err := decode[protocol.SessionRemove](raw)
		if err != nil || p.SessionID == "" {
			return nil, true, reject("bad session.archive")
		}
		return nil, true, nil

	case "session.agent.list":
		var p struct {
			Owner string `json:"owner_session"`
		}
		if json.Unmarshal(raw, &p) != nil {
			return nil, true, reject("bad session.agent.list")
		}
		data, err := st.SessionAgentOptions(nodeID, p.Owner)
		return data, true, err

	case "session.agent.set":
		p, err := decodeOperator[protocol.SessionAgentSetRequest](raw)
		if err != nil {
			return nil, true, err
		}
		data, err := st.SetSessionAgent(nodeID, p)
		return data, true, err

	case "session.pin":
		var p struct {
			Owner     string `json:"owner"`
			SessionID string `json:"session_id"`
			Pinned    bool   `json:"pinned"`
		}
		if json.Unmarshal(raw, &p) != nil || !c.validToolOwner(nodeID, p.Owner) {
			return nil, true, reject("owner authority required")
		}
		if p.SessionID == "" {
			return nil, true, reject("session_id is required")
		}
		if err := st.SetSessionPin(p.SessionID, p.Pinned); err != nil {
			return nil, true, err
		}
		return map[string]bool{"ok": true}, true, nil

	case "session.owner_use":
		var p struct {
			Owner     string `json:"owner"`
			SessionID string `json:"session_id"`
			Prompt    bool   `json:"prompt"`
			Text      string `json:"text"`
		}
		if json.Unmarshal(raw, &p) != nil || p.SessionID == "" {
			return nil, true, reject("bad session.owner_use")
		}
		record := st.RecordOwnerUse
		if p.Prompt {
			node, harness, ok, err := st.SessionNodeAndHarness(p.SessionID)
			if err != nil {
				return nil, true, err
			}
			if !ok || node != nodeID || !protocol.HarnessKnown(harness) {
				return nil, true, reject("session does not belong to this node")
			}
			record = st.RecordOwnerPromptUse
		} else if !c.validToolOwner(nodeID, p.Owner) {
			return nil, true, reject("owner authority required")
		}
		if err := record(p.SessionID); err != nil {
			return nil, true, err
		}
		return map[string]bool{"ok": true}, true, nil

	case "sessions.archive", "sessions.archived":
		var p struct {
			protocol.SessionsArchiveRequest
			Owner string `json:"owner"`
		}
		if json.Unmarshal(raw, &p) != nil || !c.validToolOwner(nodeID, p.Owner) {
			return nil, true, reject("owner authority required")
		}
		if typ == "sessions.archived" {
			data, err := st.ArchivedSessions()
			return data, true, err
		}
		data, err := st.ArchiveSessions(p.SessionsArchiveRequest)
		return data, true, err

	case "session.rename":
		p, err := decodeOperator[protocol.SessionRenameRequest](raw)
		if err != nil {
			return nil, true, err
		}
		if p.SessionID == "" {
			return nil, true, reject("bad session.rename")
		}
		res, err := st.RenameSession(p.SessionID, p.Name)
		var bad ErrSessionName
		if errors.As(err, &bad) {
			return nil, true, reject("%s", bad.Reason)
		}
		if err != nil {
			return nil, true, err
		}
		c.logLine("session.renamed", "by", nodeID, "session", p.SessionID, "name", res.Name)
		return res, true, nil

	case protocol.OpRoleNetwork:
		data, err := st.RoleNetwork()
		return data, true, err

	case protocol.FrameSessionWakeRebind:
		var p WakeRebind
		if json.Unmarshal(raw, &p) != nil {
			return nil, true, reject("bad wake rebind")
		}
		return nil, true, c.RebindWake(nodeID, p)

	case protocol.FrameSessionResumeRebind:
		// A restart that resumed the same conversation under a new native ID
		// keeps the session ID, so all its work stays where it is.
		var p protocol.SessionResumeRebind
		if json.Unmarshal(raw, &p) != nil {
			return nil, true, reject("bad resume rebind")
		}
		kept, err := st.RebindResumedSession(nodeID, p.SessionID, p.NativeID)
		if err != nil {
			return nil, true, err
		}
		return map[string]any{"kept": kept}, true, nil

	case protocol.FrameSessionReplace:
		// A new conversation could not keep the session ID, so the old
		// session's work moves to it in one transaction.
		var p protocol.SessionReplace
		if json.Unmarshal(raw, &p) != nil {
			return nil, true, reject("bad session replace")
		}
		moved, err := st.ReplaceSession(nodeID, p.SessionID, p.NewSessionID)
		if err != nil {
			return nil, true, err
		}
		return map[string]any{"moved": moved}, true, nil

	case protocol.FrameSessionOwnerReplace:
		// The owner or the CTO repairs a restart that already orphaned a
		// session. The move uses the old session's own node, so the request
		// may come from any machine.
		var p protocol.SessionOwnerReplace
		if json.Unmarshal(raw, &p) != nil || p.OldSession == "" || p.NewSession == "" {
			return nil, true, reject("bad session owner replace")
		}
		res, err := st.ReplaceSessionForOwner(p.OldSession, p.NewSession, p.Actor)
		if err != nil {
			return nil, true, err
		}
		c.logLine("session.replaced", "by", nodeID, "old", p.OldSession, "new", p.NewSession,
			"actor", p.Actor, "moved", res.Moved)
		return res, true, nil
	}
	return nil, false, nil
}
