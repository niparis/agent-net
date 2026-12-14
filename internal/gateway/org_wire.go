package gateway

// The org graph, charter, lifecycle and agent-scope store lives in internal/org.
// This file keeps its one store on the gateway, forwards the signatures that
// gateway code and the package's tests already use, and maps its refusals back
// to the gateway's Rejection.

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/repoinfo"
	"github.com/niparis/agent-net/internal/settings"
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
			UndoScopeTx: func(tx *sql.Tx, node, attr, old, value, actor string, now int64) error {
				return toOrgErr(undoScopeTx(tx, node, attr, old, value, actor, now))
			},
			AllBarRules:       s.allBarRules,
			ApplyLoopsToGraph: s.applyLoopsToGraph,
			RepoAgentLimit:    s.RepoAgentLimit,
			Projects:          s.Projects,
			ProjectLocations:  s.projectLocations,
			Agents:            s.Agents,
			AgentsBase:        s.agentsBase,
			Agent:             s.Agent,
			CTOSessionID:      s.CTOSessionID,
			ResolveSessionContext: func(session string) (string, settings.Snapshot, error) {
				c, err := s.resolveSessionContext(session)
				return c.Repo, c.Settings, err
			},
			AddBotGraph: s.addBotGraph,
			AddOrgTree:  s.addOrgTree,
			BuildPlaceIndex: func(repos []org.RepoRecord, agents []org.AgentRecord) (org.PlaceFunc, error) {
				idx, err := s.buildPlaceIndex(repos, agents)
				if err != nil {
					return nil, err
				}
				return func(ref protocol.GraphRef, repo, agent string) (protocol.NodePlace, bool) {
					return idx.place(ref, repo, agent)
				}, nil
			},
			GraphProjectRoot: repoinfo.GraphProjectRoot,
			TempRoots:        s.tempRoots,
		})
	})
	return s.orgStore
}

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

func (s *Store) enableGraphRefs() error {
	return wrapOrgErr(s.org().EnableGraphRefs())
}

func (s *Store) graphRefsEnabled() (bool, error) {
	on, err := s.org().GraphRefsEnabled()
	return on, wrapOrgErr(err)
}

func (s *Store) requireGraphRefs() error {
	return wrapOrgErr(s.org().RequireGraphRefs())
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

func (s *Store) graphView(project string, historyPerNode int, all bool) (protocol.GraphView, error) {
	v, err := s.org().GraphViewAll(project, historyPerNode, all)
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

func (s *Store) sameNameNodes(name string, legacy protocol.Graph) ([]protocol.Node, error) {
	nodes, err := s.org().SameNameNodes(name, legacy)
	return nodes, wrapOrgErr(err)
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

func validateEdgeRefs(e protocol.Edge) error {
	return wrapOrgErr(org.ValidateEdgeRefs(e))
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
