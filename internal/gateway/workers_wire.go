package gateway

// The worker store lives in internal/workers. This file keeps its one store on
// the gateway and forwards the signatures that gateway code and the package's
// tests already use.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/model"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
	"github.com/niparis/agent-net/internal/workers"
)

// pickerState is the test hook of paused_model_test.go: a table set here is
// read before the worker store's own cached table.
type pickerState struct {
	mu    sync.RWMutex
	table *protocol.PickerTable
}

func (p *pickerState) get() *protocol.PickerTable {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.table
}

// workers returns the store, made once with callbacks that read the gateway's
// live fields, so a test hook set after start is still seen.
func (s *Store) workers() *workers.Store {
	s.workersOnce.Do(func() {
		s.workersStore = workers.NewStore(s.db, workers.StoreDeps{
			Now: func() time.Time { return s.now() },
			Logf: func(event string, kv ...any) {
				if s.logf != nil {
					s.logf(event, kv...)
				}
			},
			Settings:   s.SettingsSnapshot,
			SettingsTx: func(tx *sql.Tx) (settings.Snapshot, error) { return s.settingsSnapshotTx(tx) },
			SetOwnerTx: func(tx *sql.Tx, key string, v any, actor string) (bool, error) {
				return s.setOwnerTxWorkers(tx, key, v, actor)
			},
			SettingsNotify: s.settingsNotify,
			ReadThrough: func(key string, tables []string, timed bool, load func() (any, error)) (any, error) {
				return s.readThrough(key, tables, timed, load)
			},
			WorkerLogTables: tableUnion(workers.WorkerLogOwnTables, agentListTables),
			Agents:          s.Agents,
			AgentsBase:      s.agentsBase,
			OpenChangeDiffs: s.openChangeDiffs,
			LookupChangeTx: func(tx *sql.Tx, id string) (protocol.Change, bool, error) {
				return queryChange(tx, `id = ?`, id)
			},
			OrderAbove: func(q workers.Querier, sender, recipient string, now time.Time) (protocol.OrderInfo, bool, error) {
				return orderAbove(q, sender, recipient, now)
			},
			FailedStepsBySession: s.failedStepsBySession,
			WeeklyReleases:       s.weeklyReleases,
			Hostname:             func(nodeID string) string { return s.hostname(nodeID) },
			EventTx: func(tx *sql.Tx, kind, nodeID, sessionID, messageID, detail string) {
				s.event(tx, kind, nodeID, sessionID, messageID, detail)
			},
			Event: s.Event,
		})
	})
	return s.workersStore
}

// setOwnerTxWorkers is the owner write the worker store calls, with its
// refusal mapped to the store's own type.
func (s *Store) setOwnerTxWorkers(tx *sql.Tx, key string, v any, actor string) (bool, error) {
	changed, err := s.setOwnerTx(tx, key, v, actor)
	return changed, toWorkersErr(err)
}

// toWorkersErr turns the gateway's refusal into the worker store's. A
// retryable answer keeps its type, as in wrapWorkersErr.
func toWorkersErr(err error) error {
	var retry protocol.RetryableError
	if errors.As(err, &retry) {
		if retry.Err == nil {
			return err
		}
		return protocol.RetryableError{Err: toWorkersErr(retry.Err)}
	}
	var r Rejection
	if errors.As(err, &r) {
		return workers.Rejection(r.Error())
	}
	return err
}

// wrapWorkersErr turns the worker store's refusal into the gateway's, and
// leaves every other error as it is.
func wrapWorkersErr(err error) error {
	// A retryable answer wraps a refusal too. Keep the type so the caller
	// sees that another call may finish the work, and map the refusal inside
	// it so the gateway still recognizes it as its own.
	var retry protocol.RetryableError
	if errors.As(err, &retry) {
		if retry.Err == nil {
			return err
		}
		return protocol.RetryableError{Err: wrapWorkersErr(retry.Err)}
	}
	// The callers of a start test for these two by identity.
	if errors.Is(err, workers.ErrMachineOffline) {
		return machineOfflineRejection{Rejection(err.Error())}
	}
	if errors.Is(err, workers.ErrNodeGone) {
		return errNodeGone
	}
	var r workers.Rejection
	if errors.As(err, &r) {
		return Rejection(r.Error())
	}
	return err
}

// openChangeDiffs reads the branch and changed files of the open changes in
// one project, from the diff stat stored for the current revision.
func (s *Store) openChangeDiffs(project string) ([]workers.OpenChangeDiff, error) {
	rows, err := s.db.Query(`SELECT c.id, c.branch, COALESCE(st.diff_stat,'')
		FROM delivery_changes c
		LEFT JOIN delivery_revisions st ON st.change_id=c.id AND st.number=c.revision
		WHERE c.project=? AND c.state='open' ORDER BY c.id`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []workers.OpenChangeDiff
	for rows.Next() {
		var id, branch, stat string
		if err := rows.Scan(&id, &branch, &stat); err != nil {
			return nil, err
		}
		paths := protocol.BriefPaths(stat)
		// Diff stats name exact repository paths. A root file is not a
		// caller's ambiguous bare filename, so keep it root-relative.
		for i, file := range paths {
			paths[i] = "/" + strings.TrimPrefix(file, "/")
		}
		if len(paths) == 0 {
			continue
		}
		out = append(out, workers.OpenChangeDiff{Kind: "open change", ID: id, Branch: branch, Paths: paths})
	}
	return out, rows.Err()
}

// failedStepsBySession counts the failed accept, review and test steps of each
// worker session that opened a change.
func (s *Store) failedStepsBySession() (map[string]map[string]int, error) {
	rows, err := s.db.Query(`SELECT json_extract(c.origin, '$.session_id'), e.step, COUNT(*)
		FROM delivery_evidence e JOIN delivery_changes c ON c.id = e.change_id
		WHERE e.result = 'fail' AND e.step IN ('accept', 'review', 'test')
		GROUP BY 1, 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	failed := map[string]map[string]int{}
	for rows.Next() {
		var session *string
		var step string
		var count int
		if err := rows.Scan(&session, &step, &count); err != nil {
			return nil, err
		}
		if session != nil {
			if failed[*session] == nil {
				failed[*session] = map[string]int{}
			}
			failed[*session][step] = count
		}
	}
	return failed, rows.Err()
}

// weeklyReleases reads one tag per release: every change of a release has its
// own evidence row, so the tag is grouped and placed by its first row.
func (s *Store) weeklyReleases(start, end int64) ([]workers.ReleaseTag, error) {
	rows, err := s.db.Query(`
		SELECT json_extract(fields, '$.tag') AS tag, MIN(at)
		FROM delivery_evidence
		WHERE step = 'release' AND json_extract(fields, '$.tag') IS NOT NULL AND json_extract(fields, '$.tag') <> ''
			AND at >= ? AND at < ?
		GROUP BY tag
		ORDER BY MIN(at) ASC`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []workers.ReleaseTag
	for rows.Next() {
		var tag string
		var at int64
		if err := rows.Scan(&tag, &at); err != nil {
			return nil, err
		}
		out = append(out, workers.ReleaseTag{Tag: tag, At: at})
	}
	return out, rows.Err()
}

// The worker SQL and key prefixes are shared with gateway statements.
const (
	OpenRouterModelsURL   = workers.OpenRouterModelsURL
	ProfileCheckTimeout   = workers.ProfileCheckTimeout
	scoresKey             = workers.ScoresKey
	difficultyKey         = workers.DifficultyKey
	workerProvidersKey    = workers.WorkerProvidersKey
	protectedProvidersKey = workers.ProtectedProvidersKey
	workerFloorsKey       = workers.WorkerFloorsKey
	workerProfilesKey     = workers.WorkerProfilesKey
	workerRotationKey     = workers.WorkerRotationKey

	autoDefectVerify = workers.AutoDefectVerify
	autoDefectTest   = workers.AutoDefectTest
	autoDefectFix    = workers.AutoDefectFix
)

var (
	workerLogTables = tableUnion(workers.WorkerLogOwnTables, agentListTables)
	failuresTables  = workers.FailuresTables
	pickerTables    = workers.PickerTables
)

// isProtected is the gateway name of the worker package's protected check,
// which a gateway test calls.
func isProtected(harness, model string, setting protocol.ProtectedProviders) bool {
	return workers.IsProtected(harness, model, setting)
}

// liveModels is the gateway name of the coordinator's live read, which
// toolread and a gateway test call.
func (g *Gateway) liveModels(ctx context.Context, node protocol.NodeView, harness, filter string) (protocol.ModelListResult, error) {
	return g.workers().LiveModels(ctx, node, harness, filter)
}

// The worker store's types, under the names gateway code and tests use.
type (
	workerStart      = workers.WorkerStart
	burnRunRow       = workers.BurnRunRow
	pickerTaskRecord = workers.PickerTaskRecord
	runsSnapshot     = workers.RunsSnapshot
)

func pickerStepCounts(step, result string) bool { return workers.PickerStepCounts(step, result) }
func parseOpenRouterPrices(r io.Reader) ([]protocol.ModelPrice, error) {
	return workers.ParseOpenRouterPrices(r)
}
func isoWeekKey(unix int64) string { return workers.ISOWeekKey(unix) }

// autoDefect is what a gateway test builds; the worker store reads its own
// type.
type autoDefect struct {
	changeID string
	kind     string
	revision int
	worker   string
	severity int
	note     string
	cause    string
	step     string
}

func (s *Store) addAutoDefect(tx *sql.Tx, d autoDefect) (bool, error) {
	return s.workers().AddAutoDefect(tx, workers.AutoDefect{
		ChangeID: d.changeID, Kind: d.kind, Revision: d.revision, Worker: d.worker,
		Severity: d.severity, Note: d.note, Cause: d.cause, Step: d.step,
	})
}

// ---- Store methods used across the gateway ----

func (s *Store) checkWorkerBrief(p protocol.WorkerStartFrame, project string, repo protocol.WorkerBriefRepo) ([]protocol.BriefFlag, error) {
	return s.workers().CheckWorkerBrief(p, project, repo)
}

func (s *Store) runningWorkerBriefs(project string) ([]workers.BriefOverlap, error) {
	return s.workers().RunningWorkerBriefs(project)
}

func (s *Store) fixDefectTx(tx *sql.Tx, fixed string, severity int) (bool, error) {
	recorded, err := s.workers().FixDefectTx(tx, fixed, severity)
	return recorded, wrapWorkersErr(err)
}

func (s *Store) autoDefectFromReport(tx *sql.Tx, c protocol.Change, e protocol.Evidence) (bool, error) {
	return s.workers().AutoDefectFromReport(tx, c, e)
}

func (s *Store) refreshAfterAutoDefect() { s.workers().RefreshAfterAutoDefect() }

func (s *Store) runsSnapshot() (*runsSnapshot, error) { return s.workers().RunsSnapshot() }

func (s *Store) setWorkerRunCause(session, cause string) error {
	return s.workers().SetWorkerRunCause(session, cause)
}

func (s *Store) noteReworkCauseTx(tx *sql.Tx, c protocol.Change, e protocol.Evidence) error {
	return s.workers().NoteReworkCauseTx(tx, c, e)
}

func (s *Store) startDoneForSession(sessionID string) []string {
	return s.workers().StartDoneForSession(sessionID)
}

func (s *Store) trackWorkerStart(ref, nodeID, owner, project, harness, permissions string, done ...[]string) error {
	return s.workers().TrackWorkerStartDone(ref, nodeID, owner, project, harness, permissions, done...)
}

func (s *Store) verifyStart(nodeID, ref, owner, sessionID string) (bool, error) {
	ok, err := s.workers().VerifyStart(nodeID, ref, owner, sessionID)
	return ok, wrapWorkersErr(err)
}

func (s *Store) verifyStartNode(nodeID, ref, owner string) error {
	return wrapWorkersErr(s.workers().VerifyStartNode(nodeID, ref, owner))
}

func (s *Store) claimStart(nodeID, ref string) (bool, error) {
	return s.workers().ClaimStart(nodeID, ref)
}

func (s *Store) closeStart(nodeID, ref, sessionID string) error {
	return s.workers().CloseStart(nodeID, ref, sessionID)
}

func (s *Store) abandonStart(nodeID, ref string) error { return s.workers().AbandonStart(nodeID, ref) }

func (s *Store) authorizeWorkerTask(senderNode string, p protocol.MsgSend) (bool, error) {
	return s.workers().AuthorizeWorkerTask(senderNode, p)
}

func (s *Store) resetStartingStarts() error { return wrapWorkersErr(s.workers().ResetStartingStarts()) }

func (s *Store) startSession(nodeID, ref, sessionID string) error {
	return s.workers().StartSession(nodeID, ref, sessionID)
}

func (s *Store) markStartUnknown(nodeID, ref string) error {
	return s.workers().MarkStartUnknown(nodeID, ref)
}

func (s *Store) markModelUnavailable(nodeID, harness, model, failure string) {
	s.workers().MarkModelUnavailable(nodeID, harness, model, failure)
}

func (s *Store) modelUnavailable(nodeID, harness, model string) (string, bool) {
	return s.workers().ModelUnavailable(nodeID, harness, model)
}

func (s *Store) clearModelsUnavailable(nodeID string) { s.workers().ClearModelsUnavailable(nodeID) }

// pickerTable reads the test hook first, then the worker store's cache.
func (s *Store) pickerTable() *protocol.PickerTable {
	if t := s.picker.get(); t != nil {
		return t
	}
	return s.workers().PickerTable()
}

func (s *Store) pickerTasks() ([]protocol.PickerTask, error) { return s.workers().PickerTasks() }

func (s *Store) pickerSettingsChanged() { s.workers().PickerSettingsChanged() }

func (s *Store) refreshPicker() error { return wrapWorkersErr(s.workers().RefreshPicker()) }

func (s *Store) refreshPickerLogged() { s.workers().RefreshPickerLogged() }

func (s *Store) priceBook() *protocol.PriceBook { return s.workers().PriceBook() }

func (s *Store) storedPrices() ([]protocol.ModelPrice, int64, error) {
	return s.workers().StoredPrices()
}

func (s *Store) workerUsage(sessions ...string) (map[string]protocol.RunTokens, error) {
	return s.workers().WorkerUsage(sessions...)
}

func (s *Store) finishedBurnRuns(since time.Time) ([]burnRunRow, error) {
	return s.workers().FinishedBurnRuns(since)
}

func (s *Store) quotaBudgets(provider string) ([]protocol.QuotaBudget, error) {
	return s.workers().QuotaBudgets(provider)
}

func (s *Store) scores() ([]protocol.ModelScore, error) { return s.workers().Scores() }

func (s *Store) setModelScore(model string, score *float64, actor string) ([]protocol.ModelScore, error) {
	out, err := s.workers().SetModelScore(model, score, actor)
	return out, wrapWorkersErr(err)
}

func (s *Store) difficultyMinimums() (map[string]float64, error) {
	return s.workers().DifficultyMinimums()
}

func (s *Store) workerProviders() (protocol.WorkerProviders, error) {
	return s.workers().WorkerProviders()
}

func (s *Store) protectedProviders() (protocol.ProtectedProviders, error) {
	return s.workers().ProtectedProviders()
}

func (s *Store) workerFloors() (protocol.WorkerFloors, error) { return s.workers().WorkerFloors() }

func (s *Store) recentEarlyQuitLevels(node string) (map[string]map[string]bool, error) {
	return s.workers().RecentEarlyQuitLevels(node)
}

func (s *Store) RecentWorkerFailures(nodeID, harness string) (map[string]bool, error) {
	return s.workers().RecentWorkerFailures(nodeID, harness)
}

func cleanMachines(in []string) []string { return workers.CleanMachines(in) }

func (s *Store) profileSuccessNodes(p protocol.WorkerProfile) (map[string]bool, error) {
	return s.workers().ProfileSuccessNodes(p)
}

func workerProfileActor(actor string) string { return workers.WorkerProfileActor(actor) }

func (s *Store) editWorkerProfiles(actor string, edit func([]protocol.WorkerProfile) ([]protocol.WorkerProfile, error)) error {
	return wrapWorkersErr(s.workers().EditWorkerProfiles(actor, edit))
}

func (s *Store) saveWorkerRotation(rotation protocol.WorkerRotation) error {
	return s.workers().SaveWorkerRotation(rotation)
}

// ---- Store methods that tests call through the gateway package ----

func (s *Store) AddRating(f protocol.RateFrame) (protocol.RateResult, error) {
	out, err := s.workers().AddRating(f)
	return out, wrapWorkersErr(err)
}

func (s *Store) AgentsWithCauses(f protocol.QueryAgents) ([]protocol.AgentView, error) {
	return s.workers().AgentsWithCauses(f)
}

func (s *Store) ExpireStarts(unknownTimeout time.Duration) ([]protocol.Message, error) {
	return s.workers().ExpireStarts(unknownTimeout)
}

func (s *Store) OpenStarts() (int, error) { return s.workers().OpenStarts() }

func (s *Store) PickQuotaViews(sessions []string) (map[string]protocol.PickQuotaView, error) {
	return s.workers().PickQuotaViews(sessions)
}

func (s *Store) PickerAnalysis() (protocol.PickerAnalysis, error) {
	return s.workers().PickerAnalysis()
}

func (s *Store) RecordFixDefect(fixed string, severity int) (bool, error) {
	recorded, err := s.workers().RecordFixDefect(fixed, severity)
	return recorded, wrapWorkersErr(err)
}

func (s *Store) RecordWorkerAssessment(a protocol.WorkerAssessment) error {
	return wrapWorkersErr(s.workers().RecordWorkerAssessment(a))
}

func (s *Store) RecordWorkerStartAssessment(a protocol.WorkerAssessment) error {
	return wrapWorkersErr(s.workers().RecordWorkerStartAssessment(a))
}

func (s *Store) RecordWorkerRun(r protocol.WorkerRun) error {
	return wrapWorkersErr(s.workers().RecordWorkerRun(r))
}

func (s *Store) AddWorkerProfile(p protocol.WorkerProfile, actor string) error {
	return wrapWorkersErr(s.workers().AddWorkerProfile(p, actor))
}

func (s *Store) RemoveWorkerProfile(name, actor string) error {
	return wrapWorkersErr(s.workers().RemoveWorkerProfile(name, actor))
}

func (s *Store) ReplacePrices(list []protocol.ModelPrice) error {
	return wrapWorkersErr(s.workers().ReplacePrices(list))
}

func (s *Store) RunCost(model string, t protocol.RunTokens) (cost float64, priceKnown, known bool) {
	return s.workers().RunCost(model, t)
}

func (s *Store) ScoresWeekly() ([]protocol.ScoresWeeklyRow, error) { return s.workers().ScoresWeekly() }

func (s *Store) ScoresWeeklyAt(now time.Time) ([]protocol.ScoresWeeklyRow, error) {
	return s.workers().ScoresWeeklyAt(now)
}

func (s *Store) TrackRecord(nodeID, harness, model string, window time.Duration) (*protocol.TrackRecord, bool, error) {
	return s.workers().TrackRecord(nodeID, harness, model, window)
}

func (s *Store) TrackRecords(nodeID string, window time.Duration) ([]protocol.TrackRecord, error) {
	return s.workers().TrackRecords(nodeID, window)
}

func (s *Store) TrackWorkerStart(ref, nodeID, owner, project, harness, permissions string) error {
	return s.workers().TrackWorkerStart(ref, nodeID, owner, project, harness, permissions)
}

func (s *Store) WorkerAssessment(session string) (*protocol.WorkerAssessment, error) {
	return s.workers().WorkerAssessment(session)
}

func (s *Store) WorkerLog(limit int) ([]protocol.WorkerLogEntry, error) {
	return s.workers().WorkerLog(limit)
}

func (s *Store) WorkerProfiles() ([]protocol.WorkerProfile, error) {
	return s.workers().WorkerProfiles()
}

func (s *Store) WorkerRotation() (protocol.WorkerRotation, error) {
	return s.workers().WorkerRotation()
}

func (s *Store) WorkerSessionFacts(sessionID string) (startedAt int64, harness, model string, ok bool, err error) {
	return s.workers().WorkerSessionFacts(sessionID)
}

// ---- The workers coordinator ----

// workers returns the coordinator, made once with callbacks that read the
// gateway's live fields, so a test hook set after start is still seen.
func (g *Gateway) workers() *workers.Coordinator {
	g.workersOnce.Do(func() {
		g.workersCoord.Store(workers.NewCoordinator(g.store.workers(), workers.CoordDeps{
			Now:         func() time.Time { return g.store.now() },
			Logf:        g.logLine,
			PickerTable: func() *protocol.PickerTable { return g.store.pickerTable() },
			OwnerQuotas: g.ownerQuotas,
			Hostname:    func(nodeID string) string { return g.store.hostname(nodeID) },
			ModelAuthChecker: func(nodeID, harness string) (func(model string) bool, error) {
				idx, err := g.store.modelAuthIndex(nodeID, harness)
				if err != nil {
					return nil, err
				}
				return idx.blocked, nil
			},
			PreviewMemoGet: func(node string, key [32]byte) (picks, reasons, models map[string]string, ok bool) {
				return g.previewMemo.get(node, key)
			},
			PreviewMemoPut: g.previewMemo.put,
			NodeOnline:     g.nodeOnline,
			NodesWithState: g.nodesWithState,
			Nodes:          g.store.Nodes,
			AgentStored:    g.store.agentStored,
			Event:          g.store.Event,

			ProfileCheckLimit: func() time.Duration { return g.profileCheckTimeout },
			ModelUsage:        g.store.ModelUsage,
			FailedModels:      g.store.FailedModels,
			SucceededModels:   g.store.SucceededModels,

			SessionNode: g.store.SessionNode,

			QueueCount:   &g.workerQueueCount,
			QueueRunning: &g.workerQueueRunning,
			QueueVersion: &g.workerQueueVersion,

			NodeConn: func(nodeID string) workers.NodeCall {
				if nc := g.conn(nodeID); nc != nil {
					return workerCall(nc)
				}
				return nil
			},
			GoBackground:            g.goBackground,
			Dispatch:                g.dispatch,
			OnWorktreeGhostsCleaned: g.dispatchStepTasks,
			NodeLoads:               g.workerNodeLoads,
			NodeInFlight:            g.usage.inFlight,
			LaunchSlot:              g.usage.launch,
			SkipBriefChecks:         func() bool { return g.opts.TestNoBriefChecks },
			RelayWait:               g.relayDeadline,
			ResumeAnswerWait:        func() time.Duration { return g.opts.ResumeAnswerWait },

			Agent: func(id string) (protocol.AgentView, bool, error) {
				a, ok, err := g.store.Agent(id)
				return a, ok, toWorkersErr(err)
			},
			WorkerForContinue: func(ref, owner string) (protocol.AgentView, bool, error) {
				a, ok, err := g.store.workerForContinue(ref, owner)
				return a, ok, toWorkersErr(err)
			},
			DisplayName: g.store.displayName,
			NodesInfo: func() (protocol.NodesInfo, error) {
				info, err := g.NodesInfo()
				return info, toWorkersErr(err)
			},
			Projects: func(name string) ([]protocol.ProjectView, error) {
				out, err := g.store.Projects(name)
				return out, toWorkersErr(err)
			},
			WorkerPermissions: func(nodeID, project string) (string, error) {
				perms, err := g.store.WorkerPermissions(nodeID, project)
				return perms, toWorkersErr(err)
			},
			LastQuotas: g.lastQuotas,
			RecordQuotaBlock: func(nodeID string, b protocol.QuotaBlock, detail string) error {
				return toWorkersErr(g.store.RecordQuotaBlock(nodeID, b, detail))
			},
			RecordModelFailure: func(nodeID, harness, model string, failure ...string) error {
				return toWorkersErr(g.store.RecordModelFailure(nodeID, harness, model, failure...))
			},
			RecordModelAuthFailure: func(nodeID, harness, model string) error {
				return toWorkersErr(g.store.RecordModelAuthFailure(nodeID, harness, model))
			},
			RecordModelSuccess: func(nodeID, harness, model string) error {
				return toWorkersErr(g.store.RecordModelSuccess(nodeID, harness, model))
			},
			ModelAuthBlocked: func(nodeID, harness, model string) (bool, error) {
				blocked, err := g.store.ModelAuthBlocked(nodeID, harness, model)
				return blocked, toWorkersErr(err)
			},
			SetWorkerSessionEnded: func(nodeID, sessionID string, generation ...int) error {
				return toWorkersErr(g.store.SetWorkerSessionEnded(nodeID, sessionID, generation...))
			},
			SetWorkerRunActive: func(nodeID, sessionID string, generation ...int) error {
				return toWorkersErr(g.store.SetWorkerRunActive(nodeID, sessionID, generation...))
			},
			SetSessionWorkerRework: func(nodeID, sessionID string, cont, fix int, asked, used string, auto ...int) error {
				return toWorkersErr(g.store.SetSessionWorkerRework(nodeID, sessionID, cont, fix, asked, used, auto...))
			},
			CleanWorkers: func(nodeID string, age time.Duration, running []string) (int, error) {
				n, err := g.store.CleanWorkers(nodeID, age, running)
				return n, toWorkersErr(err)
			},
			CleanWorktreeSessions: func(nodeID, dir string) (int, error) {
				n, err := g.store.CleanWorktreeSessions(nodeID, dir)
				return n, toWorkersErr(err)
			},
			StoreMessage: func(p protocol.MsgSend) (protocol.Message, bool, error) {
				m, created, err := g.store.StoreMessage(p)
				return m, created, toWorkersErr(err)
			},
			Withdraw: func(id, actor string) (protocol.Message, error) {
				m, err := g.store.Withdraw(id, actor)
				return m, toWorkersErr(err)
			},
			WithdrawForStoppedWorker: func(sessionID string) ([]protocol.Message, error) {
				out, err := g.store.withdrawForStoppedWorker(sessionID)
				return out, toWorkersErr(err)
			},

			Pairs: pairs,
		}))
	})
	return g.workersCoord.Load()
}

// workerCall sends the coordinator's frames over one connection.
func workerCall(nc *nodeConn) workers.NodeCall {
	return func(ctx context.Context, method string, payload any) (json.RawMessage, error) {
		raw, err := nc.call(ctx, method, payload)
		if errors.Is(err, errNodeGone) {
			err = workers.ErrNodeGone
		}
		return raw, err
	}
}

// workerNodeLoads is each machine's newest load report, as placement reads it.
func (g *Gateway) workerNodeLoads(now time.Time) map[string]workers.NodeLoad {
	have := g.usage.all()
	out := make(map[string]workers.NodeLoad, len(have))
	for node, e := range have {
		load := workers.NodeLoad{RoomKnown: e.roomKnown(now), Handed: e.handed}
		if e.rep.Workers != nil {
			load.Load = *e.rep.Workers
		}
		out[node] = load
	}
	return out
}

// previewMemo keeps the last picks of each node with the hash of their inputs.
type previewMemo struct {
	mu sync.Mutex
	m  map[string]previewEntry
	// hits counts the answers served from the stored picks.
	hits int
}

type previewEntry struct {
	key                    [32]byte
	picks, reasons, models map[string]string
}

func copyStrings(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (p *previewMemo) get(node string, key [32]byte) (picks, reasons, models map[string]string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, found := p.m[node]
	if !found || e.key != key {
		return nil, nil, nil, false
	}
	p.hits++
	return copyStrings(e.picks), copyStrings(e.reasons), copyStrings(e.models), true
}

func (p *previewMemo) put(node string, key [32]byte, picks, reasons, models map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]previewEntry{}
	}
	p.m[node] = previewEntry{key, copyStrings(picks), copyStrings(reasons), copyStrings(models)}
}

// ChooseRequest is the gateway's name for the worker coordinator's request.
// Auth is the gateway's auth index, which the forwarding call turns into the
// coordinator's checks.
type ChooseRequest struct {
	Purpose        model.Purpose
	Node           *protocol.NodeView
	Candidates     []protocol.WorkerModelCandidate
	Difficulty     string
	D              float64
	DifficultyNote string
	Scores         []protocol.ModelScore
	Minimums       map[string]float64
	Quotas         *protocol.Quotas
	Running        map[string]int
	Protected      protocol.ProtectedProviders
	Floors         protocol.WorkerFloors
	Auth           map[string]authIndex
	Persist        bool
	Rotation       *protocol.WorkerRotation
	Facts          *model.Facts
	Prefer         string
	OwnerNamed     bool
}

// ChooseResult is the worker coordinator's answer.
type ChooseResult = workers.ChooseResult

func (g *Gateway) Choose(req ChooseRequest) (ChooseResult, error) {
	out := workers.ChooseRequest{
		Purpose: req.Purpose, Node: req.Node, Candidates: req.Candidates, Difficulty: req.Difficulty,
		D: req.D, DifficultyNote: req.DifficultyNote, Scores: req.Scores, Minimums: req.Minimums,
		Quotas: req.Quotas, Running: req.Running, Protected: req.Protected, Floors: req.Floors,
		Persist: req.Persist, Rotation: req.Rotation, Facts: req.Facts, Prefer: req.Prefer, OwnerNamed: req.OwnerNamed,
	}
	if req.Auth != nil {
		out.Auth = make(map[string]func(model string) bool, len(req.Auth))
		for harness, idx := range req.Auth {
			idx := idx
			out.Auth[harness] = idx.blocked
		}
	}
	result, err := g.workers().Choose(out)
	return result, wrapWorkersErr(err)
}

func (g *Gateway) chooseFacts(node *protocol.NodeView, candidates []protocol.WorkerModelCandidate, quotas *protocol.Quotas, floors protocol.WorkerFloors, auth map[string]authIndex) (model.Facts, error) {
	var checks map[string]func(model string) bool
	if auth != nil {
		checks = make(map[string]func(model string) bool, len(auth))
		for harness, idx := range auth {
			idx := idx
			checks[harness] = idx.blocked
		}
	}
	facts, err := g.workers().ChooseFacts(node, candidates, quotas, floors, checks)
	return facts, wrapWorkersErr(err)
}

// qualityPreviewInputs is the gateway's name for the coordinator's preview
// inputs, kept with the field names the package's tests read.
type qualityPreviewInputs struct {
	profiles  []protocol.WorkerProfile
	providers protocol.WorkerProviders
	protected protocol.ProtectedProviders
	scores    []protocol.ModelScore
	minimums  map[string]float64
	floors    protocol.WorkerFloors
	agents    []protocol.AgentView
	running   map[string]map[string]int
}

func (g *Gateway) qualityPreviewInputs() (qualityPreviewInputs, error) {
	in, err := g.workers().QualityPreviewInputs()
	if err != nil {
		return qualityPreviewInputs{}, wrapWorkersErr(err)
	}
	return qualityPreviewInputs{
		profiles: in.Profiles, providers: in.Providers, protected: in.Protected,
		scores: in.Scores, minimums: in.Minimums, floors: in.Floors,
		agents: in.Agents, running: in.Running,
	}, nil
}

func (g *Gateway) qualityPreviewWith(in qualityPreviewInputs, node protocol.NodeView, facts *candidateFacts) (map[string]string, map[string]string, map[string]string, error) {
	win := workers.QualityPreviewInputs{
		Profiles: in.profiles, Providers: in.providers, Protected: in.protected,
		Scores: in.scores, Minimums: in.minimums, Floors: in.floors,
		Agents: in.agents, Running: in.running,
	}
	build := func(node *protocol.NodeView, profiles []protocol.WorkerProfile, providers protocol.WorkerProviders, quotas *protocol.Quotas) ([]protocol.WorkerModelCandidate, error) {
		candidates, _, _, err := g.workerModelCandidatesWith(facts, nil, node, profiles, providers, quotas, "")
		return candidates, err
	}
	picks, reasons, models, err := g.workers().QualityPreview(win, node, build)
	return picks, reasons, models, wrapWorkersErr(err)
}

func (s *Store) onlineWorkerCounts() (map[string]map[string]int, error) {
	out, err := s.workers().OnlineWorkerCounts()
	return out, wrapWorkersErr(err)
}

func qualityPaceClause(note string) string   { return workers.QualityPaceClause(note) }
func qualityModelFamily(model string) string { return workers.QualityModelFamily(model) }
func qualityModelKey(model string) string    { return workers.QualityModelKey(model) }
func withWorkerProfileAvailability(profiles []protocol.WorkerProfile, nodes []protocol.NodeView, scores []protocol.ModelScore, history ...map[string]map[string]bool) []protocol.WorkerProfile {
	return workers.WithWorkerProfileAvailability(profiles, nodes, scores, history...)
}

func (g *Gateway) workerProfileAction(ctx context.Context, nodeID, action string, p protocol.WorkerProfileFrame, validate ...bool) (any, error) {
	out, err := g.workers().ProfileAction(ctx, nodeID, action, p, validate...)
	return out, wrapWorkersErr(err)
}

func (g *Gateway) withQuotaBurn(q *protocol.Quotas, agents []protocol.AgentView) *protocol.Quotas {
	return g.workers().WithQuotaBurn(q, agents)
}

func (g *Gateway) refreshPrices(ctx context.Context, url string) error {
	return wrapWorkersErr(g.workers().RefreshPrices(ctx, url))
}

// RunPrices keeps the price list fresh until ctx ends.
func (g *Gateway) RunPrices(ctx context.Context, url string) {
	g.workers().RunPrices(ctx, url)
}

func (g *Gateway) workerModelUnavailable(ctx context.Context, p protocol.WorkerModelUnavailable, nodeID string) (protocol.WorkerModelUnavailableAnswer, error) {
	ans, err := g.workers().ModelUnavailable(ctx, p, nodeID)
	return ans, wrapWorkersErr(err)
}

// checkPaused names the skip of a model the owner paused.
const checkPaused = workers.PausedCheck

// markPickSkips writes the gate's reason on each row of a pick it skipped.
func markPickSkips(rows []protocol.PickCandidate, skips []model.Skip) []protocol.PickCandidate {
	return workers.MarkPickSkips(rows, skips)
}

// ---- Worker orchestration that gateway code and tests call ----

type (
	machineOfflineRejection struct{ Rejection }
	candidateFacts          = workers.CandidateFacts
	resumeResult            = workers.ResumeResult
)

func (r machineOfflineRejection) Unwrap() error { return errMachineOffline }

func (r machineOfflineRejection) As(target any) bool {
	rejection, ok := target.(*Rejection)
	if ok {
		*rejection = r.Rejection
	}
	return ok
}

// notStartedRoster is the worker roster under the names the tests use.
type notStartedRoster struct{ *workers.NotStartedRoster }

func newNotStartedRoster() *notStartedRoster {
	return &notStartedRoster{workers.NewNotStartedRoster()}
}

func (r *notStartedRoster) format() string { return r.Format() }

func (g *Gateway) workerStart(ctx context.Context, nc *nodeConn, p protocol.WorkerStartFrame, validate ...bool) (protocol.WorkerStartAnswer, error) {
	ans, err := g.workers().Start(ctx, nc.id, p, validate...)
	return ans, wrapWorkersErr(err)
}

func (g *Gateway) workerStop(ctx context.Context, nc *nodeConn, p protocol.WorkerStopFrame, validate ...bool) (map[string]any, error) {
	out, err := g.workers().Stop(ctx, nc.id, p, validate...)
	return out, wrapWorkersErr(err)
}

// applyPendingStops sends the stops kept while a machine was away, over the
// connection that just synced.
func (g *Gateway) applyPendingStops(ctx context.Context, nc *nodeConn) {
	g.workers().ApplyPendingStops(ctx, nc.id, workerCall(nc))
}

func (s *Store) WorkerStopped(sessionID string) (bool, error) {
	stopped, err := s.workers().WorkerStopped(sessionID)
	return stopped, wrapWorkersErr(err)
}

func (s *Store) pendingWorkerStops(nodeID string) ([]workers.PendingStop, error) {
	out, err := s.workers().PendingWorkerStops(nodeID)
	return out, wrapWorkersErr(err)
}

func (g *Gateway) resumeEndedWorker(ctx context.Context, nc *nodeConn, p protocol.MsgSend) (string, <-chan resumeResult, error) {
	note, done, err := g.workers().ResumeEndedWorker(ctx, nc.id, p)
	return note, done, wrapWorkersErr(err)
}

func (g *Gateway) settleResume(ctx context.Context, p protocol.MsgSend, messageID string, done <-chan resumeResult) {
	g.workers().SettleResume(ctx, p, messageID, done)
}

func (g *Gateway) notifyResumeRefusal(ctx context.Context, p protocol.MsgSend, reason error) {
	g.workers().NotifyResumeRefusal(ctx, p, reason)
}

// isWorkerResuming is read by polls, so it never makes the coordinator.
func (g *Gateway) isWorkerResuming(sessionID string) bool {
	wc := g.workersCoord.Load()
	return wc != nil && wc.IsResuming(sessionID)
}

// The queue forwarders below check the count first: with nothing waiting they
// stay off the coordinator and the database.

func (g *Gateway) wakeWorkerQueue() {
	if g.workerQueueCount.Load() == 0 {
		return
	}
	g.workers().WakeQueue()
}

func (g *Gateway) queuedStarts() ([]protocol.QueuedWorker, error) {
	if g.workerQueueCount.Load() == 0 {
		return nil, nil
	}
	out, err := g.workers().QueuedStarts()
	return out, wrapWorkersErr(err)
}

func (g *Gateway) resumeIsQueued(session string) (bool, error) {
	if g.workerQueueCount.Load() == 0 {
		return false, nil
	}
	queued, err := g.workers().ResumeIsQueued(session)
	return queued, wrapWorkersErr(err)
}

func (g *Gateway) initWorkerQueueCount() error {
	return wrapWorkersErr(g.workers().InitQueueCount())
}

func (g *Gateway) enqueueWorker(ctx context.Context, nc *nodeConn, p protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
	ans, err := g.workers().EnqueueWorker(ctx, nc.id, p)
	return ans, wrapWorkersErr(err)
}

func (g *Gateway) deleteGatewayQueuedStart(id string) (bool, error) {
	removed, err := g.workers().DeleteQueuedStart(id)
	return removed, wrapWorkersErr(err)
}

func retryQueuedStart(err error) bool { return workers.RetryQueuedStart(err) }

// relayDeadline is the relay wait, overridden in tests.
func (g *Gateway) relayDeadline() time.Duration {
	if g.relayWait > 0 {
		return g.relayWait
	}
	return workers.DefaultRelayWait
}

func (g *Gateway) abandon(nodeID, ref string) { g.workers().Abandon(nodeID, ref) }

func (g *Gateway) pickRole(nodeID string, req protocol.RolePickRequest) (protocol.RolePickResult, error) {
	out, err := g.workers().PickRole(nodeID, req)
	return out, wrapWorkersErr(err)
}

func (g *Gateway) roleModels(req protocol.RolePickRequest) ([]protocol.RoleModel, error) {
	out, err := g.workers().RoleModels(req)
	return out, wrapWorkersErr(err)
}

func (g *Gateway) mostHeadroom(cands []protocol.ProjectView, nodeByID func(string) *protocol.NodeView, harness string) (keep []protocol.ProjectView, note string, missing bool) {
	return g.workers().MostHeadroom(cands, nodeByID, harness)
}

func (g *Gateway) resolveWorkerModel(node *protocol.NodeView, hi *protocol.HarnessInfo, harness, model, modelNote string, quotas *protocol.Quotas, effortOverride ...string) (string, string, error) {
	out, note, err := g.workers().ResolveWorkerModel(node, hi, harness, model, modelNote, quotas, effortOverride...)
	return out, note, wrapWorkersErr(err)
}

func (g *Gateway) workerHarnessOrder(node *protocol.NodeView, model string, quotas *protocol.Quotas) ([]protocol.WorkerModelCandidate, map[string]string, error) {
	out, notes, err := g.workers().WorkerHarnessOrder(node, model, quotas)
	return out, notes, wrapWorkersErr(err)
}

func (g *Gateway) workerModelCandidates(node *protocol.NodeView, profiles []protocol.WorkerProfile, providers protocol.WorkerProviders, quotas *protocol.Quotas, harness string) ([]protocol.WorkerModelCandidate, []string, map[string]string, error) {
	return g.workerModelCandidatesWith(&candidateFacts{}, nil, node, profiles, providers, quotas, harness)
}

func (g *Gateway) workerModelCandidatesWith(facts *candidateFacts, roster *notStartedRoster, node *protocol.NodeView, profiles []protocol.WorkerProfile, providers protocol.WorkerProviders, quotas *protocol.Quotas, harness string) ([]protocol.WorkerModelCandidate, []string, map[string]string, error) {
	var inner *workers.NotStartedRoster
	if roster != nil {
		inner = roster.NotStartedRoster
	}
	out, skipped, notes, err := g.workers().WorkerModelCandidatesWith(facts, inner, node, profiles, providers, quotas, harness)
	return out, skipped, notes, wrapWorkersErr(err)
}

func filterWorkerFamilies(candidates []protocol.WorkerModelCandidate, excluded []string, roster *notStartedRoster) ([]protocol.WorkerModelCandidate, string, error) {
	var inner *workers.NotStartedRoster
	if roster != nil {
		inner = roster.NotStartedRoster
	}
	out, note, err := workers.FilterWorkerFamilies(candidates, excluded, inner)
	return out, note, wrapWorkersErr(err)
}

func workerChoiceNote(level string, choice protocol.WorkerModelChoice, candidates []protocol.WorkerModelCandidate, scores []protocol.ModelScore, minimums map[string]float64) string {
	return workers.WorkerChoiceNote(level, choice, candidates, scores, minimums)
}
