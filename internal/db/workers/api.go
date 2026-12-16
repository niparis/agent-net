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
