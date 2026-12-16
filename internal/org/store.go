// Package org holds the org graph, charter, lifecycle and agent-scope store:
// the records, their charters, the edges between them and the history of each
// write. The statements live in internal/db/org; the gateway supplies the calls
// that reach past the store, such as the settings store and the graph's read
// cache.
package org

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
	dborg "github.com/niparis/agent-net/internal/db/org"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// DB is the database a Store reads and writes. It also offers the fixed-shape
// org queries of internal/db/org, which sqlc generated from the real schema.
type DB interface {
	dborg.DBTX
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
	Changed bool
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

	SettingsNotify       func()
	RefreshDeliveryTasks func()
	CharterWrote         func(err error) error
	// ReadThrough keeps a read until something it read is written: the load
	// runs every statement with the context it is given.
	ReadThrough func(ctx context.Context, key string, timed bool, load func(context.Context) (any, error)) (any, error)

	SettingsSnapshot     func(ctx context.Context) (settings.Snapshot, error)
	WriteSettingsTx      func(tx *sql.Tx, changes []SettingsChange, actor string) (SettingsResult, error)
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

	ApplyLoopsToGraph     func(ctx context.Context, g *protocol.Graph) error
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
	// ctx is set on the view ForRead makes, which lives for one read.
	ctx context.Context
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

// ForRead is the store as one kept read sees it: its statements, and the reads
// it asks the gateway for, are recorded by the read recorder of ctx.
func (s *Store) ForRead(ctx context.Context) *Store {
	return &Store{db: storedb.ForRead(ctx, s.db), deps: s.deps, graphRefsOn: s.graphRefsOn, repoFolded: s.repoFolded, ctx: ctx}
}

func (s *Store) context() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// q is the fixed-shape org statements over the store's database.
func (s *Store) q() *dborg.Queries { return dborg.New(s.db) }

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

func (s *Store) charterWrote(err error) error {
	if s.deps.CharterWrote != nil {
		return s.deps.CharterWrote(err)
	}
	return err
}

func (s *Store) readThrough(key string, load func(context.Context) (any, error)) (any, error) {
	if s.deps.ReadThrough == nil {
		return load(s.context())
	}
	return s.deps.ReadThrough(s.context(), key, false, load)
}

func (s *Store) settingsSnapshot() (settings.Snapshot, error) {
	if s.deps.SettingsSnapshot == nil {
		return settings.Snapshot{}, nil
	}
	return s.deps.SettingsSnapshot(s.context())
}

func (s *Store) writeSettings(tx *sql.Tx, changes []SettingsChange, actor string) (SettingsResult, error) {
	if s.deps.WriteSettingsTx == nil {
		return SettingsResult{}, nil
	}
	return s.deps.WriteSettingsTx(tx, changes, actor)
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

func (s *Store) applyLoopsToGraph(g *protocol.Graph) error {
	if s.deps.ApplyLoopsToGraph == nil {
		return nil
	}
	return s.deps.ApplyLoopsToGraph(s.context(), g)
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

// StateGet returns the value of key, and false when it is not set.
func StateGet(q dborg.RowQueryer, key string) (string, bool, error) {
	return dborg.StateValue(q, key)
}

// StateSet writes key. updatedAt is a Unix nanosecond stamp.
func StateSet(q dborg.Execer, key, value string, updatedAt int64) error {
	return dborg.PutState(q, key, value, updatedAt)
}

// GraphRefGateOn says whether the typed Graph cutover is on. A missing row is off.
func GraphRefGateOn(q dborg.RowQueryer) (bool, error) {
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

// CopyOf returns a copy of v that shares no slice, map or pointer with it. A
// type with its own Clone is copied by it, which is much faster than reflect.
func CopyOf[T any](v T) T {
	if c, ok := any(v).(interface{ Clone() T }); ok {
		return c.Clone()
	}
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
	return dborg.Pairs(q, query, args...)
}

// RepoTopAgentOfSQL is the lead of the Repo named by a SQL expression. A NULL
// lead_agent_id follows the owner; an empty string is a cleared lead; any other
// value is the lead.
func RepoTopAgentOfSQL(repo string) string {
	return dborg.RepoTopAgentOfSQL(repo)
}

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
	exists, err := dborg.New(tx).AgentLive(context.Background(), id)
	if err != nil {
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
	role, err := dborg.New(tx).BotOrMergerRole(context.Background(), agent)
	if err != nil {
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

// The first bump of a file that never had one starts at 1. Migration 280 copied
// the last revision of the retired history table into the row.
func BumpSettingsRevision(tx *sql.Tx) error {
	return dborg.New(tx).BumpSettingsRevision(context.Background(), time.Now().UnixNano())
}

func SettingsRevision(q dborg.DBTX) (rev int64, err error) {
	rev, err = dborg.New(q).SettingsRevision(context.Background())
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return rev, err
}

// settingsTables are the tables the settings snapshot reads.
var settingsTables = []string{"gateway_state", "setting_values", "charter_values", "graph_edges",
	"repos.id", "repos.lead_agent_id", "agents.id"}

// loopTables are the tables the loop read reads.
var loopTables = []string{"setting_values", "agent_loops"}

var deliveryNodeKeys = map[string]string{
	protocol.SettingWorkerSandbox: "workers.sandbox_level",
	protocol.SettingAutonomy:      "charter.autonomy_mode",
	protocol.SettingWakeOnMessage: "charter.wake_on_message",
	protocol.SettingLoopEvery:     "loop.every",
	protocol.SettingLoopPrompt:    "loop.prompt",
	protocol.SettingLoopMode:      "loop.mode",
	protocol.SettingLoopPlan:      "loop.plan",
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
func NodeEffectiveSettings(snap settings.Snapshot, name string, existing map[string]string) map[string]string {
	if existing == nil {
		existing = map[string]string{}
	}
	defaults := protocol.DefaultNodeRules()
	base := map[string]string{protocol.SettingAutonomy: protocol.AutonomyOff, protocol.SettingWakeOnMessage: protocol.WakeOnMessageOn, protocol.SettingWorkerSandbox: defaults.WorkerSandbox, protocol.SettingLoopEvery: "0s", protocol.SettingLoopPrompt: "", protocol.SettingLoopMode: protocol.LoopModeAlways, protocol.SettingLoopPlan: ""}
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
