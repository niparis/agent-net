package gateway

// The org graph, charter, lifecycle, agent-scope, tree and placement store
// lives in internal/org. This file keeps its one store on the gateway,
// forwards the signatures that gateway code and the package's tests already
// use, and maps its refusals back to the gateway's Rejection.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/repoinfo"
	"github.com/niparis/agent-net/internal/settings"
	"github.com/niparis/agent-net/internal/upgrade"
)

// RepoRecord and AgentRecord expose the additive identities without changing Graph.
type RepoRecord = org.RepoRecord
type AgentRecord = org.AgentRecord

type charterLayout = org.CharterLayout
type graphIdentity = org.GraphIdentity
type identityQuerier = org.IdentityQuerier

// The graph table lists are shared with the read cache in this package.
var (
	charterTables            = org.CharterTables
	shortAgentChartersTables = org.ShortAgentChartersTables
	graphNodesTables         = org.GraphNodesTables
	graphTables              = org.GraphTables
	visibleTables            = org.VisibleTables
)

// toOrgErr maps a gateway refusal to the org store's own refusal type, so code
// that checks a type inside the store still sees one. Every other error,
// protocol.RetryableError included, keeps its type.
func toOrgErr(err error) error {
	if err == nil {
		return nil
	}
	var retry protocol.RetryableError
	if errors.As(err, &retry) {
		if inner := toOrgErr(retry.Err); inner != retry.Err {
			return protocol.RetryableError{Err: inner}
		}
		return err
	}
	var rej Rejection
	if errors.As(err, &rej) {
		return org.Rejection(rej.Error())
	}
	return err
}

// wrapOrgErr maps a store refusal back to the gateway's Rejection. Every other
// error, protocol.RetryableError included, keeps its type.
func wrapOrgErr(err error) error {
	if err == nil {
		return nil
	}
	var retry protocol.RetryableError
	if errors.As(err, &retry) {
		if inner := wrapOrgErr(retry.Err); inner != retry.Err {
			return protocol.RetryableError{Err: inner}
		}
		return err
	}
	var rej org.Rejection
	if errors.As(err, &rej) {
		return Rejection(rej.Error())
	}
	return err
}

// org returns the store, made once with callbacks that read the gateway's live
// fields, so a test hook set after start is still seen.
func (s *Store) org() *org.Store {
	s.orgOnce.Do(func() {
		s.orgStore = org.NewStore(s.db, org.StoreDeps{
			Now: func() time.Time { return s.now() },
			Logf: func(event string, kv ...any) {
				if s.logf != nil {
					s.logf(event, kv...)
				}
			},
			GraphRefsOn:          &s.graphRefsOn,
			RepoFolded:           &s.repoFolded,
			SettingsNotify:       s.settingsNotify,
			RefreshDeliveryTasks: s.refreshDeliveryTasks,
			DeliverySettingsChanged: func(changes []protocol.SettingsChange) {
				s.deliverySettingsChanged(changes)
			},
			CharterWrote: func(err error) error { return s.charterWrote(err) },
			ReadThrough: func(key string, tables []string, timed bool, load func() (any, error)) (any, error) {
				return s.readThrough(key, tables, timed, load)
			},
			SettingsSnapshot: s.SettingsSnapshot,
			WriteSettingsTx: func(tx *sql.Tx, changes []protocol.SettingsChange, actor, reason, cause string, undoOf *int64) (org.SettingsResult, error) {
				res, err := s.writeSettingsTx(tx, changes, actor, reason, cause, undoOf)
				return org.SettingsResult{Revision: res.Revision, Changed: res.changed}, err
			},
			UndoSettings: func(revision int64, actor string) (org.SettingsResult, error) {
				res, err := s.UndoSettings(revision, actor)
				return org.SettingsResult{Revision: res.Revision, Changed: res.changed}, err
			},
			RemoveRepoSettingsTx: func(tx *sql.Tx, node, actor string) (bool, error) {
				changed, err := s.removeRepoSettingsTx(tx, node, actor)
				return changed, toOrgErr(err)
			},
			NodeExplicitSettings: s.nodeExplicitSettings,
			EndStepTasks: func(tx *sql.Tx, where string, args ...any) error {
				return toOrgErr(endStepTasks(tx, where, args...))
			},
			TreeI4Age: autoArchiveAfter + 2*RetentionInterval,
			IsReleaseVersion: func(version string) bool {
				_, release := upgrade.ParseRelease(version)
				return release
			},
			RegisteredProjects: s.registeredProjects,
			NodeByHostOrID: func(machine string) (string, error) {
				id, err := s.NodeByHostOrID(machine)
				return id, toOrgErr(err)
			},
			Hostname: s.hostname,
			SendToCTO: func(sender, source, body string) (string, bool, error) {
				m, sent, err := s.sendToCTO(s.db, sender, source, body)
				return m.ID, sent, toOrgErr(err)
			},
			AllBarRules:       s.allBarRules,
			ApplyLoopsToGraph: s.applyLoopsToGraph,
			Projects:          s.Projects,
			ProjectLocations:  s.projectLocations,
			Agents:            s.Agents,
			AgentsBase:        s.agentsBase,
			Agent:             s.Agent,
			CTOSessionID:      s.CTOSessionID,
			ResolveSessionContext: func(session string) (org.SessionContext, error) {
				c, err := s.resolveSessionContext(session)
				if err != nil {
					return org.SessionContext{}, toOrgErr(err)
				}
				return org.SessionContext{
					Project:      c.Project,
					Repo:         c.Repo,
					Agent:        c.Agent,
					AgentCharter: c.AgentCharter,
					AgentText:    c.agentText(),
					Settings:     c.Settings,
				}, nil
			},
			ResolveRoleAddress: func(q org.Querier, recipient string) (string, bool, error) {
				id, isRole, err := resolveRoleAddress(q, recipient)
				return id, isRole, toOrgErr(err)
			},
			BusyForText:      busyForText,
			AddBotGraph:      s.addBotGraph,
			GraphProjectRoot: repoinfo.GraphProjectRoot,
			TempRoots:        s.tempRoots,
		})
	})
	return s.orgStore
}

// charterNotify runs only after a commit that changed charter text: a value at
// any level, or an undo. The hook is installed by the gateway.
func (s *Store) charterNotify() {
	s.charterHookMu.RLock()
	hook := s.charterHook
	s.charterHookMu.RUnlock()
	if hook != nil {
		hook()
	}
}

// charterWrote passes a write's error through and, when the write succeeded,
// tells the connected daemons to drop the charter text they cached. A write that
// changed nothing also notifies; one small frame per owner write costs nothing.
func (s *Store) charterWrote(err error) error {
	if err == nil {
		s.charterNotify()
	}
	return err
}

// org returns the coordinator, made once with callbacks that read the
// gateway's live fields, so a test hook set after start is still seen.
func (g *Gateway) org() *org.Coordinator {
	g.orgOnce.Do(func() {
		var st *org.Store
		if g.store != nil {
			st = g.store.org()
		}
		g.orgCoord.Store(org.NewCoordinator(st, org.CoordDeps{
			LogLine: g.logLine,
			ConnectedNodes: func() []string {
				g.mu.Lock()
				defer g.mu.Unlock()
				nodes := make([]string, 0, len(g.conns))
				for id := range g.conns {
					nodes = append(nodes, id)
				}
				return nodes
			},
			WriteNode: func(ctx context.Context, nodeID string, frame []byte) error {
				nc := g.conn(nodeID)
				if nc == nil {
					return org.ErrNodeOffline
				}
				return nc.write(ctx, frame)
			},
			CallNode: func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
				nc := g.conn(nodeID)
				if nc == nil {
					return nil, org.ErrNodeOffline
				}
				return nc.call(ctx, typ, params)
			},
			DispatchStepTasks: g.dispatchStepTasks,
			Done:              func() <-chan struct{} { return g.appsDone },
			StartLoop:         func(name string) func() { return g.startLoop(name) },
		}))
	})
	return g.orgCoord.Load()
}

func (g *Gateway) handleOrg(ctx context.Context, nc *nodeConn, typ string, raw []byte) (any, bool, error) {
	data, ok, err := g.org().Dispatch(ctx, nc.id, typ, raw)
	return data, ok, wrapOrgErr(err)
}

// charterChanged keeps its name on the gateway: it is the background job the
// charter hook starts.
func (g *Gateway) charterChanged(ctx context.Context) { g.org().CharterChanged(ctx) }

func (g *Gateway) validToolOwner(nc *nodeConn, id string) bool {
	return g.org().ValidToolOwner(nc.id, id)
}

func validChangeActor(actor string) bool { return org.ValidChangeActor(actor) }

func (g *Gateway) ownerApplyPermission(ctx context.Context, frame protocol.PermissionOwnerApplyFrame) (protocol.PermissionGrant, error) {
	grant, err := g.org().OwnerApplyPermission(ctx, frame)
	return grant, wrapOrgErr(err)
}

func (g *Gateway) raiseTrustAsk(session, nodeID, hostname, path, project, requester string, servers []string) {
	g.org().RaiseTrustAsk(session, nodeID, hostname, path, project, requester, servers)
}

func (s *Store) RaiseTrustAsk(session, nodeID, hostname, path, project, reason string, servers []string) (bool, error) {
	sent, err := s.org().RaiseTrustAsk(session, nodeID, hostname, path, project, reason, servers)
	return sent, wrapOrgErr(err)
}

func (s *Store) SetNodeGraphRefs(node, version string, supported bool) error {
	return wrapOrgErr(s.org().SetNodeGraphRefs(node, version, supported))
}

// EnableTypedGraph is called once when the gateway process starts.
func (g *Gateway) EnableTypedGraph() error { return wrapOrgErr(g.org().EnableTypedGraph()) }

func (s *Store) graphFrameAllowed(nc *nodeConn, typ string) error {
	return wrapOrgErr(s.org().GraphFrameAllowed(nc.graphRefs.Load(), typ))
}

func (g *Gateway) handleGraphView(raw []byte) (any, error) {
	data, err := g.org().HandleGraphView(raw)
	return data, wrapOrgErr(err)
}

func (g *Gateway) handleGraphRead(raw []byte) (any, error) {
	data, err := g.org().HandleGraphRead(raw)
	return data, wrapOrgErr(err)
}

func (g *Gateway) relationForDelivery(m protocol.Message) string {
	return g.org().RelationForDelivery(m)
}

// RunTreeCheck runs the tree self-check once a minute until ctx ends.
func (g *Gateway) RunTreeCheck(ctx context.Context) { g.org().RunTreeCheck(ctx) }

func (s *Store) RepoAgentLimit(repo string) (protocol.RepoAgentLimit, error) {
	out, err := s.org().RepoAgentLimit(repo)
	return out, wrapOrgErr(err)
}

func (s *Store) SetLead(q protocol.LeadSetRequest, actor string, validate bool) error {
	return wrapOrgErr(s.org().SetLead(q, actor, validate))
}

func decode[T any](raw []byte) (T, error) { return org.Decode[T](raw) }

func decodeOperator[T any](raw []byte) (T, error) {
	v, err := org.DecodeOperator[T](raw)
	return v, wrapOrgErr(err)
}

func graphActor(raw json.RawMessage) string { return org.GraphActor(raw) }

// graphProjectRoot reports whether a local root can represent a graph component.
func graphProjectRoot(root string) bool {
	if !repoinfo.GraphProjectRoot(root) {
		return false
	}
	parts := strings.Split(strings.Trim(root, "/"), "/")
	return len(parts) != 2 || (parts[0] != "home" && parts[0] != "Users")
}

func (s *Store) loadGraphRefs() error {
	return wrapOrgErr(s.org().LoadGraphRefs())
}

func (s *Store) graphRefsEnabled() (bool, error) {
	on, err := s.org().GraphRefsEnabled()
	return on, wrapOrgErr(err)
}

func (s *Store) Graph() (protocol.Graph, error) {
	g, err := s.org().Graph()
	return g, wrapOrgErr(err)
}

func (s *Store) GraphFor(project string) (protocol.Graph, error) {
	g, err := s.org().GraphFor(project)
	return g, wrapOrgErr(err)
}

func (s *Store) GraphForRef(ref *protocol.GraphRef) (protocol.Graph, error) {
	g, err := s.org().GraphForRef(ref)
	return g, wrapOrgErr(err)
}

func (s *Store) GraphForRefWithPlaces(ref *protocol.GraphRef, places bool) (protocol.Graph, error) {
	g, err := s.org().GraphForRefWithPlaces(ref, places)
	return g, wrapOrgErr(err)
}

func (s *Store) GraphView(project string, historyPerNode int) (protocol.GraphView, error) {
	v, err := s.org().GraphView(project, historyPerNode)
	return v, wrapOrgErr(err)
}

func (s *Store) visibleGraph(all bool) (protocol.Graph, error) {
	g, err := s.org().VisibleGraph(all)
	return g, wrapOrgErr(err)
}

func (s *Store) graphNodes() ([]protocol.Node, error) {
	n, err := s.org().GraphNodes()
	return n, wrapOrgErr(err)
}

func (s *Store) graphWith(snapshot *settings.Snapshot) (protocol.Graph, error) {
	g, err := s.org().GraphWith(snapshot)
	return g, wrapOrgErr(err)
}

func (s *Store) graphContext(g protocol.Graph) (protocol.Graph, error) {
	out, err := s.org().GraphContext(g)
	return out, wrapOrgErr(err)
}

func (s *Store) ensureCTONode(g *protocol.Graph) error {
	return wrapOrgErr(s.org().EnsureCTONode(g))
}

func (s *Store) RelationFor(fromSession, toSession string) (string, error) {
	rel, err := s.org().RelationFor(fromSession, toSession)
	return rel, wrapOrgErr(err)
}

func (s *Store) RequestRule(fromSession, toSession string) (string, error) {
	rule, err := s.org().RequestRule(fromSession, toSession)
	return rule, wrapOrgErr(err)
}

func (s *Store) MergeAuthorityForSession(session string) (string, error) {
	authority, err := s.org().MergeAuthorityForSession(session)
	return authority, wrapOrgErr(err)
}

func (s *Store) MergeRuleForSession(session string) (string, string, error) {
	authority, text, err := s.org().MergeRuleForSession(session)
	return authority, text, wrapOrgErr(err)
}

func (s *Store) GlobalCharter() (protocol.GlobalCharter, error) {
	g, err := s.org().GlobalCharter()
	return g, wrapOrgErr(err)
}

func (s *Store) withGlobalLevel(shown string) (string, error) {
	text, err := s.org().WithGlobalLevel(shown)
	return text, wrapOrgErr(err)
}

func (s *Store) EffectiveCharter(repo, agent string) (protocol.Charter, error) {
	c, err := s.org().EffectiveCharter(repo, agent)
	return c, wrapOrgErr(err)
}

func (s *Store) SetLevelCharter(q protocol.CharterSetRequest, actor string, validate bool) error {
	return wrapOrgErr(s.org().SetLevelCharter(q, actor, validate))
}

func (s *Store) SetCharter(node, attr, value, actor string) error {
	return wrapOrgErr(s.org().SetCharter(node, attr, value, actor))
}

func (s *Store) SetAgentCharter(agent, attr, value, actor string) error {
	return wrapOrgErr(s.org().SetAgentCharter(agent, attr, value, actor))
}

func (s *Store) SetRefCharter(ref protocol.GraphRef, attr, value, actor string, validate bool) error {
	return wrapOrgErr(s.org().SetRefCharter(ref, attr, value, actor, validate))
}

func (s *Store) RefCharterHistory(ref protocol.GraphRef, limit int) ([]protocol.CharterChange, error) {
	out, err := s.org().RefCharterHistory(ref, limit)
	return out, wrapOrgErr(err)
}

func (s *Store) CharterHistory(node string, limit int) ([]protocol.CharterChange, error) {
	out, err := s.org().CharterHistory(node, limit)
	return out, wrapOrgErr(err)
}

func (s *Store) EdgeHistory(node string, limit int) ([]protocol.EdgeChange, error) {
	out, err := s.org().EdgeHistory(node, limit)
	return out, wrapOrgErr(err)
}

func (s *Store) RefEdgeHistory(ref protocol.GraphRef, limit int) ([]protocol.EdgeChange, error) {
	out, err := s.org().RefEdgeHistory(ref, limit)
	return out, wrapOrgErr(err)
}

func (s *Store) GraphLifecycle(action string, p protocol.GraphLifecycleRequest, actor string, validate bool) error {
	return wrapOrgErr(s.org().GraphLifecycle(action, p, actor, validate))
}

func (s *Store) GraphUndo(id int64, actor string, validate ...bool) error {
	return wrapOrgErr(s.org().GraphUndo(id, actor, validate...))
}

func (s *Store) graphUndo(id int64, actor string, validate ...bool) error {
	return wrapOrgErr(s.org().GraphUndoQuiet(id, actor, validate...))
}

func (s *Store) AddArchitect(name, actor string, validate ...bool) error {
	return wrapOrgErr(s.org().AddArchitect(name, actor, validate...))
}

func (s *Store) RemoveArchitect(name, actor string, validate ...bool) error {
	return wrapOrgErr(s.org().RemoveArchitect(name, actor, validate...))
}

func (s *Store) SetEdge(e protocol.Edge, actor string, validate ...bool) error {
	return wrapOrgErr(s.org().SetEdge(e, actor, validate...))
}

func (s *Store) RemoveEdge(e protocol.Edge, actor string, validate ...bool) error {
	return wrapOrgErr(s.org().RemoveEdge(e, actor, validate...))
}

func (s *Store) SetDeliveryOwner(q protocol.DeliveryOwnerSetRequest, actor string) error {
	return wrapOrgErr(s.org().SetDeliveryOwner(q, actor))
}

func (s *Store) SetNodeSetting(node, setting, value, actor string, validate ...bool) error {
	return wrapOrgErr(s.org().SetNodeSetting(node, setting, value, actor, validate...))
}

func (s *Store) SetNodeSettingRef(ref protocol.GraphRef, setting, value, actor string) error {
	return wrapOrgErr(s.org().SetNodeSettingRef(ref, setting, value, actor))
}

func (s *Store) NodeSettings(node string) (protocol.NodeSettingsResult, error) {
	out, err := s.org().NodeSettings(node)
	return out, wrapOrgErr(err)
}

func (s *Store) NodeSettingsRef(ref protocol.GraphRef) (protocol.NodeSettingsResult, error) {
	out, err := s.org().NodeSettingsRef(ref)
	return out, wrapOrgErr(err)
}

func (s *Store) RepoAgents() ([]RepoRecord, []AgentRecord, error) {
	repos, agents, err := s.org().RepoAgents()
	return repos, agents, wrapOrgErr(err)
}

func (s *Store) CTOGraphHistory(after int64) ([]protocol.CTOGraphChange, error) {
	out, err := s.org().CTOGraphHistory(after)
	return out, wrapOrgErr(err)
}

func (s *Store) CTOLastGraphID() (int64, error) {
	id, err := s.org().CTOLastGraphID()
	return id, wrapOrgErr(err)
}

func (s *Store) applyAgentCharters(agents []protocol.AgentView, short bool) error {
	return wrapOrgErr(s.org().ApplyAgentCharters(agents, short))
}

func (s *Store) applyAgentChartersWith(agents []protocol.AgentView, short bool, in agentViewInputs) error {
	return wrapOrgErr(s.org().ApplyAgentChartersWith(agents, short, in.graph, in.snap))
}

func (s *Store) applyAgentScopes(rows []protocol.AgentView) error {
	return wrapOrgErr(s.org().ApplyAgentScopes(rows))
}

// Package function forwarders for the gateway files that remain.

func graphKind(tx *sql.Tx, name string) (string, error) {
	kind, err := org.GraphKind(tx, name)
	return kind, wrapOrgErr(err)
}

func graphRecord(tx *sql.Tx, typ, node, attr, old, value, actor string, at int64) error {
	return wrapOrgErr(org.GraphRecord(tx, typ, node, attr, old, value, actor, at))
}

func legacyRefEdge(e protocol.Edge) protocol.Edge {
	return org.LegacyRefEdge(e)
}

func typedHistoryEdge(e *protocol.Edge) {
	org.TypedHistoryEdge(e)
}

func setEdgeTx(tx *sql.Tx, e protocol.Edge, actor string, now int64) error {
	return wrapOrgErr(org.SetEdgeTx(tx, e, actor, now))
}

func validGraphName(name string) bool {
	return org.ValidGraphName(name)
}

func chartedProject(g protocol.Graph, project string) string {
	return org.ChartedProject(g, project)
}

func projectOfSession(a protocol.AgentView) string {
	return org.ProjectOfSession(a)
}

func nodeName(a protocol.AgentView) string {
	return org.NodeName(a)
}

func graphIdentityQuery(q identityQuerier, session string) (graphIdentity, bool, error) {
	return org.GraphIdentityQuery(q, session)
}

func requestRuleTx(q identityQuerier, fromSession, toSession string) (string, error) {
	return org.RequestRuleTx(q, fromSession, toSession)
}

// Types the gateway files and tests still name.

type leadDB = org.Querier
type mergerLeads = org.MergerLeads
type repoSchema = org.RepoSchema
type leadPin = org.LeadPin
type leadPick = org.LeadPick
type leadQuotaReader = org.LeadQuotaReader
type repoRef = org.RepoRef
type sessionLeadInfo = org.SessionLeadInfo

// placeGraph and placeSession are the gateway's names for the placement rule's
// input. The package tests build them by their short field names, so the
// gateway keeps the structs here and converts them at the one call.
type placeGraph struct {
	lead     map[string]string
	leads    map[string]bool
	repoLead map[string]string
	cto      string
	callers  map[string]placeSession
}

type placeSession struct {
	id, agent, repo string
	worker          string
	root            bool
}

func sessionParent(s placeSession, g placeGraph) (parent, noParent string) {
	callers := make(map[string]org.PlaceSession, len(g.callers))
	for id, c := range g.callers {
		callers[id] = org.PlaceSession{ID: c.id, Agent: c.agent, Repo: c.repo, Worker: c.worker, Root: c.root}
	}
	return org.SessionParent(
		org.PlaceSession{ID: s.id, Agent: s.agent, Repo: s.repo, Worker: s.worker, Root: s.root},
		org.PlaceGraph{Lead: g.lead, Leads: g.leads, RepoLead: g.repoLead, CTO: g.cto, Callers: callers},
	)
}

// treeViolation is the gateway's short-named view of one self-check cause.
type treeViolation struct {
	rule, kind, id, text string
}

func toTreeViolations(in []org.TreeViolation) []treeViolation {
	out := make([]treeViolation, 0, len(in))
	for _, v := range in {
		out = append(out, treeViolation{rule: v.Rule, kind: v.Kind, id: v.ID, text: v.Text})
	}
	return out
}

// Vars and constants borrowed from internal/org.

var repoTopAgentExpr = org.RepoTopAgentOfSQL("repos.id")
var repoTopAgentSQL = `SELECT ` + repoTopAgentExpr + ` FROM repos WHERE id=?`
var leadCandidateSQL = org.LeadCandidateSQL
var leadingAgentsSQL = org.LeadingAgentsSQL
var drawnLeadSQL = org.DrawnLeadSQL

const placePrefix = org.PlacePrefix
const orgSessionNameSQL = org.OrgSessionNameSQL
const reportsToRefusal = org.ReportsToRefusal
const treeCheckEvery = org.TreeCheckEvery

// PermissionApplyTimeout is how long the gateway waits for one machine to
// apply one target.
const PermissionApplyTimeout = org.PermissionApplyTimeout

// *Store methods.

func (s *Store) SetScope(q protocol.ScopeSetRequest, actor string, validate bool) (protocol.Scope, error) {
	out, err := s.org().SetScope(q, actor, validate)
	return out, wrapOrgErr(err)
}

func (s *Store) RemoveScope(q protocol.ScopeSetRequest, actor string, validate bool) (protocol.Scope, error) {
	out, err := s.org().RemoveScope(q, actor, validate)
	return out, wrapOrgErr(err)
}

func (s *Store) NodeScopes(node string) ([]protocol.Scope, error) {
	out, err := s.org().NodeScopes(node)
	return out, wrapOrgErr(err)
}

func (s *Store) AllScopes() ([]protocol.Scope, error) {
	out, err := s.org().AllScopes()
	return out, wrapOrgErr(err)
}

func (s *Store) ScopesWithRepos(node string) ([]protocol.Scope, map[string][]string, error) {
	scopes, repos, err := s.org().ScopesWithRepos(node)
	return scopes, repos, wrapOrgErr(err)
}

func (s *Store) StoredEdge(e protocol.Edge) (protocol.Edge, error) {
	out, err := s.org().StoredEdge(e)
	return out, wrapOrgErr(err)
}

func (s *Store) StoredLead(ref protocol.GraphRef) (protocol.LeadSetResult, error) {
	out, err := s.org().StoredLead(ref)
	return out, wrapOrgErr(err)
}

func (s *Store) GraphForRoot(ref *protocol.GraphRef, root string) (protocol.Graph, error) {
	g, err := s.org().GraphForRoot(ref, root)
	return g, wrapOrgErr(err)
}

func (s *Store) OfflineLeads(nodeID string) ([]protocol.OfflineLead, error) {
	out, err := s.org().OfflineLeads(nodeID)
	return out, wrapOrgErr(err)
}

func (s *Store) ReportLeadFolders(nodeID string, gone map[string]bool) error {
	return wrapOrgErr(s.org().ReportLeadFolders(nodeID, gone))
}

func (s *Store) ArchiveSubagentSession(nodeID, session string) error {
	return wrapOrgErr(s.org().ArchiveSubagentSession(nodeID, session))
}

func (s *Store) ResolveLeadAddress(address string) (string, error) {
	id, err := s.org().ResolveLeadAddress(address)
	return id, wrapOrgErr(err)
}

func (s *Store) repoLayout() (repoSchema, error) {
	out, err := s.org().RepoLayout()
	return out, wrapOrgErr(err)
}

func (s *Store) sessionOrgLines(a protocol.AgentView) (reportsTo, also string, err error) {
	return s.org().SessionOrgLines(a)
}

func (s *Store) memberLead(session string) (lead, repoName string, err error) {
	return s.org().MemberLead(session)
}

func (s *Store) placeText(session string) (string, error) {
	return s.org().PlaceText(session)
}

func (s *Store) contextText(session string) (string, error) {
	text, err := s.org().ContextText(session)
	return text, wrapOrgErr(err)
}

func (s *Store) withNewSessionCharter(g protocol.Graph, project, agent string) (protocol.Graph, error) {
	return s.org().WithNewSessionCharter(g, project, agent)
}

func (s *Store) isWorkerSession(session string) (bool, error) {
	return s.org().IsWorkerSession(session)
}

func (s *Store) checkOrderFlag(tx *sql.Tx, m *protocol.Message) (string, error) {
	return s.org().CheckOrderFlag(tx, m)
}

func (s *Store) authorityNote(m protocol.Message) (string, error) {
	return s.org().AuthorityNote(m)
}

func (s *Store) keepLeadTx(q askDB, agent string) error {
	return wrapOrgErr(s.org().KeepLeadTx(q, agent))
}

func (s *Store) takeGoneLeadTx(q askDB, session string) error {
	return wrapOrgErr(s.org().TakeGoneLeadTx(q, session))
}

func (s *Store) keepLeadOfSessionTx(q askDB, session string) error {
	return wrapOrgErr(s.org().KeepLeadOfSessionTx(q, session))
}

func (s *Store) memberAgentTx(q askDB, repoID, leadAgentID string) (string, error) {
	return s.org().MemberAgentTx(q, repoID, leadAgentID)
}

func (s *Store) defaultSessionAgentQ(q askDB, repoID, excludeSession string) (string, error) {
	return s.org().DefaultSessionAgentQ(q, repoID, excludeSession)
}

func (s *Store) newSessionAgent(repoID string) (string, error) {
	return s.org().NewSessionAgent(repoID)
}

func (s *Store) assignDefaultSessionAgentsQ(q askDB, where string, args ...any) error {
	return wrapOrgErr(s.org().AssignDefaultSessionAgentsQ(q, where, args...))
}

func (s *Store) treeViolations(now time.Time) ([]treeViolation, error) {
	found, err := s.org().TreeViolations(now)
	return toTreeViolations(found), err
}

func (s *Store) checkTree() ([]treeViolation, error) {
	found, err := s.org().CheckTree()
	return toTreeViolations(found), err
}

func (s *Store) agentNetLeadSession() (string, error) {
	return s.org().AgentNetLeadSession()
}

func (s *Store) buildPlaceIndex(repos []RepoRecord, agents []AgentRecord) (*org.PlaceIndex, error) {
	return s.org().BuildPlaceIndex(repos, agents)
}

// routeLead is the store's path: it reads the store's busy callback.
func (s *Store) routeLead(tx *sql.Tx, m *protocol.Message, now time.Time, quota leadQuotaReader) (string, error) {
	return s.org().RouteLead(tx, m, now, quota)
}

// Package functions.

func loadMergerLeads(q leadDB, caller string) (mergerLeads, error) {
	return org.LoadMergerLeads(q, caller)
}

func orgPairs(q leadDB, query string, args ...any) (map[string]string, error) {
	return org.OrgPairs(q, query, args...)
}

func orgValue(q leadDB, query string, args ...any) (string, error) {
	return org.OrgValue(q, query, args...)
}

func repoSchemaOf(q leadDB) (repoSchema, error) {
	return org.RepoSchemaOf(q)
}

func repoTopAgentOfSQL(repo string) string {
	return org.RepoTopAgentOfSQL(repo)
}

func mergerAgentSQL(alias string) string {
	return org.MergerAgentSQL(alias)
}

func registeredMergerSQL(alias string) string {
	return org.RegisteredMergerSQL(alias)
}

func repoTopAgentQ(q leadDB, repo string) (string, error) {
	return org.RepoTopAgentQ(q, repo)
}

func agentLeadSessionQ(q leadDB, agent string) (string, error) {
	return org.AgentLeadSessionQ(q, agent)
}

func repoNameQ(q leadDB, repo string) (string, error) {
	return org.RepoNameQ(q, repo)
}

func sessionIsMergerQ(q leadDB, session string) (bool, error) {
	return org.SessionIsMergerQ(q, session)
}

func isLeadSessionQ(q leadDB, lead, session string) (bool, error) {
	return org.IsLeadSessionQ(q, lead, session)
}

func liveLeadSessionQ(q leadDB, agent, repo string, now time.Time) (id, name string, err error) {
	return org.LiveLeadSessionQ(q, agent, repo, now)
}

func leadPinInfoQ(q leadDB, agent string, now time.Time) (leadPin, error) {
	return org.LeadPinInfoQ(q, agent, now)
}

func redirectLeadSessionQ(q leadDB, agent, repo string, now time.Time, quota leadQuotaReader) (leadPick, bool, error) {
	return org.RedirectLeadSessionQ(q, agent, repo, now, quota)
}

func resolveLeadSession(q leadDB, agent, repo string, now time.Time) (string, error) {
	return org.ResolveLeadSession(q, agent, repo, now)
}

func ledReposQ(q leadDB, agent string) ([]repoRef, error) {
	return org.LedReposQ(q, agent)
}

func sessionLeadsNamedRepoQ(q leadDB, name, agent, session string) (bool, error) {
	return org.SessionLeadsNamedRepoQ(q, name, agent, session)
}

func leadAddressSessionQ(q leadDB, name string, now time.Time) (string, error) {
	out, err := org.LeadAddressSessionQ(q, name, now)
	return out, wrapOrgErr(err)
}

func agentParentsQ(q leadDB) (map[string]string, error) {
	return org.AgentParentsQ(q)
}

func bindMergerAgentTx(tx *sql.Tx, project, session string, now int64) error {
	return wrapOrgErr(org.BindMergerAgentTx(tx, project, session, now))
}

func loadPlaceGraph(q leadDB) (org.PlaceGraph, error) {
	return org.LoadPlaceGraph(q)
}

func fillPlacement(q leadDB, rows []protocol.AgentView) error {
	return wrapOrgErr(org.FillPlacement(q, rows))
}

func sessionLeadInfoQ(q leadDB, session string) (sessionLeadInfo, bool, error) {
	return org.SessionLeadInfoQ(q, session)
}

func sessionLeadQ(q leadDB, session string) (string, error) {
	return org.SessionLeadQ(q, session)
}

func sessionLabel(q interface{ QueryRow(string, ...any) *sql.Row }, id string) string {
	return org.SessionLabel(q, id)
}

func withAgentCharter(g protocol.Graph, project string, agent protocol.Charter) protocol.Graph {
	return org.WithAgentCharter(g, project, agent)
}

func orderAbove(q leadDB, sender, recipient string, now time.Time) (protocol.OrderInfo, bool, error) {
	return org.OrderAbove(q, sender, recipient, now)
}

func authorityNoteFor(q leadDB, m protocol.Message, now time.Time) (string, error) {
	return org.AuthorityNoteFor(q, m, now)
}

func leadCandidateOfSQL(agent string) string {
	return org.LeadCandidateOfSQL(agent)
}

func agentLeadsAnythingQ(q leadDB, agent string) (bool, error) {
	return org.AgentLeadsAnythingQ(q, agent)
}

func leadHeldQ(q leadDB, agent, excludeSession string) (bool, error) {
	return org.LeadHeldQ(q, agent, excludeSession)
}

func repoLeadQ(q leadDB, repoID, excludeSession string) (lead string, held bool, err error) {
	return org.RepoLeadQ(q, repoID, excludeSession)
}

func agentIDsQ(q askDB, query string, args ...any) ([]string, error) {
	return org.AgentIDsQ(q, query, args...)
}

// routeLead is the package path the tests call: the busy reader is the
// gateway's own, so no store is needed.
func routeLead(tx *sql.Tx, m *protocol.Message, now time.Time, quota leadQuotaReader) (string, error) {
	return org.RouteLeadWith(tx, m, now, quota, busyForText)
}

// firstNonEmpty returns the first value that is not empty. The body lives in
// internal/org.
func firstNonEmpty(values ...string) string {
	return org.FirstNonEmpty(values...)
}

func validateLeadAddress(tx *sql.Tx, address, recipient string, now time.Time) error {
	return wrapOrgErr(org.ValidateLeadAddress(tx, address, recipient, now))
}

func limitedNote(tx *sql.Tx, recipient string, now time.Time) (string, error) {
	return org.LimitedNote(tx, recipient, now)
}

func leadsTheLeadQ(tx *sql.Tx, session, agent string) (bool, error) {
	return org.LeadsTheLeadQ(tx, session, agent)
}
