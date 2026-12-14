package gateway

// The worker store lives in internal/workers. This file keeps its one store on
// the gateway and forwards the signatures that gateway code and the package's
// tests already use.

import (
	"database/sql"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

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
			NotStartedNotice: func(tx *sql.Tx, rec workers.WorkerStart, host, reason string) (protocol.Message, bool, error) {
				m, noticed, err := s.notStartedNotice(tx, rec, host, reason)
				return m, noticed, toWorkersErr(err)
			},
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

// toWorkersErr turns the gateway's refusal into the worker store's.
func toWorkersErr(err error) error {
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

// The worker store's types, under the names gateway code and tests use.
type (
	workerStart      = workers.WorkerStart
	burnRunRow       = workers.BurnRunRow
	pickerTaskRecord = workers.PickerTaskRecord
	runsSnapshot     = workers.RunsSnapshot
)

// The worker store's package functions, under the names gateway code uses.
func osSandboxOf(goos string) string            { return workers.OSSandboxOf(goos) }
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

func (s *Store) keepStartRequest(ref string, p protocol.WorkerStartFrame) error {
	return s.workers().KeepStartRequest(ref, p)
}

func (s *Store) untrackStart(nodeID, ref string) error { return s.workers().UntrackStart(nodeID, ref) }

func (s *Store) claimStart(nodeID, ref string) (bool, error) {
	return s.workers().ClaimStart(nodeID, ref)
}

func (s *Store) unclaimStart(nodeID, ref string) error { return s.workers().UnclaimStart(nodeID, ref) }

func (s *Store) closeStart(nodeID, ref, sessionID string) error {
	return s.workers().CloseStart(nodeID, ref, sessionID)
}

func (s *Store) abandonStart(nodeID, ref string) error { return s.workers().AbandonStart(nodeID, ref) }

func (s *Store) declareNotStarted(nodeID, ref, host, reason string) (rec workerStart, notice protocol.Message, noticed, first bool, err error) {
	rec, notice, noticed, first, err = s.workers().DeclareNotStarted(nodeID, ref, host, reason)
	return rec, notice, noticed, first, wrapWorkersErr(err)
}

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

func (s *Store) recordPickRunEnd(sessionID string, end protocol.PickRunEnd) error {
	return s.workers().RecordPickRunEnd(sessionID, end)
}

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

func (s *Store) learnQuotaBudget(provider string, failedAt, until time.Time) error {
	return s.workers().LearnQuotaBudget(provider, failedAt, until)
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

func (s *Store) workerTaskID(session string) (string, error) {
	return s.workers().WorkerTaskID(session)
}

func (s *Store) workerRunModel(sessionID, fallback string) (string, error) {
	return s.workers().WorkerRunModel(sessionID, fallback)
}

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
