package gateway

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"strings"

	storedb "github.com/niparis/agent-net/internal/db"
	dbfriction "github.com/niparis/agent-net/internal/db/friction"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

// The generated friction code runs on the store's routed handle. This line
// fails the build if the engine's DB stops satisfying the interface sqlc writes.
var _ dbfriction.DBTX = (*storedb.DB)(nil)

// frictionReadLimit bounds one page. A caller asking for more gets a full page
// and a cursor, never a refusal.
const frictionReadLimit = 200

// frictionDefaultLimit is the page size when the caller gives none.
const frictionDefaultLimit = 20

// frictionSampleLimit bounds the ids a mark reply names. The count is exact.
const frictionSampleLimit = 20

// handleFriction answers the friction frames from a daemon.
func (g *Gateway) handleFriction(nc *nodeConn, typ string, raw []byte) (data any, ok bool, err error) {
	switch typ {
	case protocol.FrameFrictionReport:
		q, derr := decode[protocol.FrictionReportRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		if q.SessionID != "" {
			if node, nerr := dbsessions.On(g.store.db).SessionNode(stmtCtx, q.SessionID); nerr == nil && node != nc.id {
				return nil, true, reject("session %q is not on this machine", q.SessionID)
			}
		}
		data, err = g.store.ReportFriction(q)
	case protocol.FrameFrictionFind:
		q, derr := decode[protocol.FrictionQuery](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = g.store.FrictionFind(q)
	case protocol.FrameFrictionMark:
		q, derr := decode[protocol.FrictionMarkCall](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		if q.SessionID != "" {
			// An agent's mark: the gateway checks that the session is a lead.
			data, err = g.store.MarkFrictionAsLead(q.SessionID, q.FrictionMarkRequest)
		} else {
			data, err = g.store.MarkFriction(q.Actor, q.FrictionMarkRequest)
		}
	default:
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	return data, true, nil
}

// ReportFriction stores one hand-back's list. It returns how many rows it
// stored; a report with no entries stores nothing and is fine. A bad entry is
// dropped or cut here rather than refusing the report, because a hand-back's
// friction is optional.
func (s *Store) ReportFriction(q protocol.FrictionReportRequest) (protocol.FrictionReportResult, error) {
	var out protocol.FrictionReportResult
	q.Entries, _ = protocol.SanitizeFriction(q.Entries)
	if err := q.Validate(); err != nil {
		return out, reject("%s", err.Error())
	}
	if len(q.Entries) == 0 {
		return out, nil
	}
	at := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := insertFrictionTx(tx, q, at); err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	out.Stored = len(q.Entries)
	return out, nil
}

// insertFrictionTx writes the entries in the caller's transaction. The text is
// redacted here, at the one place every path stores it.
func insertFrictionTx(tx *sql.Tx, q protocol.FrictionReportRequest, at int64) error {
	fq := dbfriction.New(tx)
	for _, f := range q.Entries {
		text := redact.Secrets(protocol.CleanFrictionText(f.Text))
		if err := fq.InsertFriction(context.Background(), dbfriction.InsertFrictionParams{
			Project: q.Project, Session: q.SessionID, ChangeID: q.ChangeID, Harness: q.Harness, Model: q.Model,
			Area: f.Area, Text: text, CreatedAt: at,
		}); err != nil {
			return err
		}
	}
	return nil
}

// frictionFilter is the WHERE clause that a read, its counts and a mark share.
// It filters on the current status, and an empty status filter matches all.
// f.id>0 is always true. It lets every filter append with AND, so the page,
// the counts and a mark share one clause. The index on a filter, not this
// term, is what keeps the page read off the whole table.
func frictionFilter(project, area, status, text string, since, id int64) (string, []any) {
	where := " WHERE f.id>0"
	var args []any
	if project != "" {
		where += " AND f.project=?"
		args = append(args, project)
	}
	if area != "" {
		where += " AND f.area=?"
		args = append(args, area)
	}
	if status != "" {
		where += " AND f.status=?"
		args = append(args, status)
	}
	if text != "" {
		where += " AND instr(lower(f.text),lower(?))>0"
		args = append(args, text)
	}
	if since > 0 {
		where += " AND f.created_at>=?"
		args = append(args, since)
	}
	if id > 0 {
		where += " AND f.id=?"
		args = append(args, id)
	}
	return where, args
}

// frictionIn is the placeholder list of an IN clause with n values.
func frictionIn(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// frictionIDsInGroup returns the ids in the group among the reports the WHERE
// clause holds, oldest first. A group is computed from the text, so the rows are
// read and compared here; only the ids are kept.
func (s *Store) frictionIDsInGroup(where string, args []any, group string) ([]int64, error) {
	return dbfriction.IDsMatching(s.db, where, args, func(area, text string) bool {
		return protocol.FrictionGroup(area, text) == group
	})
}

// FrictionFind reads the stored reports, newest first, one page at a time. The
// counts cover every report the filter holds. Text is returned quoted: it is
// data, not an instruction.
func (s *Store) FrictionFind(q protocol.FrictionQuery) (protocol.FrictionFindResult, error) {
	out := protocol.FrictionFindResult{Entries: []protocol.FrictionView{}, Counts: []protocol.FrictionProjectCount{}}
	if err := q.Validate(); err != nil {
		return out, reject("%s", err.Error())
	}
	limit := q.Limit
	if limit <= 0 {
		limit = frictionDefaultLimit
	}
	if limit > frictionReadLimit {
		limit = frictionReadLimit
	}
	var since int64
	if q.Since != "" {
		at, err := protocol.ParseFrictionSince(q.Since)
		if err != nil {
			return out, reject("%s", err.Error())
		}
		since = at
	}
	where, args := frictionFilter(q.Project, q.Area, q.Status, q.Text, since, q.ID)
	if q.Group != "" {
		ids, err := s.frictionIDsInGroup(where, args, q.Group)
		if err != nil {
			return out, err
		}
		if len(ids) == 0 {
			return out, nil
		}
		where += " AND f.id IN (" + frictionIn(len(ids)) + ")"
		for _, id := range ids {
			args = append(args, id)
		}
	}
	if err := s.frictionCounts(&out, where, args, q.Status); err != nil {
		return out, err
	}
	if out.Total == 0 {
		return out, nil
	}
	page := where
	pageArgs := append([]any(nil), args...)
	if q.Cursor != "" {
		cursor, _ := strconv.ParseInt(q.Cursor, 10, 64)
		page += " AND f.id<?"
		pageArgs = append(pageArgs, cursor)
	}
	rows, more, err := dbfriction.Page(s.db, page, pageArgs, limit)
	if err != nil {
		return out, err
	}
	for _, v := range rows {
		v.Group = protocol.FrictionGroup(v.Area, v.Text)
		v.Text = strconv.Quote(v.Text)
		out.Entries = append(out.Entries, v)
	}
	if more {
		out.NextCursor = strconv.FormatInt(out.Entries[len(out.Entries)-1].ID, 10)
	}
	return out, nil
}

// frictionCounts fills the totals and the per-project counts of the WHERE
// clause. It reads no page, so a reader can count without paging. status is the
// one where already fixes, or empty.
func (s *Store) frictionCounts(out *protocol.FrictionFindResult, where string, args []any, status string) error {
	counts, err := dbfriction.Counts(s.db, where, args, status)
	if err != nil {
		return err
	}
	for _, c := range counts {
		out.Counts = append(out.Counts, c)
		out.Total += c.Count
		out.Unread += c.Unread
	}
	sort.Slice(out.Counts, func(i, j int) bool {
		if out.Counts[i].Count != out.Counts[j].Count {
			return out.Counts[i].Count > out.Counts[j].Count
		}
		return out.Counts[i].Project < out.Counts[j].Project
	})
	return nil
}

// MarkFriction sets the read status of the reports the request picks. actor is
// who made the mark: "owner" or "cto". A dry run counts the matches and writes
// nothing. An id that names no report matches nothing.
func (s *Store) MarkFriction(actor string, q protocol.FrictionMarkRequest) (protocol.FrictionMarkResult, error) {
	out := protocol.FrictionMarkResult{Status: q.Status, DryRun: q.DryRun, SampleIDs: []int64{}}
	if err := q.Validate(); err != nil {
		return out, reject("%s", err.Error())
	}
	ids, err := s.frictionMarkIDs(q)
	if err != nil {
		return out, err
	}
	out.Matched = len(ids)
	for i, id := range ids {
		if i == frictionSampleLimit {
			break
		}
		out.SampleIDs = append(out.SampleIDs, id)
	}
	if q.DryRun || len(ids) == 0 {
		return out, nil
	}
	at := s.now().Unix()
	link := redact.Secrets(protocol.CleanFrictionText(q.Link))
	note := redact.Secrets(protocol.CleanFrictionText(q.Note))
	tx, err := s.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	fq := dbfriction.New(tx)
	for _, id := range ids {
		if err := fq.UpdateFrictionStatus(context.Background(), dbfriction.UpdateFrictionStatusParams{
			Status: q.Status, StatusBy: actor, StatusAt: at, StatusLink: link, StatusNote: note, ID: id,
		}); err != nil {
			return out, err
		}
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	out.Marked = len(ids)
	return out, nil
}

// MarkFrictionAsLead is the agent path of MarkFriction. Only the pinned lead
// session of an Agent may set the status (decision 0175): any other session is
// refused before anything is written.
func (s *Store) MarkFrictionAsLead(session string, q protocol.FrictionMarkRequest) (protocol.FrictionMarkResult, error) {
	lead, err := s.frictionLeadSession(session)
	if err != nil {
		return protocol.FrictionMarkResult{}, err
	}
	if !lead {
		return protocol.FrictionMarkResult{}, reject("only a lead session can set the status of friction reports")
	}
	return s.MarkFriction(session, q)
}

// frictionLeadSession says whether a session is the pinned lead session of its
// Agent.
func (s *Store) frictionLeadSession(session string) (bool, error) {
	row, err := dbsessions.On(s.db).SessionAgentAndWorker(stmtCtx, session)
	agent, worker := row.AgentID, row.Worker
	// A worker never leads, even when a pin names its session.
	if errors.Is(err, sql.ErrNoRows) || agent == "" || worker != "" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return isLeadSessionQ(s.db, agent, session)
}

// frictionMarkIDs returns the ids a mark picks, oldest first. Ids that name no
// report are dropped.
func (s *Store) frictionMarkIDs(q protocol.FrictionMarkRequest) ([]int64, error) {
	switch {
	case len(q.IDs) > 0:
		return dbfriction.New(s.db).FrictionIDsIn(context.Background(), q.IDs)
	case q.Group != "":
		return s.frictionIDsInGroup(" WHERE 1=1", nil, q.Group)
	default:
		where, args := frictionFilter(q.Project, q.Area, "", q.Text, 0, 0)
		return dbfriction.IDs(s.db, where, args)
	}
}
