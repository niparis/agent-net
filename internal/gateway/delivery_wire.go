package gateway

// The delivery pipeline's store and coordinator live in internal/delivery.
// This file keeps its one of each on the gateway and forwards the signatures
// that gateway code and the package's tests already use.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	dbdelivery "github.com/niparis/agent-net/internal/db/delivery"
	"github.com/niparis/agent-net/internal/delivery"
	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// changeListTables are the tables the change list reads, through every
// function it calls.
var changeListTables = tableUnion(graphTables, []string{
	"delivery_changes", "delivery_revisions", "delivery_evidence", "delivery_step_tasks",
	"sessions", "agents", "repos", "gateway_state",
})

// deliveryValue reads one delivery setting as a string.
func deliveryValue(snap settings.Snapshot, key, repo string) (string, error) {
	return org.DeliveryValue(snap, key, repo)
}

// The delivery SQL and key prefixes are shared with gateway statements.
const (
	unlinkedStepWhere = dbdelivery.UnlinkedStepWhere
	callerTaskOwner   = "/caller"
	mergerTaskOwner   = "/merger"
)

// deliveryQuerier is a *sql.DB or a *sql.Tx.
type deliveryQuerier = delivery.Querier

// sqlExecer is anything that runs one statement.
type sqlExecer interface {
	Exec(string, ...any) (sql.Result, error)
}

// deliverySession is what the gateway reads of a session for the delivery
// frames: its machine, harness, model and the session that started it.
type deliverySession struct {
	node, harness, model, workerOwner string
}

func (d deliverySession) family() string {
	if d.model == "" {
		return ""
	}
	return protocol.ModelFamily(d.harness, d.model)
}

// callerHolder is the session that holds a caller's step.
type callerHolder struct {
	session  string
	byParent bool
}

// nodeTaskTarget is one queued step task that a dispatch may hand out.
type nodeTaskTarget struct {
	id, owner, session string
	revision           int
	ref                protocol.StepRef
	urgent             bool
}

// toDeliveryTarget converts the dispatch target to the store's target.
func toDeliveryTarget(t nodeTaskTarget) delivery.TaskTarget {
	return delivery.NewTaskTarget(t.id, t.owner, t.session, t.revision, t.ref, t.urgent)
}

// delivery returns the store, made once with callbacks that read the gateway's
// live fields, so a test hook set after start is still seen.
func (s *Store) delivery() *delivery.Store {
	s.deliveryOnce.Do(func() {
		s.deliveryStore = delivery.NewStore(s.db, delivery.StoreDeps{
			Now:        func() time.Time { return s.now() },
			Settings:   s.SettingsSnapshot,
			SettingsTx: func(tx *sql.Tx) (settings.Snapshot, error) { return s.settingsSnapshotTx(tx) },
			MachineFacts: func(c protocol.Change, session string) string {
				if s.machineFacts == nil {
					return ""
				}
				return s.machineFacts(c, session)
			},
			LiteView: liteChangeView,
			ETagOf:   etagOf,
			RepoContext: func(ctx context.Context, project string) (string, settings.Snapshot, error) {
				c, err := s.resolveRepoContextCtx(ctx, project)
				return c.Repo, c.Settings, err
			},
			ReadStamp: func() uint64 { return s.readStamp(topicTables[protocol.TopicChanges]) },
			ListCache: func(ctx context.Context, q protocol.ChangeListRequest, load func(context.Context) (protocol.ChangeListResult, error)) (protocol.ChangeListResult, error) {
				// Arbitrary filters and cursors have unbounded cardinality.
				if q.Branch != "" || q.Project != "" || q.Caller != "" || q.After != "" || q.IfETag != "" {
					return load(ctx)
				}
				key, err := json.Marshal(q)
				if err != nil {
					return protocol.ChangeListResult{}, err
				}
				v, err := s.readRecorded(ctx, "change.list|"+string(key), true, func(ctx context.Context) (any, error) { return load(ctx) })
				if err != nil {
					return protocol.ChangeListResult{}, err
				}
				return copyOf(v.(protocol.ChangeListResult)), nil
			},
			TopSession: func() (string, error) { return ctoSessionQ(s.db) },
			MergerLeads: func(q delivery.Querier, caller string) (map[string]string, error) {
				return loadMergerLeads(q, caller)
			},
			MergerLeadsForCallers: func(q delivery.Querier, callers []string) (map[string]string, error) {
				return org.LoadMergerLeadsForCallers(q, callers)
			},
			SendToCTO: func(tx *sql.Tx, from, ref, body string) (protocol.Message, bool, error) {
				return s.sendToCTO(tx, from, ref, body)
			},
			SendToLeadOrCTOTx: func(tx *sql.Tx, project, excludeSession, ref, body string) (protocol.Message, bool, error) {
				return s.sendToLeadOrCTO(tx, project, excludeSession, ref, body)
			},
			LiveSession: func(q delivery.Querier, id string) (string, bool, error) { return liveSession(q, id) },
			GraphKind: func(tx *sql.Tx, name string) (string, error) {
				kind, err := graphKind(tx, name)
				var r Rejection
				if errors.As(err, &r) {
					return kind, delivery.Rejection(r.Error())
				}
				return kind, err
			},
			StartDone:              s.startDoneForSession,
			FixDefectTx:            s.fixDefectTx,
			RefreshAfterAutoDefect: s.refreshAfterAutoDefect,
			FindOwnerWords:         s.FindOwnerWords,
			RefreshPickerLogged:    s.refreshPickerLogged,
			LogMessage:             s.logMessage,
			PickerStepCounts:       pickerStepCounts,
			AutoDefectFromReport:   s.autoDefectFromReport,
			NoteReworkCauseTx:      s.noteReworkCauseTx,
			InsertFrictionTx:       insertFrictionTx,
		})
	})
	return s.deliveryStore
}

// wrapDeliveryErr turns the store's refusal into the gateway's, so every
// caller sees one Rejection type.
func wrapDeliveryErr(err error) error {
	var r delivery.Rejection
	if errors.As(err, &r) {
		return Rejection(r.Error())
	}
	return err
}

// delivery returns the coordinator, made once with callbacks that read the
// gateway's live fields, so a test hook set after start is still seen.
func (g *Gateway) delivery() *delivery.Coordinator {
	g.deliveryOnce.Do(func() {
		g.deliveryCoord.Store(delivery.NewCoordinator(g.store.delivery(), delivery.CoordDeps{
			QuietWindow:  g.quietWindow,
			RecentWindow: g.recentWindow,
			BatchCap:     g.batchCap,
			OnBatchFlushed: func(session string) {
				if g.onStepBatchFlushed != nil {
					g.onStepBatchFlushed(session)
				}
			},
			LogLine:         g.logLine,
			StartLoop:       func(name string) func() { return g.startLoop(name) },
			SessionNode:     g.store.SessionNode,
			AgentStored:     g.store.agentStored,
			DispatchPending: g.dispatchPending,
			Dispatch:        g.dispatch,
			WakeSession:     g.wakeSession,
		}))
	})
	return g.deliveryCoord.Load()
}

// quietWindow is the configured quiet window, or 0 for the coordinator's
// default. It is read live, so a test that sets it after start is seen.
func (g *Gateway) quietWindow() time.Duration {
	if g.stepTaskQuietWindow > 0 {
		return g.stepTaskQuietWindow
	}
	return g.opts.StepTaskQuietWindow
}

func (g *Gateway) recentWindow() time.Duration {
	if g.stepTaskRecentWindow > 0 {
		return g.stepTaskRecentWindow
	}
	return g.opts.StepTaskRecentWindow
}

func (g *Gateway) batchCap() int {
	if g.stepTaskBatchCap > 0 {
		return g.stepTaskBatchCap
	}
	return g.opts.StepTaskBatchCap
}

// Coordinator forwarding.

func (g *Gateway) handleDelivery(ctx context.Context, nc *nodeConn, typ string, raw []byte) (any, bool, error) {
	data, ok, err := g.delivery().HandleFrame(ctx, nc.id, typ, raw, func(owner string) bool { return g.validToolOwner(nc, owner) })
	return data, ok, wrapDeliveryErr(err)
}

func (g *Gateway) handleTestRun(nc *nodeConn, typ string, raw []byte) (any, bool, error) {
	data, ok, err := g.delivery().HandleTestRun(nc.id, typ, raw)
	return data, ok, wrapDeliveryErr(err)
}

func (g *Gateway) dispatchStepTasks(ctx context.Context) {
	g.delivery().DispatchStepTasks(ctx)
}

func (g *Gateway) requestStepTasks(context.Context) {
	g.delivery().RequestStepTasks()
}

func (g *Gateway) wakeOfflineStepOwners(ctx context.Context, snapshot ...string) {
	g.delivery().WakeOfflineStepOwners(ctx, snapshot...)
}

func (g *Gateway) flushStepTasks(session string) {
	g.delivery().FlushStepTasks(session)
}

func (g *Gateway) flushStepTasksArmed(session string, gen uint64) {
	g.delivery().FlushStepTasksArmed(session, gen)
}

func (g *Gateway) flushStepTaskBatches() {
	g.delivery().FlushStepTaskBatches()
}

func (g *Gateway) pendingStepBatch(session string) (timerGen uint64, waiting int) {
	return g.delivery().PendingBatch(session)
}

// Store methods used across the gateway.

func (s *Store) SubmitChange(machine string, q protocol.ChangeSubmitRequest) (protocol.ChangeSubmitResult, error) {
	out, err := s.delivery().SubmitChange(machine, q)
	return out, wrapDeliveryErr(err)
}

func (s *Store) ReportStep(machine string, q protocol.StepReportRequest) (protocol.StepReportResult, error) {
	out, err := s.delivery().ReportStep(machine, q)
	return out, wrapDeliveryErr(err)
}

func (s *Store) ClaimStep(machine string, q protocol.StepClaimRequest) (protocol.StepClaimResult, error) {
	out, err := s.delivery().ClaimStep(machine, q)
	return out, wrapDeliveryErr(err)
}

func (s *Store) GetChange(id string) (protocol.ChangeView, error) {
	out, err := s.delivery().GetChange(id)
	return out, wrapDeliveryErr(err)
}

func (s *Store) ListChanges(q protocol.ChangeListRequest) (protocol.ChangeListResult, error) {
	return s.listChangesCtx(context.Background(), q)
}

// listChangesCtx is ListChanges inside a read that ctx records.
func (s *Store) listChangesCtx(ctx context.Context, q protocol.ChangeListRequest) (protocol.ChangeListResult, error) {
	out, err := s.delivery().ForRead(ctx).ListChanges(q)
	return out, wrapDeliveryErr(err)
}

func (s *Store) DeliveryNeedsPush(project, machine, caller string) (bool, error) {
	out, err := s.delivery().DeliveryNeedsPush(project, machine, caller)
	return out, wrapDeliveryErr(err)
}

func (s *Store) RecordTestRun(machine string, rec protocol.TestRun) (protocol.TestRunResult, error) {
	out, err := s.delivery().RecordTestRun(machine, rec)
	return out, wrapDeliveryErr(err)
}

func (s *Store) repairExternalDone() error { return wrapDeliveryErr(s.delivery().RepairExternalDone()) }

func (s *Store) backfillDeliveryTasks() error {
	return wrapDeliveryErr(s.delivery().BackfillDeliveryTasks())
}

func (s *Store) retireObsoleteStepTasks() error {
	return wrapDeliveryErr(s.delivery().RetireObsoleteStepTasks())
}

func (s *Store) stepMessageCurrent(id string) (bool, error) {
	out, err := s.delivery().StepMessageCurrent(id)
	return out, wrapDeliveryErr(err)
}

func (s *Store) stepMessageRecorded(t nodeTaskTarget) (bool, error) {
	out, err := s.delivery().StepMessageRecorded(toDeliveryTarget(t))
	return out, wrapDeliveryErr(err)
}

func (s *Store) stepTaskDeliverable(t nodeTaskTarget) (bool, error) {
	out, err := s.delivery().StepTaskDeliverable(toDeliveryTarget(t))
	return out, wrapDeliveryErr(err)
}

func (s *Store) storeStepTaskMessage(t nodeTaskTarget) (protocol.Message, error) {
	out, err := s.delivery().StoreStepTaskMessage(toDeliveryTarget(t))
	return out, wrapDeliveryErr(err)
}

func (s *Store) storeStepTaskMessagesInternal(targets []nodeTaskTarget, forceBatch bool) (protocol.Message, error) {
	converted := make([]delivery.TaskTarget, len(targets))
	for i, t := range targets {
		converted[i] = toDeliveryTarget(t)
	}
	out, err := s.delivery().StoreStepTaskMessagesInternal(converted, forceBatch)
	return out, wrapDeliveryErr(err)
}

func (s *Store) stepContract(project, step string) string {
	return s.delivery().StepContract(project, step)
}

func (s *Store) trainRunNoticeTx(tx *sql.Tx, project string, e protocol.Evidence, now time.Time) error {
	return wrapDeliveryErr(s.delivery().TrainRunNoticeTx(tx, project, e, now))
}

// Store methods that tests call through the gateway package.

func (s *Store) deliveryPipeline(project string) (protocol.Pipeline, error) {
	out, err := s.delivery().Pipeline(project)
	return out, wrapDeliveryErr(err)
}

func (s *Store) deliverySession(id string) (deliverySession, bool, error) {
	d, ok, err := s.delivery().Session(id)
	return deliverySession{node: d.Node, harness: d.Harness, model: d.Model, workerOwner: d.WorkerOwner}, ok, wrapDeliveryErr(err)
}

func (s *Store) changeView(c protocol.Change, p protocol.Pipeline, full bool) (protocol.ChangeView, error) {
	out, err := s.delivery().ChangeView(c, p, full)
	return out, wrapDeliveryErr(err)
}

// Package functions the gateway and its tests still call.

func queryChange(q deliveryQuerier, id string) (protocol.Change, bool, error) {
	return delivery.ChangeByID(q, id)
}

func writeChange(tx *sql.Tx, c protocol.Change, insert bool) error {
	return wrapDeliveryErr(delivery.WriteChange(tx, c, insert))
}

func insertEvidence(tx *sql.Tx, e protocol.Evidence) error {
	return wrapDeliveryErr(delivery.InsertEvidence(tx, e))
}

func changeEvidence(q deliveryQuerier, id string) ([]protocol.Evidence, error) {
	return delivery.ChangeEvidence(q, id)
}

func changeDiffers(a, b protocol.Change) bool { return delivery.ChangeDiffers(a, b) }

func runLines(runs []protocol.TestRun, withHead bool) []string {
	return delivery.RunLines(runs, withHead)
}

func (s *Store) queueSteps(tx *sql.Tx, c protocol.Change, p protocol.Pipeline, now int64) error {
	return wrapDeliveryErr(s.delivery().QueueSteps(tx, c, p, now))
}

func endStepTasks(tx *sql.Tx, where string, args ...any) error {
	return wrapDeliveryErr(dbdelivery.EndStepTasks(tx, where, args...))
}

func retireUnlinkedStepMessages(ex sqlExecer) (int64, error) {
	return delivery.RetireUnlinkedStepMessages(ex)
}

func resolveCallerHolder(q deliveryQuerier, caller, step string) (callerHolder, error) {
	h, err := delivery.ResolveCallerHolder(q, caller, step, mergerLeadsFunc)
	return callerHolder{session: h.Session, byParent: h.ByParent}, err
}

func callerLeadsJSON(q deliveryQuerier, snapshot ...string) (string, error) {
	return delivery.CallerLeadsJSON(q, mergerLeadsFunc, snapshot...)
}

func sessionActsForCaller(q deliveryQuerier, c protocol.Change, ref protocol.StepRef, session string) (bool, error) {
	return delivery.SessionActsForCaller(q, c, ref, session, mergerLeadsFunc)
}

func callerStepRefusal(q deliveryQuerier, c protocol.Change, ref protocol.StepRef) error {
	return wrapDeliveryErr(delivery.CallerStepRefusal(q, c, ref, mergerLeadsFunc))
}

func claimNodeTask(tx *sql.Tx, c protocol.Change, ref protocol.StepRef, session, machine string, complete bool) (bool, error) {
	out, err := delivery.ClaimNodeTask(tx, c, ref, session, machine, complete, mergerLeadsFunc)
	return out, wrapDeliveryErr(err)
}

func mergerLeadsFunc(q delivery.Querier, caller string) (map[string]string, error) {
	return loadMergerLeads(q, caller)
}
