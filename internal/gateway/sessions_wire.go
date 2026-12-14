package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sessions"
)

// The session lifecycle store lives in internal/sessions. This file holds the
// gateway's forwarders and the callbacks the store calls back into, so every
// gateway caller and test keeps its name.

// ErrSessionName is a session name the owner may not use.
type ErrSessionName = sessions.ErrSessionName

const (
	maxReplaceChain          = sessions.MaxReplaceChain
	undeliveredStates        = sessions.UndeliveredStates
	piChildSQL               = sessions.PiChildSQL
	sessionKeepalive         = sessions.SessionKeepalive
	sessionWaitsForOthersSQL = sessions.SessionWaitsForOthersSQL
	staleStallMarkWhere      = sessions.StaleStallMarkWhere
	sessionAgentStartTimeout = sessions.SessionAgentStartTimeout
)

// stallCandidate is the stall check's row as gateway code reads it. The store
// exports its own type; this keeps the field names the tests use.
type stallCandidate struct {
	id, harness, status, worker, waiting, repo, task string
	online                                           int
	active, pending                                  int64
	stalledSince, askedFor, askedAt                  int64
	waitsForOthers                                   bool
}

// toSessionsErr maps a gateway refusal to the session store's own refusal
// type, so code that checks a type inside the store still sees one. Every
// other error, protocol.RetryableError included, keeps its type.
func toSessionsErr(err error) error {
	if err == nil {
		return nil
	}
	var retry protocol.RetryableError
	if errors.As(err, &retry) {
		if inner := toSessionsErr(retry.Err); inner != retry.Err {
			return protocol.RetryableError{Err: inner}
		}
		return err
	}
	var rej Rejection
	if errors.As(err, &rej) {
		return sessions.Rejection(rej.Error())
	}
	return err
}

// wrapSessionsErr maps a store refusal back to the gateway's Rejection. Every
// other error, protocol.RetryableError included, keeps its type.
func wrapSessionsErr(err error) error {
	if err == nil {
		return nil
	}
	var retry protocol.RetryableError
	if errors.As(err, &retry) {
		if inner := wrapSessionsErr(retry.Err); inner != retry.Err {
			return protocol.RetryableError{Err: inner}
		}
		return err
	}
	var rej sessions.Rejection
	if errors.As(err, &rej) {
		return Rejection(rej.Error())
	}
	return err
}

// sessions returns the store, made once with callbacks that read the gateway's
// live fields, so a test hook set after start is still seen.
func (s *Store) sessions() *sessions.Store {
	s.sessionsOnce.Do(func() {
		s.sessionsStore = sessions.NewStore(s.db, sessions.StoreDeps{
			Now: func() time.Time { return s.now() },
			Logf: func(event string, kv ...any) {
				if s.logf != nil {
					s.logf(event, kv...)
				}
			},
			Event:           s.Event,
			BumpStateTopics: s.bumpStateTopics,
			KeepLeadTx: func(q sessions.AskDB, agent string) error {
				return toSessionsErr(s.keepLeadTx(q, agent))
			},
			KeepLeadOfSessionTx: func(q sessions.AskDB, session string) error {
				return toSessionsErr(s.keepLeadOfSessionTx(q, session))
			},
			AgentLeadsAnythingQ: func(q sessions.Queryer, agent string) (bool, error) {
				return agentLeadsAnythingQ(q, agent)
			},
			AssignDefaultSessionAgentsQ: func(q sessions.AskDB, where string, args ...any) error {
				return toSessionsErr(s.assignDefaultSessionAgentsQ(q, where, args...))
			},
			Agent: func(id string) (protocol.AgentView, bool, error) {
				a, ok, err := s.Agent(id)
				return a, ok, toSessionsErr(err)
			},
			QueryAgentsTx: func(q sessions.Queryer, where string, args ...any) ([]protocol.AgentView, error) {
				rows, err := q.Query(agentSelect+` WHERE `+where+` ORDER BY s.id`, args...)
				if err != nil {
					return nil, err
				}
				defer rows.Close()
				var out []protocol.AgentView
				for rows.Next() {
					a, err := scanAgent(rows)
					if err != nil {
						return nil, err
					}
					out = append(out, a)
				}
				return out, rows.Err()
			},
			QueryMessages: func(suffix string, args ...any) ([]protocol.Message, error) {
				rows, err := s.db.Query(msgSelect+" "+suffix, args...)
				if err != nil {
					return nil, err
				}
				defer rows.Close()
				var out []protocol.Message
				for rows.Next() {
					m, err := scanMessage(rows)
					if err != nil {
						return nil, err
					}
					out = append(out, m)
				}
				return out, rows.Err()
			},
			SessionDisplayName: s.sessionDisplayName,
			EventTx: func(q sessions.Execer, kind, nodeID, sessionID, messageID, detail string) {
				s.event(q, kind, nodeID, sessionID, messageID, detail)
			},
			UpsertSessionTx: func(q sessions.AskDB, nodeID string, in protocol.SessionInfo, cto ...bool) (string, bool, error) {
				id, created, err := s.upsertSession(q, nodeID, in, cto...)
				return id, created, toSessionsErr(err)
			},
			LogNewSession: func(id, node string, in protocol.SessionInfo) {
				s.logNewSessions([]newSession{{id, node, in}})
			},
			CopyAgentNotesTx: func(q sessions.AskDB, from, to string, now time.Time) ([]string, []string, error) {
				copied, kept, err := copyAgentNotesQ(q, from, to, now)
				return copied, kept, toSessionsErr(err)
			},
			ChooseSessionName: func(q sessions.Queryer, nodeID, sessionID, current string, replaced bool, in protocol.SessionInfo) (string, error) {
				return chooseSessionName(q, nodeID, sessionID, current, replaced, in)
			},
			RetireObsoleteNotices: s.retireObsoleteNotices,
			SettingsSnapshot:      s.SettingsSnapshot,
			ParseCheckAnswer:      parseCheckAnswer,
			SessionLabelTx: func(q sessions.RowQueryer, id string) string {
				return sessionLabel(q, id)
			},
			SendToLeadOrCTOTx: func(q sessions.AskDB, project, excludeSession, ref, body string) (protocol.Message, bool, error) {
				m, ok, err := s.sendToLeadOrCTO(q, project, excludeSession, ref, body)
				return m, ok, toSessionsErr(err)
			},
			FormatPairs: pairs,
			StoreAutomaticMessage: func(p protocol.MsgSend) (protocol.Message, bool, error) {
				m, ok, err := s.storeAutomaticMessage(p)
				return m, ok, toSessionsErr(err)
			},
			GraphRefGateSQL: graphRefGateSQL,
			SessionRepoSQL:  sessionRepoSQL,
		})
	})
	return s.sessionsStore
}

// Package forwarders.

func validSessionID(id string) bool { return sessions.ValidSessionID(id) }

func busyInitialActivity(status string, now int64) int64 {
	return sessions.BusyInitialActivity(status, now)
}

func checkActiveSessionIdentity(q queryer, session string) error {
	return wrapSessionsErr(sessions.CheckActiveSessionIdentity(q, session))
}

func sessionAgentOwner(q queryer, node, owner string) error {
	return wrapSessionsErr(sessions.SessionAgentOwner(q, node, owner))
}

func ctoSessionQ(q askDB) (string, error) {
	id, err := sessions.CTOSessionQ(q)
	return id, wrapSessionsErr(err)
}

func liveSession(q queryer, id string) (live string, ok bool, err error) {
	live, ok, err = sessions.LiveSession(q, id)
	return live, ok, wrapSessionsErr(err)
}

func botDeliveryNote(name string) string { return sessions.BotDeliveryNote(name) }

func stallCandidates(q sessions.Queryer) ([]stallCandidate, error) {
	found, err := sessions.StallCandidates(q)
	if err != nil {
		return nil, wrapSessionsErr(err)
	}
	out := make([]stallCandidate, len(found))
	for i, c := range found {
		out[i] = stallCandidate{id: c.ID, harness: c.Harness, status: c.Status, worker: c.Worker, waiting: c.Waiting,
			repo: c.Repo, task: c.Task, online: c.Online, active: c.Active, pending: c.Pending,
			stalledSince: c.StalledSince, askedFor: c.AskedFor, askedAt: c.AskedAt, waitsForOthers: c.WaitsForOthers}
	}
	return out, nil
}

// Exported *Store forwarders.

func (s *Store) RebindResumedSession(nodeID, sessionID, nativeID string) (bool, error) {
	moved, err := s.sessions().RebindResumedSession(nodeID, sessionID, nativeID)
	return moved, wrapSessionsErr(err)
}

func (s *Store) ReplaceSession(nodeID, sessionID, newSessionID string) (bool, error) {
	moved, err := s.sessions().ReplaceSession(nodeID, sessionID, newSessionID)
	return moved, wrapSessionsErr(err)
}

func (s *Store) ReplaceSessionForOwner(oldSessionID, newSessionID, actor string) (protocol.SessionReplaceResult, error) {
	res, err := s.sessions().ReplaceSessionForOwner(oldSessionID, newSessionID, actor)
	return res, wrapSessionsErr(err)
}

func (s *Store) ReserveSessionAgent(node string, p protocol.SessionAgentReservation) error {
	return wrapSessionsErr(s.sessions().ReserveSessionAgent(node, p))
}

func (s *Store) SessionAgentPending(id string) (bool, error) {
	pending, err := s.sessions().SessionAgentPending(id)
	return pending, wrapSessionsErr(err)
}

func (s *Store) ExpireSessionAgentStarts() ([]string, error) {
	nodes, err := s.sessions().ExpireSessionAgentStarts()
	return nodes, wrapSessionsErr(err)
}

func (s *Store) SessionAgentStartStatus(node, owner, ref string) (protocol.StartedSession, error) {
	st, err := s.sessions().SessionAgentStartStatus(node, owner, ref)
	return st, wrapSessionsErr(err)
}

func (s *Store) ArchivedSessions() (protocol.SessionsArchiveResult, error) {
	res, err := s.sessions().ArchivedSessions()
	return res, wrapSessionsErr(err)
}

func (s *Store) ArchiveSessions(q protocol.SessionsArchiveRequest) (protocol.SessionsArchiveResult, error) {
	res, err := s.sessions().ArchiveSessions(q)
	return res, wrapSessionsErr(err)
}

func (s *Store) UpsertSessionReport(nodeID string, in protocol.SessionInfo) (id string, relevant bool, err error) {
	id, relevant, err = s.sessions().UpsertSessionReport(nodeID, in)
	return id, relevant, wrapSessionsErr(err)
}

func (s *Store) ReserveRepoStart(node string, p protocol.RepoStartReservation) (protocol.RepoStartResult, error) {
	res, err := s.sessions().ReserveRepoStart(node, p)
	return res, wrapSessionsErr(err)
}

func (s *Store) RenameSession(sessionID, name string, validate ...bool) (protocol.SessionRenameResult, error) {
	res, err := s.sessions().RenameSession(sessionID, name, validate...)
	return res, wrapSessionsErr(err)
}

func (s *Store) CTOSessionID() (string, error) {
	id, err := s.sessions().CTOSessionID()
	return id, wrapSessionsErr(err)
}

func (s *Store) RegisterCTOSession(node string) (string, error) {
	id, err := s.sessions().RegisterCTOSession(node)
	return id, wrapSessionsErr(err)
}

func (s *Store) RoleNetwork() (protocol.RoleNetwork, error) {
	out, err := s.sessions().RoleNetwork()
	return out, wrapSessionsErr(err)
}

func (s *Store) RecordSessionStartFailure(node string, p protocol.SessionStartFailure) error {
	return wrapSessionsErr(s.sessions().RecordSessionStartFailure(node, p))
}

// Unexported *Store forwarders.

func (s *Store) replaceSession(nodeID, sessionID, newSessionID string, allowBusy bool) (moved bool, why string, err error) {
	moved, why, err = s.sessions().ReplaceSessionForRestart(nodeID, sessionID, newSessionID, allowBusy)
	return moved, why, wrapSessionsErr(err)
}

func (s *Store) heldSQL(alias string) (string, []any) { return s.sessions().HeldSQL(alias) }

func (s *Store) applyStartedAgent(q askDB, node string, in protocol.SessionInfo, id string, known bool) error {
	return wrapSessionsErr(s.sessions().ApplyStartedAgent(q, node, in, id, known))
}

func (s *Store) updateFailedAgentSession(q askDB, node, harness, native, id string) error {
	return wrapSessionsErr(s.sessions().UpdateFailedAgentSession(q, node, harness, native, id))
}

func (s *Store) releaseRepoHold(node, harness, native, repo string) bool {
	return s.sessions().ReleaseRepoHold(node, harness, native, repo)
}

func (s *Store) requireMachineOwner(node, owner, refusal string) error {
	return wrapSessionsErr(s.sessions().RequireMachineOwner(node, owner, refusal))
}

func (s *Store) checkSessionStalls() error {
	return wrapSessionsErr(s.sessions().CheckSessionStalls())
}

func (s *Store) sessionAgentOptions(node, owner string) (protocol.SessionAgentOptions, error) {
	out, err := s.sessions().SessionAgentOptions(node, owner)
	return out, wrapSessionsErr(err)
}

func (s *Store) setSessionAgent(node string, p protocol.SessionAgentSetRequest) (protocol.SessionAgentSetResult, error) {
	res, err := s.sessions().SetSessionAgent(node, p)
	return res, wrapSessionsErr(err)
}

func (s *Store) redirectReplaced(m protocol.Message) (protocol.Message, bool, error) {
	m, moved, err := s.sessions().RedirectReplaced(m)
	return m, moved, wrapSessionsErr(err)
}

func (s *Store) sessionStartFailureNotice(p protocol.SessionStartFailure) (protocol.Message, error) {
	m, err := s.sessions().SessionStartFailureNotice(p)
	return m, wrapSessionsErr(err)
}

func (s *Store) touchBot(app App) (string, error) {
	id, err := s.sessions().TouchBot(app.ID)
	return id, wrapSessionsErr(err)
}

func (s *Store) botOnline(a *protocol.AgentView) { s.sessions().BotOnline(a) }

// The session coordinator reaches the gateway's live connections, loops and
// logs. This file keeps its one coordinator on the gateway and forwards the
// names gateway code and the package's tests already use.

type wakeClaim struct{ token, node, native string }

type wakeRebind = sessions.WakeRebind

const (
	wakeBackoff         = sessions.WakeBackoff
	wakeTimeout         = sessions.WakeTimeout
	onlineWait          = sessions.OnlineWait
	wakeFailedKeyPrefix = sessions.WakeFailedKeyPrefix
	sessionRelayWait    = sessions.SessionRelayWait
	ownerUseSetSQL      = sessions.OwnerUseSetSQL
	autoArchiveAfter    = sessions.AutoArchiveAfter
	stoodDownStopped    = sessions.StoodDownStopped
	stoodDownMerger     = sessions.StoodDownMerger
	stoodDownLead       = sessions.StoodDownLead
)

// sessions returns the coordinator, made once with callbacks that read the
// gateway's live fields, so a test hook set after start is still seen.
func (g *Gateway) sessions() *sessions.Coordinator {
	g.sessionsOnce.Do(func() {
		g.sessionsCoord.Store(sessions.NewCoordinator(g.store.sessions(), sessions.CoordDeps{
			LogLine: g.logLine,
			NodeOnline: func(nodeID string) (online, sessionAgents bool) {
				nc := g.conn(nodeID)
				if nc == nil {
					return false, false
				}
				return true, nc.sessionAgents.Load()
			},
			CallNode: func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
				nc := g.conn(nodeID)
				if nc == nil {
					return nil, sessions.ErrNodeOffline
				}
				data, err := nc.call(ctx, typ, params)
				if errors.Is(err, errNodeGone) {
					return nil, sessions.ErrNodeGone
				}
				return data, err
			},
			Hostname:           g.store.hostname,
			Nodes:              g.store.Nodes,
			Projects:           g.store.Projects,
			ValidToolOwner:     g.org().ValidToolOwner,
			Dispatch:           g.dispatch,
			RaiseTrustAsk:      g.raiseTrustAsk,
			AgentAutonomy:      g.store.agentAutonomy,
			AgentWakeOnMessage: g.store.agentWakeOnMessage,
			StepMessageCurrent: g.store.stepMessageCurrent,
			IsWorkerResuming:   g.isWorkerResuming,
			ResumeIsQueued:     g.resumeIsQueued,
			WaitingNotice:      g.store.WaitingNotice,
			WakeOnlineWait:     func() time.Duration { return g.wakeOnlineWait },
			SessionRelayWait:   func() time.Duration { return sessionRelayWait },
		}))
		// Drain the claims a test literal set before the coordinator existed,
		// so Dispatch sees them as well as rebindWake.
		if len(g.wakeClaims) > 0 {
			claims := make(map[string]sessions.WakeClaim, len(g.wakeClaims))
			for id, claim := range g.wakeClaims {
				claims[id] = sessions.WakeClaim{Token: claim.token, Node: claim.node, Native: claim.native}
			}
			g.sessionsCoord.Load().SeedWakeClaims(claims)
			g.wakeClaims = nil
		}
	})
	return g.sessionsCoord.Load()
}

func (g *Gateway) handleSessions(ctx context.Context, nc *nodeConn, typ string, raw []byte) (any, bool, error) {
	data, ok, err := g.sessions().Dispatch(ctx, nc.id, typ, raw)
	return data, ok, wrapSessionsErr(err)
}

// Package forwarders.

func wakeHarness(h string) bool { return sessions.WakeHarness(h) }

func stepWakeHarness(h string) bool { return sessions.StepWakeHarness(h) }

func isStepMessage(m protocol.Message) bool { return sessions.IsStepMessage(m) }

func isLoopMessage(m protocol.Message) bool { return sessions.IsLoopMessage(m) }

func isSessionRelay(typ string) bool { return sessions.IsSessionRelay(typ) }

func standDownTx(q execer, session, why, successor string) error {
	return sessions.StandDownTx(q, session, why, successor)
}

func clearStoodDownTx(q execer, session string) error {
	return sessions.ClearStoodDownTx(q, session)
}

func clearStoppedTx(q execer, m protocol.Message, fromOwnerOrCTO bool) error {
	return sessions.ClearStoppedTx(q, m, fromOwnerOrCTO)
}

func decayOwnerUses(count int, used, now int64) int {
	return sessions.DecayOwnerUses(count, used, now)
}

func tempSessionFolder(folder string) bool { return sessions.TempSessionFolder(folder) }

func parseReleaseVersion(v string) ([3]int, bool) {
	return sessions.ParseReleaseVersion(v)
}

// Store forwarders.

func (s *Store) claimWake(session string) (bool, error) {
	return s.sessions().ClaimWake(session)
}

func (s *Store) roleSession(id string) bool { return s.sessions().RoleSession(id) }

func (s *Store) failWake(session, attempt, reason string) ([]protocol.Message, error) {
	notices, err := s.sessions().FailWake(session, attempt, reason)
	return notices, wrapSessionsErr(err)
}

func (s *Store) wakeFailure(session string) (string, bool) {
	return s.sessions().WakeFailure(session)
}

func (s *Store) clearWakeFailure(session string) error {
	return wrapSessionsErr(s.sessions().ClearWakeFailure(session))
}

func (s *Store) MarkSessionStopped(nodeID, session string) error {
	return wrapSessionsErr(s.sessions().MarkSessionStopped(nodeID, session))
}

func (s *Store) WakeBlocked(session string) bool { return s.sessions().WakeBlocked(session) }

func (s *Store) stoodDownTarget(session string) (target, note string, err error) {
	target, note, err = s.sessions().StoodDownTarget(session)
	return target, note, wrapSessionsErr(err)
}

func (s *Store) redirectReceipt(m protocol.Message) (string, error) {
	note, err := s.sessions().RedirectReceipt(m)
	return note, wrapSessionsErr(err)
}

func (s *Store) redirectStoodDown(m protocol.Message) (protocol.Message, bool, error) {
	m, moved, err := s.sessions().RedirectStoodDown(m)
	return m, moved, wrapSessionsErr(err)
}

func (s *Store) redirectNoteOf(id string) (string, error) {
	note, err := s.sessions().RedirectNoteOf(id)
	return note, wrapSessionsErr(err)
}

func (s *Store) pendingFor(session string) ([]protocol.Message, error) {
	out, err := s.sessions().PendingFor(session)
	return out, wrapSessionsErr(err)
}

func (s *Store) RecordOwnerUse(id string) error {
	return wrapSessionsErr(s.sessions().RecordOwnerUse(id))
}

func (s *Store) sessionNodeAndHarness(id string) (node, harness string, ok bool, err error) {
	return s.sessions().SessionNodeAndHarness(id)
}

func (s *Store) RecordOwnerPromptUse(id string) error {
	return wrapSessionsErr(s.sessions().RecordOwnerPromptUse(id))
}

func (s *Store) SetSessionPin(id string, pinned bool) error {
	return wrapSessionsErr(s.sessions().SetSessionPin(id, pinned))
}

func (s *Store) AutoArchiveSessions() ([]string, error) {
	ids, err := s.sessions().AutoArchiveSessions()
	return ids, wrapSessionsErr(err)
}

// Gateway forwarders.

func (g *Gateway) autonomyWake(a protocol.AgentView) bool { return g.sessions().AutonomyWake(a) }

func (g *Gateway) wakeOnMessage(a protocol.AgentView) bool { return g.sessions().WakeOnMessage(a) }

func (g *Gateway) wakeReceiptNote(m protocol.Message, route string, started bool) string {
	return g.sessions().WakeReceiptNote(m, route, started)
}

func (g *Gateway) wakeForMessage(ctx context.Context, a protocol.AgentView, m protocol.Message) bool {
	return g.sessions().WakeForMessage(ctx, a, m)
}

func (g *Gateway) waitingReason(a protocol.AgentView, m protocol.Message) string {
	return g.sessions().WaitingReason(a, m)
}

func (g *Gateway) tellWaiting(ctx context.Context, a protocol.AgentView, m protocol.Message) {
	g.sessions().TellWaiting(ctx, a, m)
}

func (g *Gateway) awaitOnline(ctx context.Context, session string) error {
	return g.sessions().AwaitOnline(ctx, session)
}

func (g *Gateway) resumeGone(ctx context.Context, node, session string) {
	g.sessions().ResumeGone(ctx, node, session)
}

func (g *Gateway) wakeSession(ctx context.Context, a protocol.AgentView) {
	g.sessions().WakeSession(ctx, a)
}

func (g *Gateway) wakeSessionAs(ctx context.Context, a protocol.AgentView, loop, fromMessage bool) bool {
	return g.sessions().WakeSessionAs(ctx, a, loop, fromMessage)
}

func (g *Gateway) wakeInFlight(session string) bool { return g.sessions().WakeInFlight(session) }

func (g *Gateway) wakePending(ctx context.Context, node string) {
	g.sessions().WakePending(ctx, node)
}

func (g *Gateway) rebindWake(node string, p wakeRebind) error {
	return wrapSessionsErr(g.sessions().RebindWake(node, p))
}

func (g *Gateway) wakeAllowed(a protocol.AgentView, autonomy bool) bool {
	return g.sessions().WakeAllowed(a, autonomy)
}

func (g *Gateway) wakeStatusLine(a protocol.AgentView, started bool) string {
	return g.sessions().WakeStatusLine(a, started)
}

func (g *Gateway) wakeFailed(ctx context.Context, session, attempt string, err error) {
	g.sessions().WakeFailed(ctx, session, attempt, err)
}

func (g *Gateway) standDownStopped(ctx context.Context, nodeID, session string) error {
	return wrapSessionsErr(g.sessions().StandDownStopped(ctx, nodeID, session))
}

func (g *Gateway) dispatchWaitingFor(ctx context.Context, session string) {
	g.sessions().DispatchWaitingFor(ctx, session)
}

func (g *Gateway) handleSessionRelay(ctx context.Context, nc *nodeConn, typ string, raw []byte) (any, error) {
	data, err := g.sessions().HandleSessionRelay(ctx, nc.id, typ, raw)
	return data, wrapSessionsErr(err)
}

func (g *Gateway) handleFolderTrustRelay(ctx context.Context, nc *nodeConn, raw []byte) (any, error) {
	data, err := g.sessions().HandleFolderTrustRelay(ctx, nc.id, raw)
	return data, wrapSessionsErr(err)
}

func (g *Gateway) handleFolderMCPRelay(ctx context.Context, nc *nodeConn, raw []byte) (any, error) {
	data, err := g.sessions().HandleFolderMCPRelay(ctx, nc.id, raw)
	return data, wrapSessionsErr(err)
}

func (g *Gateway) sessionRelayNode(machine string) (string, error) {
	id, err := g.sessions().SessionRelayNode(machine)
	return id, wrapSessionsErr(err)
}

func (g *Gateway) handleProcessStopRelay(ctx context.Context, nc *nodeConn, raw []byte) (any, error) {
	data, err := g.sessions().HandleProcessStopRelay(ctx, nc.id, raw)
	return data, wrapSessionsErr(err)
}
