package workers

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/niparis/agent-net/internal/protocol"
)

// The statements of queries.sql, called by what they do rather than by the
// sqlc parameter struct each one generated. A *db.DB and a *sql.Tx both
// satisfy DBTX, so a caller passes whichever it holds.

// stmtCtx is the context of a statement: these calls have no caller context to
// carry, because the store methods are synchronous.
var stmtCtx = context.Background()

// SessionUsage is one session's running token total, as worker_runs holds it.
type SessionUsage struct {
	Session string
	Tokens  protocol.RunTokens
}

// PendingStop is one worker session whose stop its machine has not been told.
type PendingStop struct {
	Session string
	Owner   string
}

// WeeklyRun is one finished run in a weekly score window.
type WeeklyRun struct {
	EndedAt   int64
	EarlyQuit int
	FixCount  int
	Cause     string
	Tokens    int64
}

// DefectTotal is one session's defect count and severity sum.
type DefectTotal struct {
	SessionID string
	Count     int
	Severity  int
}

// BurnRun is one finished run the quota burn check reads, with the session's
// token total.
type BurnRun struct {
	ID        int64
	SessionID string
	Harness   string
	Model     string
	StartedAt int64
	EndedAt   int64
	Tokens    int64
}

// AutoDefectRow is one defect agent-net records by itself.
type AutoDefectRow struct {
	RunID       int64
	SessionID   string
	Caller      string
	Severity    int
	Note        string
	At          int64
	Cause       string
	EscapePhase string
	ChangeID    string
	Kind        string
	Revision    int
}

// StoredPrices reads the whole price list.
func StoredPrices(q DBTX) ([]ModelPrice, error) { return New(q).StoredPrices(stmtCtx) }

// ReplacePrices puts the given rows in place of the whole price list. The
// caller runs it in one transaction.
func ReplacePrices(q DBTX, list []ModelPrice) error {
	queries := New(q)
	if err := queries.DeletePrices(stmtCtx); err != nil {
		return err
	}
	for _, p := range list {
		if err := queries.UpsertPrice(stmtCtx, UpsertPriceParams(p)); err != nil {
			return err
		}
	}
	return nil
}

// SessionUsageJSON reads the usage object of a session record as its JSON text.
func SessionUsageJSON(q DBTX, session string) (string, error) {
	v, err := New(q).SessionUsageJSON(stmtCtx, session)
	if err != nil {
		return "", err
	}
	return asString(v), nil
}

// WorkerUsage reads the token totals of the given sessions, or of every
// session when none is given.
func WorkerUsage(q DBTX, sessions []string) ([]SessionUsage, error) {
	if len(sessions) > 0 {
		rows, err := New(q).WorkerUsageIn(stmtCtx, sessions)
		if err != nil {
			return nil, err
		}
		out := make([]SessionUsage, 0, len(rows))
		for _, r := range rows {
			out = append(out, SessionUsage{Session: r.SessionID, Tokens: usageOf(r.Max, r.Max_2, r.Max_3, r.Max_4, r.Max_5)})
		}
		return out, nil
	}
	rows, err := New(q).WorkerUsageAll(stmtCtx)
	if err != nil {
		return nil, err
	}
	out := make([]SessionUsage, 0, len(rows))
	for _, r := range rows {
		out = append(out, SessionUsage{Session: r.SessionID, Tokens: usageOf(r.Max, r.Max_2, r.Max_3, r.Max_4, r.Max_5)})
	}
	return out, nil
}

// NoticeBodiesForWorker reads the stored worker notices of one session.
func NoticeBodiesForWorker(q DBTX, like string) ([]string, error) {
	return New(q).NoticeBodiesForWorker(stmtCtx, like)
}

// InsertPickQuota stores what a pick read. A repeat write is a no-op.
func InsertPickQuota(q DBTX, runID, read string) error {
	return New(q).InsertPickQuota(stmtCtx, InsertPickQuotaParams{RunID: runID, Read: read})
}

// OpenPickQuotaRunID reads the run of the latest recorded pick with no end yet.
func OpenPickQuotaRunID(q DBTX, session string) (string, error) {
	return New(q).OpenPickQuotaRunID(stmtCtx, session)
}

// LatestRunUsage reads the token total of a session's latest run.
func LatestRunUsage(q DBTX, session string) (protocol.RunTokens, error) {
	r, err := New(q).LatestRunUsage(stmtCtx, session)
	if err != nil {
		return protocol.RunTokens{}, err
	}
	return protocol.RunTokens{In: r.UsageIn, Out: r.UsageOut, Reasoning: r.UsageReasoning,
		CacheRead: r.UsageCacheRead, CacheWrite: r.UsageCacheWrite}, nil
}

// SetPickQuotaRunEnd records what a pick's run used, once.
func SetPickQuotaRunEnd(q DBTX, runID, runEnd string) error {
	return New(q).SetPickQuotaRunEnd(stmtCtx, SetPickQuotaRunEndParams{RunID: runID, RunEnd: runEnd})
}

// PickQuotaViews reads the recorded pick of each named session.
func PickQuotaViews(q DBTX, sessions []string) ([]PickQuotaViewsRow, error) {
	return New(q).PickQuotaViews(stmtCtx, sessions)
}

// PickCandidateQuotaRows reads the pick rows the plain words of a quota view
// name.
func PickCandidateQuotaRows(q DBTX, runID string) ([]PickCandidateQuotaRowsRow, error) {
	return New(q).PickCandidateQuotaRows(stmtCtx, runID)
}

// InsertAssessment stores one judge result. It reports whether it stored a new
// row: a repeat write of the same run is a no-op.
func InsertAssessment(q DBTX, a protocol.WorkerAssessment, reasonsJSON string) (bool, error) {
	res, err := New(q).InsertAssessment(stmtCtx, InsertAssessmentParams{
		RunID: a.RunID, SessionID: a.SessionID, StartedAt: a.StartedAt, AssessedAt: a.AssessedAt,
		Reasoning: int64(a.Reasoning), Scope: int64(a.Scope), Coupling: int64(a.Coupling), Uncertainty: int64(a.Uncertainty),
		Verification: int64(a.Verification), Risk: int64(a.Risk), D: a.D, Label: a.Label, Bottleneck: a.Bottleneck,
		Confidence: a.Confidence, RulesVersion: a.RulesVersion, JudgeHarness: a.JudgeHarness,
		JudgeModel: a.JudgeModel, Reasons: reasonsJSON, PickerLabel: a.PickerLabel,
		PickerNote: a.PickerNote, Error: a.Error,
	})
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetAssessmentNote sets the picker note of a stored judge result.
func SetAssessmentNote(q DBTX, runID, note string) error {
	return New(q).SetAssessmentNote(stmtCtx, SetAssessmentNoteParams{PickerNote: note, RunID: runID})
}

// LatestAssessment reads the latest judge result of a session.
func LatestAssessment(q DBTX, session string) (LatestAssessmentRow, error) {
	return New(q).LatestAssessment(stmtCtx, session)
}

// StopWorkerSession marks a worker's session stopped and ended. pending says
// that its machine has not been told yet.
func StopWorkerSession(q DBTX, sessionID, nodeID string, at int64, pending bool) error {
	var p int64
	if pending {
		p = 1
	}
	return New(q).StopWorkerSession(stmtCtx, StopWorkerSessionParams{
		LastSeen: at, WorkerStoppedAt: at, WorkerStopPending: p, ID: sessionID, NodeID: nodeID})
}

// WorkerStoppedAt reads when a worker's session was stopped.
func WorkerStoppedAt(q DBTX, session string) (int64, error) {
	return New(q).WorkerStoppedAt(stmtCtx, session)
}

// PendingWorkerStops lists the stops a machine has not been told yet.
func PendingWorkerStops(q DBTX, nodeID string) ([]PendingStop, error) {
	rows, err := New(q).PendingWorkerStops(stmtCtx, nodeID)
	if err != nil {
		return nil, err
	}
	out := make([]PendingStop, 0, len(rows))
	for _, r := range rows {
		out = append(out, PendingStop{Session: r.ID, Owner: r.Column2})
	}
	return out, nil
}

// ClearWorkerStopPending marks that a machine was told of a stop.
func ClearWorkerStopPending(q DBTX, nodeID, sessionID string) error {
	return New(q).ClearWorkerStopPending(stmtCtx, ClearWorkerStopPendingParams{ID: sessionID, NodeID: nodeID})
}

// CountAutoDefectsByChange counts the defects recorded for a change.
func CountAutoDefectsByChange(q DBTX, changeID string) (int64, error) {
	return New(q).CountAutoDefectsByChange(stmtCtx, textParam(changeID))
}

// CountAutoDefectsByChangeKindRevision counts the defects recorded for one
// revision of a change.
func CountAutoDefectsByChangeKindRevision(q DBTX, changeID, kind string, revision int) (int64, error) {
	return New(q).CountAutoDefectsByChangeKindRevision(stmtCtx, CountAutoDefectsByChangeKindRevisionParams{
		AutoChangeID: textParam(changeID), AutoKind: textParam(kind), AutoRevision: intParam(revision)})
}

// CountManualDefectsSince counts the defects a person filed for a worker since
// a time.
func CountManualDefectsSince(q DBTX, session string, since int64) (int64, error) {
	return New(q).CountManualDefectsSince(stmtCtx, CountManualDefectsSinceParams{SessionID: session, At: since})
}

// InsertAutoDefect stores one defect agent-net found.
func InsertAutoDefect(q DBTX, r AutoDefectRow) error {
	return New(q).InsertAutoDefect(stmtCtx, InsertAutoDefectParams{
		RunID: r.RunID, SessionID: r.SessionID, Caller: r.Caller, Severity: int64(r.Severity),
		Note: r.Note, At: r.At, Cause: r.Cause, EscapePhase: r.EscapePhase,
		AutoChangeID: textParam(r.ChangeID), AutoKind: textParam(r.Kind), AutoRevision: intParam(r.Revision)})
}

// SetRunCause fills the cause of a session's latest run when it has none.
func SetRunCause(q DBTX, session, cause string) error {
	return New(q).SetRunCause(stmtCtx, SetRunCauseParams{Cause: cause, SessionID: session})
}

// LatestCauses reads each session's latest run cause.
func LatestCauses(q DBTX, sessions []string) ([]LatestCausesRow, error) {
	return New(q).LatestCauses(stmtCtx, sessions)
}

// GatewayStateValue reads one engine state value.
func GatewayStateValue(q DBTX, key string) (string, error) {
	return New(q).GatewayStateValue(stmtCtx, key)
}

// SetGatewayState writes one engine state value.
func SetGatewayState(q DBTX, key, value string, at int64) error {
	return New(q).SetGatewayState(stmtCtx, SetGatewayStateParams{Key: key, Value: value, UpdatedAt: at})
}

// OwnerSettingValue reads the raw JSON of one owner value at network level.
func OwnerSettingValue(q DBTX, key string) (string, error) {
	return New(q).OwnerSettingValue(stmtCtx, key)
}

// WeeklyRuns reads the runs that ended in a weekly score window.
func WeeklyRuns(q DBTX, start, end int64) ([]WeeklyRun, error) {
	rows, err := New(q).WeeklyRuns(stmtCtx, WeeklyRunsParams{EndedAt: start, EndedAt_2: end})
	if err != nil {
		return nil, err
	}
	out := make([]WeeklyRun, 0, len(rows))
	for _, r := range rows {
		out = append(out, WeeklyRun{EndedAt: r.EndedAt, EarlyQuit: int(r.EarlyQuit), FixCount: int(r.FixCount),
			Cause: r.Cause, Tokens: asInt64(r.Coalesce)})
	}
	return out, nil
}

// WeeklyBriefDefectTimes reads the times a person filed a brief defect.
func WeeklyBriefDefectTimes(q DBTX, start, end int64) ([]int64, error) {
	return New(q).WeeklyBriefDefectTimes(stmtCtx, WeeklyBriefDefectTimesParams{At: start, At_2: end})
}

// WeeklyWorkerDefectTimes reads the times a worker defect was filed.
func WeeklyWorkerDefectTimes(q DBTX, start, end int64) ([]int64, error) {
	return New(q).WeeklyWorkerDefectTimes(stmtCtx, WeeklyWorkerDefectTimesParams{At: start, At_2: end})
}

// WeeklyEscapePhases reads the phase of each worker defect filed in a window.
func WeeklyEscapePhases(q DBTX, start, end int64) ([]WeeklyEscapePhasesRow, error) {
	return New(q).WeeklyEscapePhases(stmtCtx, WeeklyEscapePhasesParams{At: start, At_2: end})
}

// SessionHarness reads the harness of a session.
func SessionHarness(q DBTX, session string) (string, error) {
	return New(q).SessionHarness(stmtCtx, session)
}

// InsertNoticeIgnore stores a gateway notice unless the sender already used
// the idempotency key. It reports whether it stored the row.
func InsertNoticeIgnore(q DBTX, m protocol.Message) (bool, error) {
	res, err := New(q).InsertNoticeIgnore(stmtCtx, InsertNoticeIgnoreParams{
		ID: m.ID, ConversationID: m.ConversationID, ParentID: m.ParentID, Sender: m.From, Recipient: m.To,
		Type: m.Type, Body: m.Body, IdemKey: m.IdempotencyKey, CreatedAt: m.CreatedAt.UnixNano(),
		ExpiresAt: m.ExpiresAt.UnixNano(), State: m.State})
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// WorkerRunsVersion reads the version of worker_runs the triggers keep.
func WorkerRunsVersion(q DBTX) (int64, error) {
	v, err := New(q).WorkerRunsVersion(stmtCtx)
	if err != nil {
		return 0, err
	}
	return asInt64(v), nil
}

// WorkerRuns reads every run, oldest first.
func WorkerRuns(q DBTX) ([]WorkerRunsRow, error) { return New(q).WorkerRuns(stmtCtx) }

// BurnRuns reads the runs that ended since a time, with each session's total.
func BurnRuns(q DBTX, since int64) ([]BurnRun, error) {
	rows, err := New(q).BurnRuns(stmtCtx, since)
	if err != nil {
		return nil, err
	}
	out := make([]BurnRun, 0, len(rows))
	for _, r := range rows {
		out = append(out, BurnRun{ID: r.ID, SessionID: r.SessionID, Harness: r.Harness, Model: r.Model,
			StartedAt: r.StartedAt, EndedAt: r.EndedAt, Tokens: asInt64(r.Coalesce)})
	}
	return out, nil
}

// QuotaBudgets reads the learned budgets of one provider.
func QuotaBudgets(q DBTX, provider string) ([]QuotaBudgetsRow, error) {
	return New(q).QuotaBudgets(stmtCtx, provider)
}

// LearnQuotaBudget stores the learned size of a provider's quota window.
func LearnQuotaBudget(q DBTX, provider, windowID string, at, windowSeconds, tokens int64) error {
	return New(q).LearnQuotaBudget(stmtCtx, LearnQuotaBudgetParams{
		Provider: provider, WindowID: windowID, At: at, WindowSeconds: windowSeconds, BudgetTokens: tokens})
}

// OnlineWorkerSessions reads the online worker sessions a burn preview needs.
func OnlineWorkerSessions(q DBTX) ([]OnlineWorkerSessionsRow, error) {
	return New(q).OnlineWorkerSessions(stmtCtx)
}

// OnlineWorkerCountSessions reads the online worker sessions with a known node.
func OnlineWorkerCountSessions(q DBTX) ([]OnlineWorkerCountSessionsRow, error) {
	return New(q).OnlineWorkerCountSessions(stmtCtx)
}

// JudgedSessions reads every judge result with a positive D, oldest first.
func JudgedSessions(q DBTX) ([]JudgedSessionsRow, error) { return New(q).JudgedSessions(stmtCtx) }

// DefectTotals reads each session's worker defect count and severity sum.
func DefectTotals(q DBTX) ([]DefectTotal, error) {
	rows, err := New(q).DefectTotals(stmtCtx)
	if err != nil {
		return nil, err
	}
	out := make([]DefectTotal, 0, len(rows))
	for _, r := range rows {
		out = append(out, DefectTotal{SessionID: r.SessionID, Count: int(r.Count), Severity: int(asInt64(r.Coalesce))})
	}
	return out, nil
}

// SessionWorkerJSON reads the raw worker part of a session record.
func SessionWorkerJSON(q DBTX, session string) (string, error) {
	return New(q).SessionWorkerJSON(stmtCtx, session)
}

// WorkerRunGeneration reads the run generation of a worker's session.
func WorkerRunGeneration(q DBTX, session, nodeID string) (int, error) {
	gen, err := New(q).WorkerRunGeneration(stmtCtx, WorkerRunGenerationParams{ID: session, NodeID: nodeID})
	return int(gen), err
}

// ProfileSuccessNodes reads the machines where a harness and model completed.
func ProfileSuccessNodes(q DBTX, harness, model, legacy, outcome string) ([]string, error) {
	return New(q).ProfileSuccessNodes(stmtCtx, ProfileSuccessNodesParams{
		Harness: harness, Model: model, Model_2: legacy, Outcome: outcome})
}

// StartRequest reads the kept request of a tracked start and its session.
func StartRequest(q DBTX, ref string) (StartRequestRow, error) {
	return New(q).StartRequest(stmtCtx, ref)
}

// ProviderLimitSessions reads the sessions whose provider reported a limit.
func ProviderLimitSessions(q DBTX, now int64) ([]ProviderLimitSessionsRow, error) {
	return New(q).ProviderLimitSessions(stmtCtx, now)
}

// WorkerBriefBody reads the task text of the first brief sent to a session.
func WorkerBriefBody(q DBTX, recipient string) (string, error) {
	return New(q).WorkerBriefBody(stmtCtx, recipient)
}

// usageOf reads the five MAX columns of a usage row.
func usageOf(in, out, reasoning, cacheRead, cacheWrite any) protocol.RunTokens {
	return protocol.RunTokens{In: asFloat(in), Out: asFloat(out), Reasoning: asFloat(reasoning),
		CacheRead: asFloat(cacheRead), CacheWrite: asFloat(cacheWrite)}
}

// asInt64 reads an aggregate's value. SQLite gives an integer expression as
// int64 and a real one as float64; a token count is always whole.
func asInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	case []byte:
		i, _ := strconv.ParseInt(string(n), 10, 64)
		return i
	case string:
		i, _ := strconv.ParseInt(n, 10, 64)
		return i
	}
	return 0
}

// asFloat reads an aggregate's value as a real. A count is a real here, because
// worker_runs holds each usage figure as a REAL.
func asFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case []byte:
		f, _ := strconv.ParseFloat(string(n), 64)
		return f
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}

// asString reads a JSON function's result as text.
func asString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	}
	return ""
}

// textParam binds a text column that the caller always has, even when it is
// empty: the statement's value must stay the value it was bound with.
func textParam(s string) sql.NullString {
	return sql.NullString{String: s, Valid: true}
}

// intParam binds an integer column the caller always has, even when it is 0.
func intParam(n int) sql.NullInt64 {
	return sql.NullInt64{Int64: int64(n), Valid: true}
}

// QueuedStartInsert is one start the gateway holds for a machine with no room.
type QueuedStartInsert struct {
	Seq       int64
	ID        string
	Caller    string
	Owner     string
	Request   string
	CreatedAt int64
}

// QueuedStart is one stored waiting start.
type QueuedStart struct {
	ID        string
	Caller    string
	Owner     string
	Request   string
	CreatedAt int64
	Seq       int64
}

// SessionOnline is a session's online flag, last sighting and harness.
type SessionOnline struct {
	Online   bool
	LastSeen int64
	Harness  string
}

// EnqueueQueuedStart stores a waiting start and reports the rows it added. A
// repeat write of the same id adds none.
func EnqueueQueuedStart(q DBTX, in QueuedStartInsert) (int64, error) {
	res, err := New(q).EnqueueQueuedStart(stmtCtx, EnqueueQueuedStartParams{
		Seq: in.Seq, ID: in.ID, Caller: in.Caller, Owner: in.Owner, Request: in.Request, CreatedAt: in.CreatedAt})
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// QueuedStartPosition reads a waiting start's place in line, or 0 when it is
// gone.
func QueuedStartPosition(q DBTX, id string) (int, error) {
	n, err := New(q).QueuedStartPosition(stmtCtx, id)
	return int(n), err
}

// NextQueuedStart reads the first waiting start after a sequence number.
func NextQueuedStart(q DBTX, after int64) (QueuedStart, error) {
	r, err := New(q).NextQueuedStart(stmtCtx, after)
	return QueuedStart{ID: r.ID, Caller: r.Caller, Owner: r.Owner, Request: r.Request, CreatedAt: r.CreatedAt, Seq: r.Seq}, err
}

// QueueOwner reads the owner of a waiting start.
func QueueOwner(q DBTX, id string) (string, error) { return New(q).QueueOwner(stmtCtx, id) }

// DropQueuedStartsAfter removes the starts that wait to resume a session and
// reports how many it removed.
func DropQueuedStartsAfter(q DBTX, session string) (int64, error) {
	res, err := New(q).DropQueuedStartsAfter(stmtCtx, session)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CountQueuedResume counts the starts that wait to resume a session.
func CountQueuedResume(q DBTX, session string) (int, error) {
	n, err := New(q).CountQueuedResume(stmtCtx, session)
	return int(n), err
}

// QueuedStarts lists every waiting start, first in line first.
func QueuedStarts(q DBTX) ([]QueuedStart, error) {
	rows, err := New(q).QueuedStarts(stmtCtx)
	if err != nil {
		return nil, err
	}
	out := make([]QueuedStart, 0, len(rows))
	for _, r := range rows {
		out = append(out, QueuedStart{ID: r.ID, Owner: r.Owner, Request: r.Request, CreatedAt: r.CreatedAt})
	}
	return out, nil
}

// QueuedStartCount counts the waiting starts.
func QueuedStartCount(q DBTX) (int64, error) { return New(q).QueuedStartCount(stmtCtx) }

// DeleteQueuedStart removes a waiting start and reports whether it was there.
func DeleteQueuedStart(q DBTX, id string) (bool, error) {
	res, err := New(q).DeleteQueuedStart(stmtCtx, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// QueuedRequestsBefore reads the requests that wait ahead of a sequence number.
func QueuedRequestsBefore(q DBTX, before int64) ([]string, error) {
	return New(q).QueuedRequestsBefore(stmtCtx, before)
}

// SessionOnlineState reads a session's online flag, last sighting and harness.
func SessionOnlineState(q DBTX, id string) (SessionOnline, error) {
	r, err := New(q).SessionOnlineState(stmtCtx, id)
	return SessionOnline{Online: r.Online != 0, LastSeen: r.LastSeen, Harness: r.Harness}, err
}

// RunFacts are the run, harness and model a defect report names.
type RunFacts struct {
	ID      int64
	Harness string
	Model   string
}

// SessionHarnessModel is a session's harness, model and worker record.
type SessionHarnessModel struct {
	Harness string
	Model   string
	Worker  string
}

// WorkerDefectInsert is one defect a person reports after a hand-back.
type WorkerDefectInsert struct {
	RunID       int64
	SessionID   string
	Caller      string
	RaterModel  string
	Severity    int
	Note        string
	At          int64
	Cause       string
	EscapePhase string
}

// BriefDefectInsert is one rework a person charges to a bad brief.
type BriefDefectInsert struct {
	RunID      int64
	SessionID  string
	Caller     string
	RaterModel string
	Severity   int
	Note       string
	At         int64
}

// LatestRunFacts reads the run and model of a session's latest run.
func LatestRunFacts(q DBTX, session string) (RunFacts, error) {
	r, err := New(q).LatestRunFacts(stmtCtx, session)
	return RunFacts{ID: r.ID, Harness: r.Harness, Model: r.Model}, err
}

// FirstRunCaller reads the caller of the first run that named one.
func FirstRunCaller(q DBTX, session string) (string, error) {
	return New(q).FirstRunCaller(stmtCtx, session)
}

// FirstRunDifficulty reads the difficulty of the first run that named one.
func FirstRunDifficulty(q DBTX, session string) (string, error) {
	return New(q).FirstRunDifficulty(stmtCtx, session)
}

// SessionHarnessModelWorker reads a session's harness, model and worker record.
func SessionHarnessModelWorker(q DBTX, id string) (SessionHarnessModel, error) {
	r, err := New(q).SessionHarnessModelWorker(stmtCtx, id)
	return SessionHarnessModel{Harness: r.Harness, Model: r.Model, Worker: r.Worker}, err
}

// SessionModel reads a session's model.
func SessionModel(q DBTX, id string) (string, error) { return New(q).SessionModel(stmtCtx, id) }

// InsertWorkerDefect stores one defect found after a hand-back.
func InsertWorkerDefect(q DBTX, in WorkerDefectInsert) (int64, error) {
	res, err := New(q).InsertWorkerDefect(stmtCtx, InsertWorkerDefectParams{
		RunID: in.RunID, SessionID: in.SessionID, Caller: in.Caller, RaterModel: in.RaterModel,
		Severity: int64(in.Severity), Note: in.Note, At: in.At, Cause: in.Cause, EscapePhase: in.EscapePhase})
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// InsertBriefDefect stores one rework a bad brief caused.
func InsertBriefDefect(q DBTX, in BriefDefectInsert) (int64, error) {
	res, err := New(q).InsertBriefDefect(stmtCtx, InsertBriefDefectParams{
		RunID: in.RunID, SessionID: in.SessionID, Caller: in.Caller, RaterModel: in.RaterModel,
		Severity: int64(in.Severity), Note: in.Note, At: in.At})
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// WorkerTaskID reads the task of a session's latest run that kept one.
func WorkerTaskID(q DBTX, session string) (string, error) {
	return New(q).WorkerTaskID(stmtCtx, session)
}

// WorkerRunInsert is one ended worker run as the machine reported it.
type WorkerRunInsert struct {
	NodeID          string
	SessionID       string
	Harness         string
	Model           string
	Outcome         string
	StartedAt       int64
	EndedAt         int64
	RunSeconds      int64
	Continue        int64
	Fix             int64
	AutoContinue    int64
	Caller          string
	CallerSessionID string
	Difficulty      string
	Touches         string
	DifficultyUsed  string
	TaskID          string
	Midrun          int64
	FilesChanged    *int64
	LinesChanged    *int64
	Complete        *bool
	EarlyQuit       bool
	Cause           string
	Tokens          protocol.RunTokens
	Cost            *float64
	RunGeneration   int64
}

// InsertWorkerRun stores one ended run. It takes the agent of the tracked start
// that became the run's session when there is one, and the caller session's
// agent otherwise.
func InsertWorkerRun(q DBTX, in WorkerRunInsert) error {
	early := int64(0)
	if in.EarlyQuit {
		early = 1
	}
	return New(q).InsertWorkerRun(stmtCtx, InsertWorkerRunParams{
		NodeID: in.NodeID, SessionID: in.SessionID, Harness: in.Harness, Model: in.Model, Outcome: in.Outcome,
		StartedAt: in.StartedAt, EndedAt: in.EndedAt, RunSeconds: in.RunSeconds, ContinueCount: in.Continue,
		FixCount: in.Fix, AutoContinueCount: in.AutoContinue, Caller: in.Caller, CallerSessionID: in.CallerSessionID,
		Difficulty: in.Difficulty, Touches: in.Touches, DifficultyUsed: in.DifficultyUsed, TaskID: in.TaskID,
		MidrunCount: in.Midrun, FilesChanged: nullInt(in.FilesChanged), LinesChanged: nullInt(in.LinesChanged),
		WorkerComplete: nullBool(in.Complete), EarlyQuit: early, AgentSession: in.SessionID, AgentOwner: in.CallerSessionID, CallerSession: in.CallerSessionID,
		Cause: in.Cause, UsageIn: in.Tokens.In, UsageOut: in.Tokens.Out, UsageReasoning: in.Tokens.Reasoning,
		UsageCacheRead: in.Tokens.CacheRead, UsageCacheWrite: in.Tokens.CacheWrite, CostUsd: nullFloat(in.Cost),
		RunGeneration: in.RunGeneration})
}

// ClearWorkerRunActive clears a session's active run, and only when the
// generation is 0 or the one that started it.
func ClearWorkerRunActive(q DBTX, session, nodeID string, generation int) error {
	return New(q).ClearWorkerRunActive(stmtCtx, ClearWorkerRunActiveParams{ID: session, NodeID: nodeID, Generation: generation})
}

// WorkerSession is a session's worker start time, harness and model.
type WorkerSession struct {
	StartedAt int64
	Harness   string
	Model     string
}

// SessionWorkerFacts reads a session's worker start time, harness and model.
func SessionWorkerFacts(q DBTX, id string) (WorkerSession, error) {
	r, err := New(q).SessionWorkerFacts(stmtCtx, id)
	return WorkerSession{StartedAt: r.WorkerStarted, Harness: r.Harness, Model: r.Model}, err
}

// LatestRunModel reads the model of a session's latest run that named one.
func LatestRunModel(q DBTX, session string) (string, error) {
	return New(q).LatestRunModel(stmtCtx, session)
}

// FailedRunModels reads the models that failed on a machine since a time.
func FailedRunModels(q DBTX, nodeID, harness, outcome string, since int64) ([]string, error) {
	return New(q).FailedRunModels(stmtCtx, FailedRunModelsParams{NodeID: nodeID, Harness: harness, Outcome: outcome, Since: since})
}

// EarlyQuitLevel is one early quit with the difficulty it was attempted at.
type EarlyQuitLevel struct {
	Harness    string
	Model      string
	Difficulty string
}

// EarlyQuitLevels reads the early quits on a machine since a time.
func EarlyQuitLevels(q DBTX, nodeID string, since int64) ([]EarlyQuitLevel, error) {
	rows, err := New(q).EarlyQuitLevels(stmtCtx, EarlyQuitLevelsParams{NodeID: nodeID, Since: since})
	if err != nil {
		return nil, err
	}
	out := make([]EarlyQuitLevel, 0, len(rows))
	for _, r := range rows {
		out = append(out, EarlyQuitLevel{Harness: r.Harness, Model: r.Model, Difficulty: r.Difficulty})
	}
	return out, nil
}

// WorkerLogRun is one ended run as the worker log lists it.
type WorkerLogRun struct {
	SessionID       string
	NodeID          string
	Hostname        string
	Project         string
	Harness         string
	Model           string
	Title           string
	Difficulty      string
	Outcome         string
	StartedAt       int64
	RunSeconds      int64
	EndedAt         int64
	CallerSessionID string
	Tokens          protocol.RunTokens
	Cost            sql.NullFloat64
}

// WorkerLogRows reads the latest ended runs, newest first.
func WorkerLogRows(q DBTX, limit int) ([]WorkerLogRun, error) {
	rows, err := New(q).WorkerLogRows(stmtCtx, int64(limit))
	if err != nil {
		return nil, err
	}
	out := make([]WorkerLogRun, 0, len(rows))
	for _, r := range rows {
		out = append(out, WorkerLogRun{SessionID: r.SessionID, NodeID: r.NodeID, Hostname: r.Hostname,
			Project: asString(r.Project), Harness: r.Harness, Model: r.Model, Title: r.Title, Difficulty: r.Difficulty,
			Outcome: r.Outcome, StartedAt: r.StartedAt, RunSeconds: r.RunSeconds, EndedAt: r.EndedAt,
			CallerSessionID: asString(r.CallerSessionID),
			Tokens: protocol.RunTokens{In: r.UsageIn, Out: r.UsageOut, Reasoning: r.UsageReasoning,
				CacheRead: r.UsageCacheRead, CacheWrite: r.UsageCacheWrite},
			Cost: r.CostUsd})
	}
	return out, nil
}

// BriefDefectsByCallers counts the brief defects charged to each named session.
func BriefDefectsByCallers(q DBTX, callers []string) (map[string]int, error) {
	out := map[string]int{}
	if len(callers) == 0 {
		return out, nil
	}
	rows, err := New(q).BriefDefectsByCallers(stmtCtx, callers)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.Caller] = int(r.N)
	}
	return out, nil
}

// WorkerCaller is the name and machine the owner sees for a caller session.
type WorkerCallerView struct {
	Harness  string
	Name     string
	Hostname string
}

// WorkerCaller reads a session's harness, name and machine.
func WorkerCaller(q DBTX, id string) (WorkerCallerView, error) {
	r, err := New(q).WorkerCaller(stmtCtx, id)
	return WorkerCallerView{Harness: r.Harness, Name: r.Name, Hostname: r.Hostname}, err
}

// WorkerStartInsert is one start the gateway hands to a machine.
type WorkerStartInsert struct {
	Ref         string
	NodeID      string
	Owner       string
	Project     string
	Harness     string
	Permissions string
	CreatedAt   int64
	Done        string
}

// StartState is a tracked start's node, owner, session and state.
type StartStateView struct {
	NodeID    string
	Owner     string
	SessionID string
	State     string
}

// StartNode is a tracked start's node and owner.
type StartNode struct {
	NodeID string
	Owner  string
}

// StartRecord is a tracked start as its machine may report it.
type StartRecordView struct {
	Ref         string
	NodeID      string
	Owner       string
	Project     string
	Harness     string
	Permissions string
	State       string
}

// WorkerNode is the node and owner of a worker session.
type WorkerNode struct {
	NodeID string
	Owner  string
}

// StartRef is the reference of one start with the node that holds it.
type StartRef struct {
	Ref    string
	NodeID string
}

// PruneClosedStarts removes the closed starts older than a time.
func PruneClosedStarts(q DBTX, before int64) error { return New(q).PruneClosedStarts(stmtCtx, before) }

// InsertWorkerStart stores a start the gateway handed to a machine. A repeat
// write of the same reference is a no-op.
func InsertWorkerStart(q DBTX, in WorkerStartInsert) error {
	return New(q).InsertWorkerStart(stmtCtx, InsertWorkerStartParams{Ref: in.Ref, NodeID: in.NodeID, Owner: in.Owner,
		Project: in.Project, Harness: in.Harness, Permissions: in.Permissions, CreatedAt: in.CreatedAt, Done: in.Done})
}

// StartDone reads the done list of the start that became a session.
func StartDone(q DBTX, sessionID string) (string, error) { return New(q).StartDone(stmtCtx, sessionID) }

// BindStartSession records the session a start's launch named.
func BindStartSession(q DBTX, sessionID, ref, nodeID string) error {
	return New(q).BindStartSession(stmtCtx, BindStartSessionParams{SessionID: sessionID, Ref: ref, NodeID: nodeID})
}

// MarkStartUnknown marks an open start whose launch never answered.
func MarkStartUnknown(q DBTX, ref, nodeID string) error {
	return New(q).MarkStartUnknown(stmtCtx, MarkStartUnknownParams{Ref: ref, NodeID: nodeID})
}

// StartState reads a tracked start's node, owner, session and state.
func StartState(q DBTX, ref string) (StartStateView, error) {
	r, err := New(q).StartState(stmtCtx, ref)
	return StartStateView{NodeID: r.NodeID, Owner: r.Owner, SessionID: r.SessionID, State: r.State}, err
}

// StartNodeOwner reads a tracked start's node and owner.
func StartNodeOwner(q DBTX, ref string) (StartNode, error) {
	r, err := New(q).StartNodeOwner(stmtCtx, ref)
	return StartNode{NodeID: r.NodeID, Owner: r.Owner}, err
}

// SetStartRequest keeps the request an automatic start asked for.
func SetStartRequest(q DBTX, ref, request string) error {
	return New(q).SetStartRequest(stmtCtx, SetStartRequestParams{Request: request, Ref: ref})
}

// DeleteOpenStart removes an open start the machine did not take.
func DeleteOpenStart(q DBTX, ref, nodeID string) error {
	return New(q).DeleteOpenStart(stmtCtx, DeleteOpenStartParams{Ref: ref, NodeID: nodeID})
}

// ClaimStart claims an open start, and reports whether this call claimed it.
func ClaimStart(q DBTX, ref, nodeID string) (bool, error) {
	res, err := New(q).ClaimStart(stmtCtx, ClaimStartParams{Ref: ref, NodeID: nodeID})
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// UnclaimStart sets a claimed start back to open.
func UnclaimStart(q DBTX, ref, nodeID string) error {
	return New(q).UnclaimStart(stmtCtx, UnclaimStartParams{Ref: ref, NodeID: nodeID})
}

// CloseStart closes a start whose worker is running with the given session.
func CloseStart(q DBTX, ref, nodeID, sessionID string, closedAt int64) error {
	return New(q).CloseStart(stmtCtx, CloseStartParams{ClosedAt: closedAt, SessionID: sessionID, Ref: ref, NodeID: nodeID})
}

// AbandonStart ends an open start that will never be a worker.
func AbandonStart(q DBTX, ref, nodeID string, closedAt int64) error {
	return New(q).AbandonStart(stmtCtx, AbandonStartParams{ClosedAt: closedAt, Ref: ref, NodeID: nodeID})
}

// StartRecord reads the record a machine may report about its start.
func StartRecord(q DBTX, ref, nodeID string) (StartRecordView, error) {
	r, err := New(q).StartRecord(stmtCtx, StartRecordParams{Ref: ref, NodeID: nodeID})
	return StartRecordView{Ref: r.Ref, NodeID: r.NodeID, Owner: r.Owner, Project: r.Project, Harness: r.Harness,
		Permissions: r.Permissions, State: r.State}, err
}

// DeclareStartNotStarted ends an open or starting start that never became a
// worker, and keeps why.
func DeclareStartNotStarted(q DBTX, ref string, closedAt int64, reason string) error {
	return New(q).DeclareStartNotStarted(stmtCtx, DeclareStartNotStartedParams{ClosedAt: closedAt, Reason: reason, Ref: ref})
}

// SetStartTitle keeps the title of a tracked start.
func SetStartTitle(q DBTX, ref, title string) error {
	return New(q).SetStartTitle(stmtCtx, SetStartTitleParams{Title: title, Ref: ref})
}

// RecordFailedStart keeps a start that never became a worker, with its reason.
func RecordFailedStart(q DBTX, in RecordFailedStartParams) error {
	return New(q).RecordFailedStart(stmtCtx, in)
}

// StartingStarts lists the launched starts that have not ended, oldest first.
func StartingStarts(q DBTX) ([]StartingStartsRow, error) { return New(q).StartingStarts(stmtCtx) }

// FailedStarts lists the kept failed starts, oldest first.
func FailedStarts(q DBTX) ([]FailedStartsRow, error) { return New(q).FailedStarts(stmtCtx) }

// OpenStartCount counts the starts that are open or starting.
func OpenStartCount(q DBTX) (int, error) {
	n, err := New(q).OpenStartCount(stmtCtx)
	return int(n), err
}

// RecipientWorkerNode reads the node and owner of a worker session.
func RecipientWorkerNode(q DBTX, id string) (WorkerNode, error) {
	r, err := New(q).RecipientWorkerNode(stmtCtx, id)
	return WorkerNode{NodeID: r.NodeID, Owner: r.Owner}, err
}

// CountStartBound counts the starts that bound a session for an owner.
func CountStartBound(q DBTX, ref, nodeID, owner, sessionID string) (int, error) {
	n, err := New(q).CountStartBound(stmtCtx, CountStartBoundParams{Ref: ref, NodeID: nodeID, Owner: owner, SessionID: sessionID})
	return int(n), err
}

// UnknownStarts lists the open starts whose launch never answered.
func UnknownStarts(q DBTX, before int64) ([]StartRef, error) {
	rows, err := New(q).UnknownStarts(stmtCtx, before)
	if err != nil {
		return nil, err
	}
	out := make([]StartRef, 0, len(rows))
	for _, r := range rows {
		out = append(out, StartRef{Ref: r.Ref, NodeID: r.NodeID})
	}
	return out, nil
}

// ResetStartingStarts sets every claimed start back to open.
func ResetStartingStarts(q DBTX) error { return New(q).ResetStartingStarts(stmtCtx) }

// EndStartsOfEndedWorkers ends the open or starting starts whose worker run
// ended after they were made, and returns how many it ended.
func EndStartsOfEndedWorkers(q DBTX, closedAt int64, reason string) (int64, error) {
	return New(q).EndStartsOfEndedWorkers(stmtCtx, EndStartsOfEndedWorkersParams{ClosedAt: closedAt, Reason: reason})
}

// EndStaleStarts ends the open starts made before a time whose session is not
// online, and returns how many it ended.
func EndStaleStarts(q DBTX, before, closedAt int64, reason string) (int64, error) {
	return New(q).EndStaleStarts(stmtCtx, EndStaleStartsParams{Before: before, ClosedAt: closedAt, Reason: reason})
}

// nullInt binds an optional integer column.
func nullInt(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

// nullFloat binds an optional real column.
func nullFloat(v *float64) sql.NullFloat64 {
	if v == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *v, Valid: true}
}

// nullBool binds an optional flag column.
func nullBool(v *bool) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	n := int64(0)
	if *v {
		n = 1
	}
	return sql.NullInt64{Int64: n, Valid: true}
}
