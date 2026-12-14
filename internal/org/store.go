// Package org holds the org graph, charter, lifecycle and agent-scope SQL
// store: the records, their charters, the edges between them and the history of
// each write. The store owns the SQL; the gateway supplies the calls that reach
// past it, such as the settings store and the graph's read cache.
package org

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// DB is the database a Store reads and writes.
type DB interface {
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

// Execer is anything that runs one statement.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// RowQuerier is a store or a transaction.
type RowQuerier interface {
	QueryRow(string, ...any) *sql.Row
}

// ReadWriter is a store or a transaction that reads and writes.
type ReadWriter interface {
	Querier
	Execer
}

// Rejection is a refusal that the gateway sends back to the caller as is.
type Rejection string

func (r Rejection) Error() string { return string(r) }

func reject(format string, args ...any) error { return Rejection(fmt.Sprintf(format, args...)) }

// SessionContext is what a session's resolved context tells the org store.
type SessionContext struct {
	Project, Repo, Agent string
	AgentCharter         protocol.Charter
	AgentText            string
	Settings             settings.Snapshot
}

// SettingsChange is one change to the settings store.
type SettingsChange = protocol.SettingsChange

// SettingsResult is what a settings write changed.
type SettingsResult struct {
	Revision int64
	Changed  bool
}

// StoreDeps are the gateway callbacks the store calls back into. Each reads the
// gateway's live field, so a test hook set after start is still seen.
type StoreDeps struct {
	Now  func() time.Time
	Logf func(event string, kv ...any)
	// GraphRefsOn is the gateway's typed Graph flag. The store reads and
	// writes the same atomic, so a test that sets it is seen at once.
	GraphRefsOn *atomic.Bool
	// RepoFolded is the gateway's repo fold flag. The store reads the same
	// atomic, so a store read after migrate never asks the Repo schema.
	RepoFolded *atomic.Bool

	SettingsNotify          func()
	RefreshDeliveryTasks    func()
	DeliverySettingsChanged func(changes []SettingsChange)
	CharterWrote            func(err error) error
	ReadThrough             func(key string, tables []string, timed bool, load func() (any, error)) (any, error)

	SettingsSnapshot     func() (settings.Snapshot, error)
	WriteSettingsTx      func(tx *sql.Tx, changes []SettingsChange, actor, reason, cause string, undoOf *int64) (SettingsResult, error)
	UndoSettings         func(revision int64, actor string) (SettingsResult, error)
	RemoveRepoSettingsTx func(tx *sql.Tx, node, actor string) (bool, error)
	NodeExplicitSettings func(node, level string) (map[string]string, error)
	EndStepTasks         func(tx *sql.Tx, where string, args ...any) error

	// TreeI4Age is how late an offline session may be before the tree
	// self-check calls it late. Zero uses the default wait.
	TreeI4Age time.Duration

	// IsReleaseVersion says whether a daemon's version is a release.
	IsReleaseVersion   func(version string) bool
	RegisteredProjects func(name string) ([]protocol.ProjectView, error)
	NodeByHostOrID     func(machine string) (string, error)
	Hostname           func(nodeID string) string
	// SendToCTO asks the CTO once per source. sent is false when it was
	// asked before, or there is no CTO.
	SendToCTO func(sender, source, body string) (id string, sent bool, err error)

	AllBarRules           func() (map[string][]protocol.BarRule, error)
	ApplyLoopsToGraph     func(g *protocol.Graph) error
	Projects              func(name string) ([]protocol.ProjectView, error)
	ProjectLocations      func(name string) ([]protocol.ProjectView, error)
	Agents                func(f protocol.QueryAgents) ([]protocol.AgentView, error)
	AgentsBase            func(f protocol.QueryAgents) ([]protocol.AgentView, error)
	Agent                 func(sessionID string) (protocol.AgentView, bool, error)
	CTOSessionID          func() (string, error)
	ResolveSessionContext func(session string) (SessionContext, error)
	ResolveRoleAddress    func(q Querier, recipient string) (id string, isRole bool, err error)
	BusyForText           func(q Querier, session string, now time.Time) (string, error)
	AddBotGraph           func(g *protocol.Graph, byRef map[protocol.GraphRef]*protocol.Node) error
	GraphProjectRoot      func(root string) bool
	TempRoots             func() []string
}

// Store is the org graph's SQLite store.
type Store struct {
	db   DB
	deps StoreDeps
	// graphRefsOn is the deps flag, or a private one when the store runs
	// standalone (tests). Moved code reads it the same way either way.
	graphRefsOn *atomic.Bool
	ownRefs     atomic.Bool
	// repoFolded is the deps flag, or a private one when the store runs
	// standalone (tests).
	repoFolded    *atomic.Bool
	ownRepoFolded atomic.Bool
	// treeLog keeps the last tree.violation text per cause, so the minute
	// self-check logs an unchanged cause once.
	treeLog seenLog
}

// NewStore returns a store over db.
func NewStore(db DB, deps StoreDeps) *Store {
	s := &Store{db: db, deps: deps}
	if deps.GraphRefsOn != nil {
		s.graphRefsOn = deps.GraphRefsOn
	} else {
		s.graphRefsOn = &s.ownRefs
	}
	if deps.RepoFolded != nil {
		s.repoFolded = deps.RepoFolded
	} else {
		s.repoFolded = &s.ownRepoFolded
	}
	return s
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

func (s *Store) settingsNotify() {
	if s.deps.SettingsNotify != nil {
		s.deps.SettingsNotify()
	}
}

func (s *Store) refreshDeliveryTasks() {
	if s.deps.RefreshDeliveryTasks != nil {
		s.deps.RefreshDeliveryTasks()
	}
}

func (s *Store) deliverySettingsChanged(changes []SettingsChange) {
	if s.deps.DeliverySettingsChanged != nil {
		s.deps.DeliverySettingsChanged(changes)
	}
}

func (s *Store) charterWrote(err error) error {
	if s.deps.CharterWrote != nil {
		return s.deps.CharterWrote(err)
	}
	return err
}

func (s *Store) readThrough(key string, tables []string, timed bool, load func() (any, error)) (any, error) {
	if s.deps.ReadThrough == nil {
		return load()
	}
	return s.deps.ReadThrough(key, tables, timed, load)
}

func (s *Store) settingsSnapshot() (settings.Snapshot, error) {
	if s.deps.SettingsSnapshot == nil {
		return settings.Snapshot{}, nil
	}
	return s.deps.SettingsSnapshot()
}

func (s *Store) writeSettings(tx *sql.Tx, changes []SettingsChange, actor, reason, cause string, undoOf *int64) (SettingsResult, error) {
	if s.deps.WriteSettingsTx == nil {
		return SettingsResult{}, nil
	}
	return s.deps.WriteSettingsTx(tx, changes, actor, reason, cause, undoOf)
}

func (s *Store) undoSettings(revision int64, actor string) (SettingsResult, error) {
	if s.deps.UndoSettings == nil {
		return SettingsResult{}, nil
	}
	return s.deps.UndoSettings(revision, actor)
}

func (s *Store) removeRepoSettingsTx(tx *sql.Tx, node, actor string) (bool, error) {
	if s.deps.RemoveRepoSettingsTx == nil {
		return false, nil
	}
	return s.deps.RemoveRepoSettingsTx(tx, node, actor)
}

func (s *Store) nodeExplicitSettings(node, level string) (map[string]string, error) {
	if s.deps.NodeExplicitSettings == nil {
		return map[string]string{}, nil
	}
	return s.deps.NodeExplicitSettings(node, level)
}

func (s *Store) endStepTasks(tx *sql.Tx, where string, args ...any) error {
	if s.deps.EndStepTasks == nil {
		return nil
	}
	return s.deps.EndStepTasks(tx, where, args...)
}

// agentViewInputs are the graph and settings snapshot the long agent view
// already read.
type agentViewInputs struct {
	graph protocol.Graph
	snap  settings.Snapshot
}

func (s *Store) agentViewInputs() (agentViewInputs, error) {
	var in agentViewInputs
	var err error
	if in.snap, err = s.settingsSnapshot(); err != nil {
		return in, err
	}
	in.graph, err = s.Graph()
	return in, err
}

func (s *Store) allBarRules() (map[string][]protocol.BarRule, error) {
	if s.deps.AllBarRules == nil {
		return nil, nil
	}
	return s.deps.AllBarRules()
}

func (s *Store) applyLoopsToGraph(g *protocol.Graph) error {
	if s.deps.ApplyLoopsToGraph == nil {
		return nil
	}
	return s.deps.ApplyLoopsToGraph(g)
}

func (s *Store) isReleaseVersion(version string) bool {
	return s.deps.IsReleaseVersion != nil && s.deps.IsReleaseVersion(version)
}

func (s *Store) registeredProjects(name string) ([]protocol.ProjectView, error) {
	if s.deps.RegisteredProjects == nil {
		return nil, nil
	}
	return s.deps.RegisteredProjects(name)
}

func (s *Store) nodeByHostOrID(machine string) (string, error) {
	if s.deps.NodeByHostOrID == nil {
		return "", reject("no node or host named %q", machine)
	}
	return s.deps.NodeByHostOrID(machine)
}

func (s *Store) hostname(nodeID string) string {
	if s.deps.Hostname == nil {
		return ""
	}
	return s.deps.Hostname(nodeID)
}

func (s *Store) sendToCTO(sender, source, body string) (string, bool, error) {
	if s.deps.SendToCTO == nil {
		return "", false, nil
	}
	return s.deps.SendToCTO(sender, source, body)
}

func (s *Store) projects(name string) ([]protocol.ProjectView, error) {
	if s.deps.Projects == nil {
		return nil, nil
	}
	return s.deps.Projects(name)
}

func (s *Store) projectLocations(name string) ([]protocol.ProjectView, error) {
	if s.deps.ProjectLocations == nil {
		return nil, nil
	}
	return s.deps.ProjectLocations(name)
}

func (s *Store) agents(f protocol.QueryAgents) ([]protocol.AgentView, error) {
	if s.deps.Agents == nil {
		return nil, nil
	}
	return s.deps.Agents(f)
}

func (s *Store) agentsBase(f protocol.QueryAgents) ([]protocol.AgentView, error) {
	if s.deps.AgentsBase == nil {
		return nil, nil
	}
	return s.deps.AgentsBase(f)
}

func (s *Store) agent(sessionID string) (protocol.AgentView, bool, error) {
	if s.deps.Agent == nil {
		return protocol.AgentView{}, false, nil
	}
	return s.deps.Agent(sessionID)
}

func (s *Store) ctoSessionID() (string, error) {
	if s.deps.CTOSessionID == nil {
		return "", nil
	}
	return s.deps.CTOSessionID()
}

func (s *Store) resolveSessionContext(session string) (SessionContext, error) {
	if s.deps.ResolveSessionContext == nil {
		return SessionContext{}, nil
	}
	return s.deps.ResolveSessionContext(session)
}

func (s *Store) resolveRoleAddress(q Querier, recipient string) (string, bool, error) {
	if s.deps.ResolveRoleAddress == nil {
		return "", false, nil
	}
	return s.deps.ResolveRoleAddress(q, recipient)
}

// FirstNonEmpty returns the first value that is not empty.
func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *Store) addBotGraph(g *protocol.Graph, byRef map[protocol.GraphRef]*protocol.Node) error {
	if s.deps.AddBotGraph == nil {
		return nil
	}
	return s.deps.AddBotGraph(g, byRef)
}

func (s *Store) graphProjectRoot(root string) bool {
	if s.deps.GraphProjectRoot != nil && !s.deps.GraphProjectRoot(root) {
		return false
	}
	parts := strings.Split(strings.Trim(root, "/"), "/")
	return len(parts) != 2 || (parts[0] != "home" && parts[0] != "Users")
}

// tempRoots is the list of folders that hold no project.
func (s *Store) tempRoots() []string {
	if s.deps.TempRoots != nil {
		return s.deps.TempRoots()
	}
	return []string{os.TempDir()}
}

const (
	// graphRefGateKey is "1" once the typed Graph is on.
	graphRefGateKey = "graph_ref_gate"
)

// graphRefGateSQL is a scalar subquery for SQL that tests the gate: '1' when on.
const graphRefGateSQL = `(SELECT value FROM gateway_state WHERE key='` + graphRefGateKey + `')`

// StateGet returns the value of key, and false when it is not set.
func StateGet(q interface{ QueryRow(string, ...any) *sql.Row }, key string) (string, bool, error) {
	var v string
	err := q.QueryRow(`SELECT value FROM gateway_state WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// StateSet writes key. updatedAt is a Unix nanosecond stamp.
func StateSet(q interface {
	Exec(string, ...any) (sql.Result, error)
}, key, value string, updatedAt int64) error {
	_, err := q.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, updatedAt)
	return err
}

// GraphRefGateOn says whether the typed Graph cutover is on. A missing row is off.
func GraphRefGateOn(q interface{ QueryRow(string, ...any) *sql.Row }) (bool, error) {
	v, _, err := StateGet(q, graphRefGateKey)
	return v == "1", err
}

// LegacyNodeSettingKey is the setting_values key of a node setting that the
// node settings door does not write any more.
func LegacyNodeSettingKey(setting string) string { return "node_setting." + setting }

// TableUnion joins lists of table names into one sorted list without repeats.
func TableUnion(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, t := range l {
			t = strings.ToLower(t)
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	sort.Strings(out)
	return out
}

// CopyOf returns a copy of v that shares no slice, map or pointer with it.
func CopyOf[T any](v T) T {
	src := reflect.ValueOf(&v).Elem()
	DeepCopyValue(src)
	return v
}

// DeepCopyValue replaces the references inside v with copies, in place.
func DeepCopyValue(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			n := reflect.New(v.Type().Elem())
			n.Elem().Set(v.Elem())
			DeepCopyValue(n.Elem())
			v.Set(n)
		}
	case reflect.Slice:
		if !v.IsNil() {
			n := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
			reflect.Copy(n, v)
			for i := 0; i < n.Len(); i++ {
				DeepCopyValue(n.Index(i))
			}
			v.Set(n)
		}
	case reflect.Map:
		if !v.IsNil() {
			n := reflect.MakeMapWithSize(v.Type(), v.Len())
			for it := v.MapRange(); it.Next(); {
				e := reflect.New(v.Type().Elem()).Elem()
				e.Set(it.Value())
				DeepCopyValue(e)
				n.SetMapIndex(it.Key(), e)
			}
			v.Set(n)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if f := v.Field(i); f.CanSet() {
				DeepCopyValue(f)
			}
		}
	case reflect.Interface:
		if !v.IsNil() {
			e := reflect.New(v.Elem().Type()).Elem()
			e.Set(v.Elem())
			DeepCopyValue(e)
			v.Set(e)
		}
	}
}

// orgPairs reads two columns into a map, the same helper the org tree uses.
func orgPairs(q Querier, query string, args ...any) (map[string]string, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// RepoTopAgentOfSQL is the lead of the Repo named by a SQL expression. A NULL
// lead_agent_id follows the owner; an empty string is a cleared lead; any other
// value is the lead.
func RepoTopAgentOfSQL(repo string) string {
	return `COALESCE((SELECT lead_agent_id FROM repos lr WHERE lr.id=` + repo + `),'')`
}

var repoTopAgentExpr = RepoTopAgentOfSQL("repos.id")

// StoredLead is the lead_agent_id value of a lead write. A cleared lead (nil)
// is stored as NULL.
func StoredLead(lead any) any {
	s, _ := lead.(string)
	if s == "" {
		return nil
	}
	return s
}

// LiveAgentTx says why an Agent cannot be a lead.
func LiveAgentTx(tx *sql.Tx, id string) error {
	ref := protocol.GraphRef{Kind: "agent", ID: id}
	if err := ref.Validate(); err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return reject("unknown or inactive agent endpoint")
	}
	return nil
}

// RefuseBotLead stops a bot or a merger from becoming the owner or lead of a
// Repo.
func RefuseBotLead(tx *sql.Tx, agent string) error {
	var role string
	if err := tx.QueryRow(`SELECT COALESCE((SELECT role FROM agents WHERE id=? AND role IN ('bot','merger')),'')`, agent).Scan(&role); err != nil {
		return err
	}
	if role != "" {
		return reject("a %s can never be a Repo lead", role)
	}
	return nil
}

// errCallsEdge is the answer to any edit of a "calls" edge.
var errCallsEdge = reject("a calls edge comes from the bot's grants; change the grant in Connected apps")

const ReportsToRefusal = "the org tree follows Repo leads (decision 0205): a Repo's lead reports to the CTO, and every other session of the Repo to its lead. Change who leads a Repo with lead_set."

func BoolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SettingsActor says whether the actor may write a setting at all.
func SettingsActor(actor string) bool {
	switch actor {
	case "owner", "cto", protocol.CTOOwnerWordsActor:
		return true
	}
	return false
}

func ActorAllowed(actor, kind string) bool {
	if !SettingsActor(actor) {
		return false
	}
	return actor == "owner" || actor == "cto" || actor == protocol.CTOOwnerWordsActor || kind == "advice"
}

// The settings revision is the newest revision in setting_history.
func BumpSettingsRevision(tx *sql.Tx) error {
	_, err := tx.Exec(`INSERT INTO setting_history(revision,seq,key,level,scope,item,old_value,new_value,actor,reason,cause,at)
		SELECT COALESCE(MAX(revision),0)+1,0,'revision','network','network','',NULL,'"bump"','agent-net','settings revision','cutover',? FROM setting_history`, time.Now().UnixNano())
	return err
}

func SettingsRevision(q RowQuerier) (rev int64, err error) {
	err = q.QueryRow(`SELECT COALESCE(MAX(revision),0) FROM setting_history`).Scan(&rev)
	return rev, err
}

// settingsTables are the tables the settings snapshot reads.
var settingsTables = []string{"setting_history", "setting_values", "charter_values", "graph_edges",
	"repos.id", "repos.lead_agent_id", "agents.id"}

// loopTables are the tables the loop read reads.
var loopTables = []string{"setting_values", "agent_loops"}

// agentListTables are the tables the agent list reads.
var agentListTables = []string{"sessions", "nodes.id", "nodes.hostname", "apps",
	"worker_assessments", "agents", "node_scopes", "repos", "setting_values",
	"messages", "gateway_state"}

var deliveryNodeKeys = map[string]string{
	protocol.SettingWorkerSandbox:    "workers.sandbox_level",
	protocol.SettingTestsBeforeMerge: "delivery.tests_before_merge",
	protocol.SettingMergeAuthority:   "delivery.merge_authority",
	protocol.SettingJudgeConsumers:   "charter.judge_consumers",
	protocol.SettingDeployRule:       "delivery.deploy_rule",
	protocol.SettingAutonomy:         "charter.autonomy_mode",
	protocol.SettingWakeOnMessage:    "charter.wake_on_message",
	protocol.SettingLoopEvery:        "loop.every",
	protocol.SettingLoopPrompt:       "loop.prompt",
	protocol.SettingLoopMode:         "loop.mode",
	protocol.SettingLoopPlan:         "loop.plan",
}

// DeliveryValue reads one delivery setting as a string.
func DeliveryValue(snap settings.Snapshot, key, repo string) (string, error) {
	e, err := snap.Resolve(key, settings.Where{Repo: repo})
	if err != nil {
		return "", err
	}
	var result string
	if err = json.Unmarshal(e.Value, &result); err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	return result, nil
}

// NodeEffectiveSettings overlays effective values so legacy graph consumers get
// the same rules even when the source is now a network setting.
func NodeEffectiveSettings(snap settings.Snapshot, name, maturity string, existing map[string]string) map[string]string {
	if existing == nil {
		existing = map[string]string{}
	}
	defaults := protocol.DefaultsForMaturity(maturity)
	base := map[string]string{protocol.SettingTestsBeforeMerge: defaults.TestsBeforeMerge, protocol.SettingMergeAuthority: defaults.MergeAuthority, protocol.SettingJudgeConsumers: defaults.JudgeConsumers, protocol.SettingDeployRule: defaults.DeployRule, protocol.SettingAutonomy: protocol.AutonomyOff, protocol.SettingWakeOnMessage: protocol.WakeOnMessageOn, protocol.SettingWorkerSandbox: defaults.WorkerSandbox, protocol.SettingLoopEvery: "0s", protocol.SettingLoopPrompt: "", protocol.SettingLoopMode: protocol.LoopModeAlways, protocol.SettingLoopPlan: ""}
	for old, key := range deliveryNodeKeys {
		e, err := snap.Resolve(key, settings.Where{Repo: name})
		if err != nil {
			continue
		}
		var value string
		if json.Unmarshal(e.Value, &value) != nil {
			continue
		}
		if _, explicit := existing[old]; explicit || value != base[old] {
			existing[old] = value
		}
	}
	return existing
}
