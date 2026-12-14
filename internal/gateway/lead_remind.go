package gateway

import (
	"database/sql"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A redirected request can leave its sender with no answer. The
// sender hears once, after the ordinary reminder grace, through the same nudge
// path as the other automatic notices (decision 0134). An owner-approved
// request also reaches the CTO, who curates what waits on the owner.

// redirectReminderPrefix marks agent-net's notice that a routed request has no
// reply. The ordinary notice and the CTO's copy have distinct keys.
const redirectReminderPrefix = "redirect-reminder"

// redirectReminderKind is the nudge kind, so the CTO can pause it.
const redirectReminderKind = "redirect_reminder"

// needsRedirectReminderCheck tells whether a queued message is a redirect
// notice, which is only delivered while its request is still open.
func needsRedirectReminderCheck(m protocol.Message) bool {
	return m.From == "agent-net" && strings.HasPrefix(m.IdempotencyKey, redirectReminderPrefix)
}

// routedRequest is a request lead routing redirected.
const routedRequest = ` FROM messages q JOIN sessions src ON src.id=q.sender JOIN sessions dst ON dst.id=q.recipient
 WHERE q.type='request' AND q.state IN ('stored','dispatched','delivered')
  AND q.sender<>'agent-net' AND q.expires_at>?
  AND q.body LIKE 'Redirected to %'
  AND NOT EXISTS (SELECT 1 FROM messages r WHERE r.conversation_id=q.conversation_id
   AND r.type IN ` + answeredTypesSQL + ` AND r.created_at>=q.created_at)`

// redirectReminderEligible rechecks one notice at dispatch: the request may
// have been answered after the notice was built.
func (s *Store) redirectReminderEligible(id string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*)`+routedRequest+` AND q.id=?`, s.now().UnixNano(), id).Scan(&n)
	return n == 1, err
}

// redirectReminders stores the notices a pass makes. It runs in the reminder
// transaction, after the reply reminders, and uses that reminder's grace.
func (s *Store) redirectReminders(tx *sql.Tx) ([]protocol.Message, error) {
	now := s.now()
	rows, err := tx.Query(`SELECT q.id,q.conversation_id,q.sender,q.recipient,q.created_at,q.owner_approved,
	 COALESCE(NULLIF(src.name,''),q.sender),
	 COALESCE(NULLIF(dst.name,''),q.recipient),
	 src.harness`+routedRequest+` AND q.created_at>=? AND q.created_at<?`, now.UnixNano(),
		now.Add(-reminderWindow).UnixNano(), now.Add(-reminderGrace).UnixNano())
	if err != nil {
		return nil, err
	}
	type routed struct {
		id, conv, sender, recipient, senderName, recipientName, harness string
		created                                                         int64
		ownerApproved                                                   bool
	}
	var candidates []routed
	for rows.Next() {
		var r routed
		if err := rows.Scan(&r.id, &r.conv, &r.sender, &r.recipient, &r.created, &r.ownerApproved, &r.senderName, &r.recipientName, &r.harness); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var out []protocol.Message
	for _, r := range candidates {
		if r.harness == protocol.OwnerHarness || r.harness == "bot" || r.harness == "cto" {
			continue
		}
		age := formatAge(now.Sub(time.Unix(0, r.created)))
		body := fmt.Sprintf("[agent-net] Your request %s was redirected to %s and has no reply after %s.\nIf it still matters, ask again or ask your lead. This is a notice from agent-net. No reply is needed.",
			r.id, protocol.NeutralizeMarkers(html.EscapeString(protocol.CleanWaitingText(r.recipientName))), age)
		m, stored, err := s.storeRedirectReminder(tx, r.conv, r.id, r.sender, body, redirectReminderPrefix+":"+r.id)
		if err != nil {
			return nil, err
		}
		if stored {
			out = append(out, m)
		}
		if !r.ownerApproved {
			continue
		}
		cto, err := ctoSessionQ(tx)
		if err != nil {
			return nil, err
		}
		if cto == "" || cto == r.sender {
			continue
		}
		body = fmt.Sprintf("[agent-net] The owner approved request %s from %s, but it has no reply after %s. It was redirected to %s. Check whether the asker is stuck.",
			r.id, protocol.NeutralizeMarkers(html.EscapeString(protocol.CleanWaitingText(r.senderName))), age,
			protocol.NeutralizeMarkers(html.EscapeString(protocol.CleanWaitingText(r.recipientName))))
		m, stored, err = s.storeRedirectReminder(tx, r.conv, r.id, cto, body, redirectReminderPrefix+"-cto:"+r.id)
		if err != nil {
			return nil, err
		}
		if stored {
			out = append(out, m)
		}
	}
	return out, nil
}

// storeRedirectReminder writes one notice unless its request changed.
func (s *Store) storeRedirectReminder(tx *sql.Tx, conv, request, to, body, key string) (protocol.Message, bool, error) {
	var none protocol.Message
	now := s.now()
	m := protocol.Message{ID: protocol.NewID("m"), ConversationID: conv, ParentID: request,
		From: "agent-net", FromName: "agent-net", FromHarness: "agent-net", To: to, Type: protocol.TypeNotification,
		Body: body, IdempotencyKey: key, CreatedAt: now.UTC(), ExpiresAt: now.Add(protocol.DefaultTTL).UTC(), State: protocol.StateStored}
	res, err := tx.Exec(`INSERT OR IGNORE INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		VALUES(?,?,?,?,?,?,?,0,?,?,?,?)`, m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body,
		m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State)
	if err != nil {
		return none, false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return none, false, err
	}
	s.event(tx, "msg.stored", "", m.From, m.ID, "type=notification by=agent-net redirect="+request)
	return m, true, nil
}

// formatAge writes a duration in the compact form the notices use.
func formatAge(d time.Duration) string {
	d = d.Round(time.Second)
	if d <= 0 {
		return "0s"
	}
	if d >= time.Hour {
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		s := int((d % time.Minute) / time.Second)
		if m == 0 && s == 0 {
			return fmt.Sprintf("%dh", h)
		}
		if s == 0 {
			return fmt.Sprintf("%dh%dm", h, m)
		}
		return fmt.Sprintf("%dh%dm%ds", h, m, s)
	}
	if d >= time.Minute {
		m := int(d / time.Minute)
		s := int((d % time.Minute) / time.Second)
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm%ds", m, s)
	}
	return fmt.Sprintf("%ds", int(d/time.Second))
}
