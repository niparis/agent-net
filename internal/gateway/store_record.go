package gateway

import (
	"context"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
	dbmessages "github.com/niparis/agent-net/internal/db/messages"
	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/temppath"
)

// ---- projects ----

// Projects lists the known projects, one row per machine and folder: the
// registered ones (see store_projects.go) merged with the project folders of
// the stored sessions. Source says which of the two a row comes from.
func (s *Store) Projects(name string) ([]protocol.ProjectView, error) {
	return s.projectsCtx(context.Background(), name)
}

// projectsCtx is Projects inside a read that ctx records.
func (s *Store) projectsCtx(ctx context.Context, name string) ([]protocol.ProjectView, error) {
	key := "projects|" + strings.ToLower(name)
	v, err := s.readRecorded(ctx, key, false, func(ctx context.Context) (any, error) {
		return s.projectsReadCtx(ctx, name)
	})
	if err != nil {
		return nil, err
	}
	return copyOf(v.([]protocol.ProjectView)), nil
}

func (s *Store) projectsReadCtx(ctx context.Context, name string) ([]protocol.ProjectView, error) {
	out, err := s.projectsMergedCtx(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	perms, err := s.workerPermissionReaderCtx(ctx)
	if err != nil {
		return nil, err
	}
	display, err := s.projectDisplayNamesCtx(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].DisplayName = display[out[i].Name]
		out[i].Permissions, err = perms.permissions(out[i].Name)
		if err != nil {
			return nil, err
		}
	}
	sortProjects(out)
	return out, nil
}

// projectLocations is Projects without the display name and the worker
// permissions of each project: the same projects in the same order, with
// their name, machine and folder. The permissions of each project need the
// settings, which a caller that only places projects does not use.
func (s *Store) projectLocations(name string) ([]protocol.ProjectView, error) {
	key := "project_locations|" + strings.ToLower(name)
	v, err := s.readRecorded(context.Background(), key, false, func(ctx context.Context) (any, error) {
		out, err := s.projectsMergedCtx(ctx, name)
		if err != nil {
			return nil, err
		}
		sortProjects(out)
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	return copyOf(v.([]protocol.ProjectView)), nil
}

// projectsMerged joins the seen and the registered projects, unsorted and
// without display names and permissions.
func (s *Store) projectsMerged(name string) ([]protocol.ProjectView, error) {
	return s.projectsMergedCtx(context.Background(), name)
}

func (s *Store) projectsMergedCtx(ctx context.Context, name string) ([]protocol.ProjectView, error) {
	seen, err := s.seenProjectsCtx(ctx, name)
	if err != nil {
		return nil, err
	}
	reg, err := s.registeredProjectsCtx(ctx, name)
	if err != nil {
		return nil, err
	}
	type key struct{ node, path string }
	byKey := map[key]int{}
	out := make([]protocol.ProjectView, 0, len(seen)+len(reg))
	for _, p := range seen {
		p.Source = protocol.SourceSeen
		byKey[key{p.NodeID, p.Path}] = len(out)
		out = append(out, p)
	}
	for _, r := range reg {
		i, ok := byKey[key{r.NodeID, r.Path}]
		if !ok {
			out = append(out, r)
			continue
		}
		p := &out[i]
		p.Source, p.Name = protocol.SourceBoth, r.Name
		p.DefaultBranch, p.AddedBy, p.AddedAt, p.CheckedAt = r.DefaultBranch, r.AddedBy, r.AddedAt, r.CheckedAt
		if p.Remote == "" {
			p.Remote = r.Remote
		}
	}
	return out, nil
}

func sortProjects(out []protocol.ProjectView) {
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !strings.EqualFold(a.Name, b.Name) {
			return strings.ToLower(a.Name) < strings.ToLower(b.Name)
		}
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.Path < b.Path
	})
}

// seenProjects lists the project folders of the stored sessions, one row per
// machine and folder. The folder is the repository root, or the session's
// working folder when it is not in a repository. Sessions from daemons that
// send no repository info are grouped by working folder and named after it.
// name, when set, keeps only projects with that name (case-insensitive).
func (s *Store) seenProjects(name string) ([]protocol.ProjectView, error) {
	return s.seenProjectsCtx(context.Background(), name)
}

func (s *Store) seenProjectsCtx(ctx context.Context, name string) ([]protocol.ProjectView, error) {
	rows, err := dbsessions.On(storedb.ForRead(ctx, s.db)).SeenSessionFolders(ctx)
	if err != nil {
		return nil, err
	}
	type key struct{ node, path string }
	byKey := map[key]*protocol.ProjectView{}
	harness := map[key]map[string]bool{}
	var order []key
	for _, row := range rows {
		node, host, h, cwd := row.NodeID, row.Hostname, row.Harness, row.Cwd
		root, project, remote, worktree := row.RepoRoot, row.RepoProject, row.RepoRemote, row.RepoWorktree
		online, noProject, seen := int(row.Online), int(row.NoProject), row.LastSeen
		path := root
		if path == "" {
			path = cwd
		}
		if path == "" {
			continue
		}
		// A temporary folder is not a project. The daemon marks some of them;
		// for the older records, and for a daemon that did not know the folder,
		// the path is enough.
		if noProject != 0 || temppath.Under(path, s.tempRoots()) {
			continue
		}
		if project == "" {
			project = filepath.Base(path)
		}
		if name != "" && !strings.EqualFold(project, name) {
			continue
		}
		k := key{node, path}
		p := byKey[k]
		if p == nil {
			// Rows come newest first, so the first one has the newest remote.
			p = &protocol.ProjectView{Name: project, NodeID: node, Hostname: host, Path: path, Remote: remote,
				LastSeen: seen / int64(time.Second)}
			byKey[k] = p
			harness[k] = map[string]bool{}
			order = append(order, k)
		}
		if p.Remote == "" {
			p.Remote = remote
		}
		if worktree != "" && worktree != path && !contains(p.Worktrees, worktree) {
			p.Worktrees = append(p.Worktrees, worktree)
		}
		p.Sessions++
		if online == 1 {
			p.Online++
		}
		harness[k][h] = true
	}
	out := make([]protocol.ProjectView, 0, len(order))
	for _, k := range order {
		p := byKey[k]
		for h := range harness[k] {
			p.Harnesses = append(p.Harnesses, h)
		}
		sort.Strings(p.Harnesses)
		sort.Strings(p.Worktrees)
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !strings.EqualFold(a.Name, b.Name) {
			return strings.ToLower(a.Name) < strings.ToLower(b.Name)
		}
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.Path < b.Path
	})
	return out, nil
}

// ---- events ----

// EventFilter selects events. Empty fields match everything.
type EventFilter struct {
	// Node is a node ID or a host name. It matches events of the node, of its
	// sessions and of messages to or from them.
	Node string
	// Session matches events of the session and of messages to or from it.
	Session string
	// Kind matches exactly, or as a prefix up to a dot: "msg" matches
	// "msg.stored" and "msg.failed".
	Kind string
	// Since keeps events at or after this time.
	Since time.Time
	// AfterID keeps events with a larger ID. Results are then oldest first and
	// the first Limit are returned (this is what follow mode uses).
	AfterID int64
	// Limit is the number of events. Default 100, at most 1000. Without
	// AfterID the newest Limit events are returned.
	Limit int
}

// QueryEvents returns audit records, oldest first.
func (s *Store) QueryEvents(f EventFilter) ([]protocol.Event, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	if f.Limit > 1000 {
		f.Limit = 1000
	}
	q := dbnodes.EventQuery{Session: f.Session, Kind: f.Kind, AfterID: f.AfterID, Limit: f.Limit}
	if f.Node != "" {
		ids, err := s.nodeIDs(f.Node)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return []protocol.Event{}, nil
		}
		q.NodeIDs = ids
	}
	if !f.Since.IsZero() {
		// UnixNano overflows outside the years 1678 to 2262.
		ns := f.Since.UnixNano()
		switch {
		case f.Since.Year() > 2200:
			ns = math.MaxInt64
		case f.Since.Year() < 1700:
			ns = 0
		}
		q.Since = &ns
	}
	return dbnodes.QueryEvents(s.db, q)
}

// Feed limits.
const (
	DefaultFeedLimit = 100
	MaxFeedLimit     = 500
	maxFeedDetail    = 200
)

// feedKinds are the event kinds any node may read, as prefixes up to a dot.
// MCP events and enrollment events are left out.
var feedKinds = []string{"msg", "session", "node", "worker"}

// FeedEvents returns the events any node may read, oldest first. It is the
// admin events table without bodies, MCP records and addresses: messages are
// named by ID, both ends and type only. With afterID 0 it returns the newest
// limit events; otherwise the first limit events after afterID.
func (s *Store) FeedEvents(afterID int64, limit int) ([]protocol.FeedEvent, error) {
	return s.feedEventsBefore(afterID, 0, limit)
}

func (s *Store) feedEventsBefore(afterID, beforeID int64, limit int) ([]protocol.FeedEvent, error) {
	if limit <= 0 {
		limit = DefaultFeedLimit
	}
	if limit > MaxFeedLimit {
		limit = MaxFeedLimit
	}
	out, err := dbnodes.FeedEvents(s.db, dbnodes.FeedQuery{Kinds: feedKinds, AfterID: afterID, BeforeID: beforeID, Limit: limit})
	if err != nil {
		return nil, err
	}
	for i := range out {
		e := &out[i]
		if e.Kind == "node.connected" {
			e.Detail = "" // the address of the machine
		}
		if len(e.Detail) > maxFeedDetail {
			e.Detail = strings.ToValidUTF8(e.Detail[:maxFeedDetail], "")
		}
	}
	return out, nil
}

// nodeIDs resolves a node ID or host name to node IDs.
func (s *Store) nodeIDs(idOrHost string) ([]string, error) {
	return dbnodes.On(s.db).NodeIDsByIDOrHostname(stmtCtx, idOrHost)
}

// ---- retention ----

// Default retention periods. A period of 0 keeps the data for ever.
const (
	// DefaultKeepMessages is 0: messages (with their bodies) and delivery
	// rows are kept until they are deleted by hand.
	DefaultKeepMessages = 0
	DefaultKeepEvents   = 90 * 24 * time.Hour
	DefaultKeepSessions = 30 * 24 * time.Hour
	// DefaultKeepWorkerRuns is 0: the worker runs behind the model track
	// record are kept for ever (decision 0022). protocol.TrackRecordDays is
	// only the read window of the track record and the calibration.
	DefaultKeepWorkerRuns = 0
)

// Retention says how long the gateway keeps data. A zero period keeps it for ever.
type Retention struct {
	// Messages covers message rows (with their bodies) and delivery rows.
	Messages time.Duration
	// Events covers the audit events.
	Events time.Duration
	// Sessions covers sessions that are offline: they go when they were last
	// seen longer ago than this.
	Sessions time.Duration
	// WorkerRuns covers the worker runs behind the model track record.
	WorkerRuns time.Duration
}

// DefaultRetention is what `agent-net gateway` uses.
func DefaultRetention() Retention {
	return Retention{Messages: DefaultKeepMessages, Events: DefaultKeepEvents, Sessions: DefaultKeepSessions,
		WorkerRuns: DefaultKeepWorkerRuns}
}

// PruneResult counts the rows a Prune deleted.
type PruneResult struct {
	Messages, Deliveries, Events, Sessions, WorkerRuns int
}

func (r PruneResult) Any() bool {
	return r.Messages+r.Deliveries+r.Events+r.Sessions+r.WorkerRuns > 0
}

// Prune deletes data older than the retention periods. It records a
// "retention" event when it deleted anything.
func (s *Store) Prune(r Retention) (PruneResult, error) {
	var res PruneResult
	now := s.now()
	if r.Messages > 0 {
		cut := now.Add(-r.Messages).UnixNano()
		n, err := dbmessages.PruneDeliveries(s.db, cut)
		if err != nil {
			return res, err
		}
		res.Deliveries += int(n)
		if n, err = dbmessages.PruneMessages(s.db, cut); err != nil {
			return res, err
		}
		res.Messages += int(n)
	}
	if r.Sessions > 0 {
		cut := now.Add(-r.Sessions).UnixNano()
		tx, err := s.db.Begin()
		if err != nil {
			return res, err
		}
		defer tx.Rollback()
		before, err := mergerRegistrations(tx)
		if err != nil {
			return res, err
		}
		result, err := dbsessions.On(tx).DeleteAgedSessions(stmtCtx, dbsessions.DeleteAgedSessionsParams{OwnerUsedAt: cut, LastActive: cut, LastSeen: cut})
		if err != nil {
			return res, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return res, err
		}
		res.Sessions += int(n)
		changed, err := bumpRemovedMerger(tx, before)
		if err != nil {
			return res, err
		}
		if err := tx.Commit(); err != nil {
			return res, err
		}
		if changed {
			s.settingsNotify()
		}
	}
	if r.Events > 0 {
		n, err := dbnodes.On(s.db).DeleteEventsBefore(stmtCtx, now.Add(-r.Events).UnixNano())
		if err != nil {
			return res, err
		}
		res.Events += int(n)
	}
	if r.WorkerRuns > 0 {
		n, err := dbworkers.New(s.db).DeleteRunsEndedBefore(stmtCtx, now.Add(-r.WorkerRuns).Unix())
		if err != nil {
			return res, err
		}
		res.WorkerRuns += int(n)
	}
	if res.WorkerRuns > 0 {
		if err := s.refreshPicker(); err != nil {
			return res, err
		}
	}
	if res.Any() {
		detail := strings.TrimPrefix(pairs("messages", res.Messages, "deliveries", res.Deliveries,
			"events", res.Events, "sessions", res.Sessions, "worker_runs", res.WorkerRuns), " ")
		s.Event("retention", "", "", "", detail)
		s.logf("retention", "messages", res.Messages, "deliveries", res.Deliveries,
			"events", res.Events, "sessions", res.Sessions, "worker_runs", res.WorkerRuns)
	}
	// TUI hidden preferences have their own fixed 30-day ended-session TTL,
	// independent of whether session rows are retained longer.
	if _, err := s.HiddenItems(); err != nil {
		return res, err
	}
	return res, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ModelUsage counts the sessions of a harness on a node that ran each model
// and were seen within the last window. A resolved model name prefers the one
// the machine uses most (protocol.ResolveModel).
func (s *Store) ModelUsage(nodeID, harness string, window time.Duration) (map[string]int, error) {
	rows, err := dbsessions.On(s.db).ModelUsage(stmtCtx, dbsessions.ModelUsageParams{NodeID: nodeID, Harness: harness, LastSeen: s.now().Add(-window).UnixNano()})
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, r := range rows {
		out[r.Model] = int(r.N)
	}
	return out, nil
}

// RecordModelFailure notes that a worker on a node failed on a model call
// (provider, billing or auth error). ResolveModel ranks the model last for
// protocol.ModelFailureHours.
func (s *Store) RecordModelFailure(nodeID, harness, model string, failure ...string) error {
	if model == "" {
		return nil
	}
	var authAt int64
	for _, detail := range failure {
		if protocol.ModelAuthFailure(detail) {
			authAt = s.now().UnixNano()
		}
	}
	return dbworkers.New(s.db).RecordModelFailure(stmtCtx, dbworkers.RecordModelFailureParams{
		NodeID: nodeID, Harness: harness, Model: model, At: s.now().UnixNano(), AuthAt: authAt})
}

// RecordModelAuthFailure preserves sign-in blocking without a model failure penalty.
func (s *Store) RecordModelAuthFailure(nodeID, harness, model string) error {
	return dbworkers.New(s.db).RecordModelAuthFailure(stmtCtx, dbworkers.RecordModelAuthFailureParams{
		NodeID: nodeID, Harness: harness, Model: model, AuthAt: s.now().UnixNano()})
}

// RecordQuotaBlock notes that a worker run on a node reported a window of a
// provider out of quota (an empty WindowID means the whole provider) until
// b.Until. A later report for the same window replaces the earlier one.
func (s *Store) RecordQuotaBlock(nodeID string, b protocol.QuotaBlock, detail string) error {
	if len(detail) > 300 {
		detail = detail[:300]
	}
	return dbworkers.New(s.db).RecordQuotaBlock(stmtCtx, dbworkers.RecordQuotaBlockParams{
		NodeID: nodeID, Provider: b.Provider, WindowID: b.WindowID, WindowLabel: b.WindowLabel,
		ResetsAt: b.Until.Unix(), Detail: detail, At: s.now().Unix()})
}

// QuotaBlocks returns the quota blocks of a node that are in force now.
func (s *Store) QuotaBlocks(nodeID string) ([]protocol.QuotaBlock, error) {
	rows, err := dbworkers.New(s.db).NodeQuotaBlocks(stmtCtx, dbworkers.NodeQuotaBlocksParams{NodeID: nodeID, ResetsAt: s.now().Unix()})
	if err != nil {
		return nil, err
	}
	var out []protocol.QuotaBlock
	for _, r := range rows {
		out = append(out, protocol.QuotaBlock{Provider: r.Provider, WindowID: r.WindowID, WindowLabel: r.WindowLabel,
			Until: time.Unix(r.ResetsAt, 0), Recorded: time.Unix(r.At, 0)})
	}
	return out, nil
}

// FailedModels returns the models of a harness on a node that failed a worker
// within protocol.ModelFailureHours, and when each last failed.
func (s *Store) FailedModels(nodeID, harness string) (map[string]time.Time, error) {
	rows, err := dbworkers.New(s.db).FailedModelTimes(stmtCtx, dbworkers.FailedModelTimesParams{
		NodeID: nodeID, Harness: harness, At: s.now().Add(-protocol.ModelFailureHours * time.Hour).UnixNano()})
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for _, r := range rows {
		out[r.Model] = time.Unix(0, r.At)
	}
	return out, nil
}

// RecordModelSuccess notes that a worker on a node finished successfully
// (a hand-back with status done) on a model. ResolveModelRanked ranks that
// model first for protocol.ModelSuccessDays.
func (s *Store) RecordModelSuccess(nodeID, harness, model string) error {
	if model == "" {
		return nil
	}
	return dbworkers.New(s.db).RecordModelSuccess(stmtCtx, dbworkers.RecordModelSuccessParams{
		NodeID: nodeID, Harness: harness, Model: model, SuccessAt: s.now().UnixNano()})
}

// SucceededModels returns the models of a harness on a node that finished a
// worker successfully within protocol.ModelSuccessDays, and when each last
// did.
func (s *Store) SucceededModels(nodeID, harness string) (map[string]time.Time, error) {
	rows, err := dbworkers.New(s.db).SucceededModelTimes(stmtCtx, dbworkers.SucceededModelTimesParams{
		NodeID: nodeID, Harness: harness, SuccessAt: s.now().Add(-protocol.ModelSuccessDays * 24 * time.Hour).UnixNano()})
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for _, r := range rows {
		out[r.Model] = time.Unix(0, r.SuccessAt)
	}
	return out, nil
}

// failedSet is the model IDs of a FailedModels result, as the ranked
// resolvers take them.
func failedSet(m map[string]time.Time) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// ModelAuthBlocked keeps provider auth failures separate from temporary model
// ranking failures. Only a later success on that harness and provider clears one.
func (s *Store) ModelAuthBlocked(nodeID, harness, model string) (bool, error) {
	idx, err := s.modelAuthIndex(nodeID, harness)
	if err != nil {
		return false, err
	}
	return idx.blocked(model), nil
}

// authIndex holds the newest auth failure and the newest success of a
// machine's harness, per provider. One read answers every model of it.
type authIndex struct {
	harness           string
	failed, succeeded map[string]int64
}

func (s *Store) modelAuthIndex(nodeID, harness string) (authIndex, error) {
	idx := authIndex{harness: harness, failed: map[string]int64{}, succeeded: map[string]int64{}}
	rows, err := dbworkers.New(s.db).ModelAuthRows(stmtCtx, dbworkers.ModelAuthRowsParams{NodeID: nodeID, Harness: harness})
	if err != nil {
		return idx, err
	}
	for _, r := range rows {
		provider := protocol.ProfileProvider(harness, r.Model)
		if r.SuccessAt > idx.succeeded[provider] {
			idx.succeeded[provider] = r.SuccessAt
		}
		if r.AuthAt > idx.failed[provider] {
			idx.failed[provider] = r.AuthAt
		}
	}
	return idx, nil
}

func (a authIndex) blocked(model string) bool {
	provider := protocol.ProfileProvider(a.harness, model)
	failed := a.failed[provider]
	return failed > 0 && failed >= a.succeeded[provider]
}
