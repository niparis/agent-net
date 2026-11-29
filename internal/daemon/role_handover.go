package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Shared role conversation tracking and harness-switch handover (decision
// 0203). Every managed role (CTO, chief of staff, or any custom roleSpec)
// stores one conversation per harness in session_conversations and writes a
// mechanical handover note to gateway notes on switch.

// roleConversationFresh is how long a stored role conversation stays resumable
// after its last turn before a harness switch starts a fresh conversation.
const roleConversationFresh = ctoConversationFresh

// roleHandoverRequest describes a harness switch for any managed role session.
type roleHandoverRequest struct {
	Spec      roleSpec
	SessionID string
	From      string
	To        string
	LocalWork string
	Extra     string
	// Mechanical, when set, builds the mechanical layer in place of the generic
	// one. The CTO passes its own layout, so its note keeps its exact text.
	Mechanical func(ctx context.Context, at time.Time) string
}

// roleHandoverResult reports the handover note written and whether the target
// harness has a fresh conversation to resume. At and Body are the note's time
// and mechanical layer, for a caller that adds a model layer to the same note.
type roleHandoverResult struct {
	NoteName string
	At       time.Time
	Body     string
	NativeID string
	Resumed  bool
}

// roleConversation returns the stored native conversation ID for sessionID on
// harness, or "" when none is stored.
func (d *Daemon) roleConversation(sessionID, harness string) (string, error) {
	if sessionID == "" || harness == "" {
		return "", nil
	}
	var id string
	err := d.st.db.QueryRow(`SELECT native_id FROM session_conversations WHERE session_id=? AND harness=?`, sessionID, harness).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// setRoleConversation stores the native conversation of sessionID on harness
// and marks it used now. An empty native ID clears the stored conversation.
func (d *Daemon) setRoleConversation(sessionID, harness, native string) error {
	if sessionID == "" || harness == "" {
		return errors.New("role conversation requires session_id and harness")
	}
	_, err := d.st.db.Exec(`INSERT INTO session_conversations(session_id,harness,native_id,updated_at) VALUES(?,?,?,?)
ON CONFLICT(session_id,harness) DO UPDATE SET native_id=excluded.native_id, updated_at=excluded.updated_at`,
		sessionID, harness, native, d.ctoNowTime().UnixNano())
	return err
}

// touchRoleConversation marks a live role conversation as used now so a switch
// back within roleConversationFresh resumes it.
func (d *Daemon) touchRoleConversation(sessionID, harness string) error {
	if sessionID == "" || harness == "" {
		return nil
	}
	_, err := d.st.db.Exec(`UPDATE session_conversations SET updated_at=? WHERE session_id=? AND harness=? AND native_id<>''`,
		d.ctoNowTime().UnixNano(), sessionID, harness)
	return err
}

// rekeyRoleConversations moves stored harness conversations from before keys to
// to without overwriting existing rows under to.
func (d *Daemon) rekeyRoleConversations(to string, before ...string) error {
	return rekeySessionConversations(d.st.db, to, before...)
}

// rekeySessionConversations is rekeyRoleConversations on the database itself,
// so the state migration can run it before a daemon exists. Each old row is
// copied to the new key, with its age, and dropped.
func rekeySessionConversations(db *sql.DB, to string, before ...string) error {
	if to == "" {
		return nil
	}
	var from []string
	for _, id := range before {
		if id != "" && id != to {
			from = append(from, id)
		}
	}
	if len(from) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, old := range from {
		if _, err = tx.Exec(`INSERT OR IGNORE INTO session_conversations(session_id,harness,native_id,updated_at)
SELECT ?,harness,native_id,updated_at FROM session_conversations WHERE session_id=?`, to, old); err != nil {
			return err
		}
		if _, err = tx.Exec(`DELETE FROM session_conversations WHERE session_id=?`, old); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// roleSwitchConversation checks session_conversations for sessionID on harness.
// A conversation used within roleConversationFresh is returned to resume; an
// older one is cleared so the target harness starts fresh from the handover note.
func (d *Daemon) roleSwitchConversation(sessionID, harness string) (nativeID string, resumed bool, err error) {
	native, fresh, err := d.roleConversationFreshness(sessionID, harness)
	if err != nil || native == "" {
		return "", false, err
	}
	if fresh {
		return native, true, nil
	}
	if err := d.setRoleConversation(sessionID, harness, ""); err != nil {
		return "", false, err
	}
	return "", false, nil
}

// roleConversationFreshness reads the stored conversation of sessionID on
// harness and says whether it was used within roleConversationFresh. It reads
// the database only.
func (d *Daemon) roleConversationFreshness(sessionID, harness string) (native string, fresh bool, err error) {
	if sessionID == "" || harness == "" {
		return "", false, nil
	}
	var updated int64
	err = d.st.db.QueryRow(`SELECT native_id, updated_at FROM session_conversations WHERE session_id=? AND harness=?`, sessionID, harness).Scan(&native, &updated)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && native == "") {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	age := d.ctoNowTime().UnixNano() - updated
	return native, age >= 0 && age <= int64(roleConversationFresh), nil
}

// handoverNoteName formats a unique gateway note name for a handover at at.
// Nanoseconds keep two handovers in one millisecond apart so no handover is
// overwritten.
func handoverNoteName(at time.Time) string {
	return "handover-" + at.UTC().Format("20060102-150405.000000000")
}

// roleHandover writes a mechanical handover note for a managed role switching
// from one harness to another, then checks or prunes the target harness row in
// session_conversations.
func (d *Daemon) roleHandover(ctx context.Context, req roleHandoverRequest) (roleHandoverResult, error) {
	if req.SessionID == "" {
		return roleHandoverResult{}, errors.New("role handover requires session_id")
	}
	if req.From == "" || req.To == "" {
		return roleHandoverResult{}, errors.New("role handover requires source and target harnesses")
	}
	now := d.ctoNowTime()
	name := handoverNoteName(now)
	var body string
	if req.Mechanical != nil {
		body = req.Mechanical(ctx, now)
	} else {
		body = d.roleMechanicalHandover(ctx, req, now)
	}
	// The note is written before the target's conversation is checked, so a
	// failed note leaves the conversation where it was.
	if err := d.writeRoleHandoverNote(ctx, req.SessionID, name, req.From, req.To, now, body); err != nil {
		return roleHandoverResult{}, err
	}
	nativeID, resumed, err := d.roleSwitchConversation(req.SessionID, req.To)
	if err != nil {
		return roleHandoverResult{}, err
	}
	return roleHandoverResult{
		NoteName: name,
		At:       now,
		Body:     body,
		NativeID: nativeID,
		Resumed:  resumed,
	}, nil
}

// writeHandoverNote stores the handover under its name. The same name again
// updates that note, so the second write adds the model layer to the first.
func (d *Daemon) writeHandoverNote(ctx context.Context, sid, name, from, to string, at time.Time, body string) error {
	req := protocol.NoteWriteFrame{NoteWriteRequest: protocol.NoteWriteRequest{
		Name:        name,
		Description: fmt.Sprintf("Handover from %s to %s at %s UTC", from, to, at.UTC().Format("2006-01-02 15:04")),
		Body:        body,
		Scope:       protocol.NoteScopeAgent,
		Kind:        protocol.StandingKindFact,
	}, Session: sid}
	if _, err := d.call(ctx, "note.write", req); err != nil {
		return fmt.Errorf("write handover note %s: %w", name, oldGateway(err))
	}
	return nil
}

// writeRoleHandoverNote stores a role's handover note in agent scope when the
// session has a graph agent (such as the CTO), falling back to project scope
// for roles started in their own folder without a dedicated agent node yet.
func (d *Daemon) writeRoleHandoverNote(ctx context.Context, sid, name, from, to string, at time.Time, body string) error {
	err := d.writeHandoverNote(ctx, sid, name, from, to, at, body)
	if err == nil || !strings.Contains(err.Error(), "has no agent") {
		return err
	}
	req := protocol.NoteWriteFrame{NoteWriteRequest: protocol.NoteWriteRequest{
		Name:        name,
		Description: fmt.Sprintf("Handover from %s to %s at %s UTC", from, to, at.UTC().Format("2006-01-02 15:04")),
		Body:        body,
		Scope:       protocol.NoteScopeProject,
		Kind:        protocol.StandingKindFact,
	}, Session: sid}
	if _, err := d.call(ctx, "note.write", req); err != nil {
		return fmt.Errorf("write handover note %s: %w", name, oldGateway(err))
	}
	return nil
}

// mechanicalHandoverOptions configures the shared deterministic handover body
// rendered for both generic role switches and CTO switches.
type mechanicalHandoverOptions struct {
	Header       string
	WorkersTitle string
	ChangesTitle string
	LocalWork    string
	WorkNote     string
	Extra        string
}

// buildMechanicalHandover builds the deterministic handover layer from gateway
// reads and caller-supplied harness state. Each read failure degrades to a line
// so one error never drops the whole note.
func (d *Daemon) buildMechanicalHandover(ctx context.Context, sid, from string, opts mechanicalHandoverOptions) string {
	var b strings.Builder
	if opts.Header != "" {
		b.WriteString(opts.Header)
		b.WriteString("\n\n")
	}
	workersTitle := opts.WorkersTitle
	if workersTitle == "" {
		workersTitle = "Workers started that are not done"
	}
	changesTitle := opts.ChangesTitle
	if changesTitle == "" {
		changesTitle = "Changes submitted that are not done"
	}
	workers, err := d.handoverWorkers(ctx, sid)
	writeHandoverSection(&b, workersTitle, workers, err)

	changes, err := d.handoverChanges(ctx, sid)
	writeHandoverSection(&b, changesTitle, changes, err)

	work := strings.TrimSpace(opts.LocalWork)
	if work == "" {
		work = "none reported"
	}
	if opts.WorkNote != "" {
		fmt.Fprintf(&b, "Harness-local work (%s): %s. %s\n", from, work, opts.WorkNote)
	} else {
		fmt.Fprintf(&b, "Harness-local work (%s): %s.\n", from, work)
	}
	if opts.Extra != "" {
		b.WriteString("\n")
		b.WriteString(opts.Extra)
	}
	return b.String()
}

// roleMechanicalHandover builds the deterministic handover body from gateway
// reads and caller-supplied harness state. Each read failure degrades to a line
// so one error never blocks the switch.
func (d *Daemon) roleMechanicalHandover(ctx context.Context, req roleHandoverRequest, at time.Time) string {
	label := req.Spec.errorLabel()
	if strings.TrimSpace(label) == "" || label == "the " {
		label = "role session"
	}
	extra := ""
	if trimmed := strings.TrimSpace(req.Extra); trimmed != "" {
		extra = trimmed + "\n"
	}
	return d.buildMechanicalHandover(ctx, req.SessionID, req.From, mechanicalHandoverOptions{
		Header:    fmt.Sprintf("Handover for %s from %s to %s at %s UTC.", label, req.From, req.To, at.UTC().Format("2006-01-02 15:04")),
		LocalWork: req.LocalWork,
		Extra:     extra,
	})
}

// writeHandoverSection writes one titled list. A read error takes the place of
// the list.
func writeHandoverSection(b *strings.Builder, title string, lines []string, err error) {
	fmt.Fprintf(b, "%s (%d):\n", title, len(lines))
	if err != nil {
		fmt.Fprintf(b, "- could not read it: %v\n", err)
	}
	for _, line := range lines {
		fmt.Fprintf(b, "- %s\n", line)
	}
	b.WriteString("\n")
}

// handoverWorkers lists the workers started by sid that are still online.
func (d *Daemon) handoverWorkers(ctx context.Context, sid string) ([]string, error) {
	res, err := d.workersView(ctx, protocol.WorkersQuery{})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, w := range res.Workers {
		if w.Owner == sid && w.Online {
			out = append(out, fmt.Sprintf("%s %s (%s, %s)", w.SessionID, firstLineOf(w.Title), w.Project, w.Status))
		}
	}
	return out, nil
}

// handoverChanges lists the changes submitted by sid that are open or merged.
func (d *Daemon) handoverChanges(ctx context.Context, sid string) ([]string, error) {
	res, err := d.changesFind(ctx, sid, protocol.ChangesFindArgs{Caller: protocol.ChangesCallerMe})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, v := range res.Items {
		out = append(out, fmt.Sprintf("%s %s (%s, %s)", v.Change.ID, firstLineOf(v.Change.Title), v.Change.Project, v.Change.State))
	}
	return out, nil
}

// firstLineOf is the first line of a text, trimmed, for one line of a note.
func firstLineOf(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return strings.TrimSpace(line)
}
