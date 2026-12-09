package gateway

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// Your place (decision 0205). Every session is told the one line it needs from
// the Sessions tree: who its lead is, where its owner questions go and, for a
// member, who merges. The text is one line, built from the live tree on every
// call, so it never goes stale.

const placePrefix = "[agent-net] "

func namesLine(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// memberLead names the lead a session answers to inside its Repo, or "" when
// it has none (decision 0205): a Repo's lead, a merger, the owner, the CTO, a
// worker, and a session whose lead session is archived or replaced (nothing
// leads then, so nobody is told to hand work to it). It reads the one lead
// answer, sessionLeadQ.
func (s *Store) memberLead(session string) (lead, repoName string, err error) {
	var repo, harness, worker, cto string
	err = s.db.QueryRow(`SELECT COALESCE(repo_id,''),harness,worker,COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'') FROM sessions WHERE id=?`, session).Scan(&repo, &harness, &worker, &cto)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if repo == "" || worker != "" || protocol.IsOwner(harness) || harness == "cto" {
		return "", "", nil
	}
	if merger, err := sessionIsMergerQ(s.db, session); err != nil || merger {
		return "", "", err
	}
	pin, err := sessionLeadQ(s.db, session)
	if err != nil || pin == "" || pin == cto || pin == session {
		return "", "", err
	}
	var gone bool
	if err = s.db.QueryRow(`SELECT archived_at<>0 OR replaced_by<>'' FROM sessions WHERE id=?`, pin).Scan(&gone); err == sql.ErrNoRows {
		return "", "", nil
	}
	if err != nil || gone {
		return "", "", err
	}
	if repoName, err = repoNameQ(s.db, repo); err != nil {
		return "", "", err
	}
	return sessionLabel(s.db, pin), repoName, nil
}

// placeText is the "your place" block for one session. It is empty for the
// owner, the CTO and a session the tree puts at the top.
func (s *Store) placeText(session string) (string, error) {
	var agent, repo, harness, worker, cto, chief string
	err := s.db.QueryRow(`SELECT COALESCE(agent_id,''),COALESCE(repo_id,''),harness,COALESCE(CASE WHEN json_valid(worker) THEN json_extract(worker,'$.owner') END,''),
		COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),''),
		COALESCE((SELECT value FROM gateway_state WHERE key=?),'')
		FROM sessions WHERE id=?`, chiefSessionKey, session).Scan(&agent, &repo, &harness, &worker, &cto, &chief)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if protocol.IsOwner(harness) || harness == "cto" || session == cto {
		return "", nil
	}
	if worker != "" {
		return placePrefix + "Your caller: " + sessionLabel(s.db, worker) + ". Report to it, not to the owner.", nil
	}
	if session == chief {
		return placePrefix + "You are the chief of staff. You report to the owner.", nil
	}
	lead, err := sessionLeadQ(s.db, session)
	if err != nil {
		return "", err
	}
	var lines []string
	// A Repo's lead session sits under the CTO session, or has no parent
	// while no CTO session is registered (decision 0205).
	if lead == cto || lead == "" {
		// Only the pinned lead session leads its Agent's Repos. Another
		// session under the CTO (in no Repo, or in a Repo with no lead
		// session) is told its lead only.
		var ledRepos []repoRef
		if isPinnedLeadQ(s.db, agent, session) {
			if ledRepos, err = ledReposQ(s.db, agent); err != nil {
				return "", err
			}
		}
		if lead == "" && len(ledRepos) == 0 {
			return "", nil
		}
		for _, r := range ledRepos {
			names, err := s.repoMemberNames(r.id, agent)
			if err != nil {
				return "", err
			}
			line := "You lead repo " + r.name + "."
			if len(names) > 0 {
				line += " Members: " + namesLine(names) + "."
			}
			lines = append(lines, line)
		}
		lines = append(lines, "Your lead: the CTO. Owner questions go to the chief of staff.")
	} else {
		// The member's merge line is the charter's steps line
		// (NodeContextForMember), so it is not repeated here.
		name := sessionLabel(s.db, lead)
		lines = append(lines, "Your lead: "+name+". Owner questions go to "+name+".")
	}
	if held, err := repoHeldBack(s.db, repo); err != nil {
		return "", err
	} else if h := joinHeldBack(held); h != "" {
		lines = append(lines, "Held back from your repo: "+protocol.NeutralizeMarkers(h)+".")
	}
	return placePrefix + strings.Join(lines, " "), nil
}

// repoMemberNames lists the other agents that have sessions in a repo. A
// merger has its own Agent but is not crew the lead answers for (decision 0160).
func (s *Store) repoMemberNames(repo, ownAgent string) ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT a.display_name FROM sessions x JOIN agents a ON a.id=x.agent_id
		WHERE x.repo_id=? AND x.agent_id<>? AND a.role<>'merger' AND x.worker='' AND x.archived_at=0 AND x.harness NOT IN ('owner','cto')`, repo, ownAgent)
	if err != nil {
		return nil, err
	}
	return sortedNames(rows)
}

func sortedNames(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if n != "" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names, rows.Err()
}

// contextText is what context.get sends: the node charter, then the place.
func (s *Store) contextText(session string) (string, error) {
	place, err := s.placeText(session)
	if err != nil {
		return "", err
	}
	// A worker's brief holds its charter. Its turns carry only its caller.
	if worker, err := s.isWorkerSession(session); err != nil || worker {
		return place, err
	}
	c, err := s.resolveSessionContext(session)
	if err != nil {
		return "", err
	}
	graph, err := s.GraphFor(c.Project)
	if err != nil {
		return "", err
	}
	if c.Agent != "" {
		graph = withAgentCharter(graph, c.Project, c.AgentCharter)
	}
	lead, _, err := s.memberLead(session)
	if err != nil {
		return "", err
	}
	text := protocol.NodeContextForMember(graph, c.Project, c.Settings, lead)
	// A node's effective charter already joins the global rules and refuses. A
	// session no node covers gets the global level alone.
	if text, err = s.withGlobalLevel(text); err != nil {
		return "", err
	}
	if text != "" && place != "" {
		return place + "\n" + text, nil
	}
	return place + text, nil
}

// withAgentCharter gives the session's node the charter its Agent resolves
// to. The Agent's charter is the whole chain (global, team, repo, agent), so it
// holds the node's own values and the Agent's on top: the session reads one
// charter line, not the node's and then the Agent's again.
func withAgentCharter(g protocol.Graph, project string, agent protocol.Charter) protocol.Graph {
	for i := range g.Nodes {
		if g.Nodes[i].Name != project {
			continue
		}
		c := &g.Nodes[i].Charter
		c.Purpose, c.Maturity, c.MaturityNote = agent.Purpose, agent.Maturity, agent.MaturityNote
		c.Rules, c.FeatureRequests, c.Accepts = agent.Rules, agent.FeatureRequests, agent.Accepts
		c.Refuses, c.Escalate, c.WorkMode = agent.Refuses, agent.Escalate, agent.WorkMode
		c.Sources = agent.Sources
	}
	return g
}

// handoffNotice is the first line of a handed-off message.
func handoffNotice(lead, leadID string) string {
	return fmt.Sprintf("[agent-net] Handed off to you by %s (session %s): this request was first sent to the lead. Your reply goes to the asker directly, and the lead gets a copy.", lead, leadID)
}

// stripRoutingNote drops the lines lead routing put before a message body.
func stripRoutingNote(body string) string {
	if !strings.HasPrefix(body, "Redirected to ") {
		return body
	}
	_, rest, _ := strings.Cut(body, "\n")
	if strings.HasPrefix(rest, "You lead ") {
		_, rest, _ = strings.Cut(rest, "\n")
	}
	return rest
}

// sessionLabel is the name a session goes by in text, or its ID.
func sessionLabel(q interface{ QueryRow(string, ...any) *sql.Row }, id string) string {
	var name string
	if q.QueryRow(`SELECT COALESCE(NULLIF(s.name,''),s.id) FROM sessions s WHERE s.id=?`, id).Scan(&name) != nil || name == "" {
		return id
	}
	return name
}

// handoffCopyKey is the idempotency key of the lead's copy of a reply, so the
// gateway can find the copy it stored for a reply.
func handoffCopyKey(replyID string) string { return "handoff_copy_" + replyID }

// StoreHandoff passes a message its recipient received to another session. The
// new message keeps the original sender and conversation, so the new
// recipient's reply goes straight to the asker. The lead's own copy counts as
// answered.
func (s *Store) StoreHandoff(p protocol.MsgHandoff) (protocol.Message, error) {
	var none protocol.Message
	if p.MessageID == "" || p.Recipient == "" {
		return none, reject("hand-off needs a message and a session")
	}
	if p.Sender == p.Recipient {
		return none, reject("cannot hand a message off to yourself")
	}
	if len(p.Note) > protocol.MaxBodyBytes {
		return none, reject("note is %d bytes, the limit is %d", len(p.Note), protocol.MaxBodyBytes)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return none, err
	}
	defer tx.Rollback()
	key := "handoff_" + p.Sender + "_" + p.MessageID + "_" + p.Recipient
	if p.IdempotencyKey != "" {
		key += "_" + p.IdempotencyKey
	}
	orig, ok, err := s.message(tx, "m.id = ?", p.MessageID)
	if err != nil {
		return none, err
	}
	if !ok {
		return none, reject("unknown message %q", p.MessageID)
	}
	if first, ok, err := s.message(tx, "m.sender = ? AND m.idem_key = ?", orig.From, key); err != nil {
		return none, err
	} else if ok {
		return first, nil
	}
	if orig.To != p.Sender {
		return none, reject("message %s was not sent to you", p.MessageID)
	}
	if orig.Type == protocol.TypeReply {
		return none, reject("%s is a reply; hand off a request or a notification", p.MessageID)
	}
	if orig.From == p.Recipient {
		return none, reject("%s came from that session; reply to it instead", p.MessageID)
	}
	var n int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, p.Recipient).Scan(&n); err != nil || n == 0 {
		return none, reject("unknown session %q", p.Recipient)
	}
	if !s.allow(p.Sender) {
		return none, reject("rate limit: at most %d messages per minute per session", protocol.RatePerMinute)
	}
	lead := sessionLabel(tx, p.Sender)
	body := handoffNotice(lead, p.Sender)
	if note := strings.TrimSpace(p.Note); note != "" {
		body += "\nNote from the lead: " + note
	}
	body += "\n\n" + stripRoutingNote(orig.Body)
	now := s.now()
	m := protocol.Message{
		ID: protocol.NewID("m"), ConversationID: orig.ConversationID, From: orig.From, To: p.Recipient, Type: orig.Type,
		Body: body, Hop: orig.Hop + 1, IdempotencyKey: key, CreatedAt: now.UTC(), ExpiresAt: now.Add(protocol.DefaultTTL).UTC(),
		State: protocol.StateStored,
	}
	// The request rule from the asker to the member applies as it does to a
	// request sent straight to the member.
	if m.Type == protocol.TypeRequest {
		rule, err := requestRuleTx(tx, m.From, m.To)
		if err != nil {
			return none, err
		}
		if rule == "never" {
			return none, reject("refused by your user's rule")
		}
		if rule == "ask" {
			m.State = protocol.StateHeld
		}
	}
	workerTask := false
	if _, err = tx.Exec(`INSERT INTO messages (id, conversation_id, parent_id, sender, recipient, type, body, hop,
		idem_key, created_at, expires_at, state, sender_cto, owner_approved, worker_task, handed_off_by) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.ID, m.ConversationID, "", m.From, m.To, m.Type, m.Body, m.Hop,
		m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State, false, false, workerTask, p.Sender); err != nil {
		return none, err
	}
	if m.State == protocol.StateHeld {
		body := fmt.Sprintf("Held message %s from %s to %s needs owner approval:\n%s\nIf the owner agrees, the CTO answers it with held_answer, message_id %s, action a to deliver or r to refuse.",
			m.ID, sessionLabel(tx, m.From), sessionLabel(tx, m.To), askFirstLine(m.Body, 400), m.ID)
		if _, _, err := s.sendToChief(tx, m.From, "held:"+m.ID, body); err != nil {
			return none, err
		}
	}
	if _, err = tx.Exec(`UPDATE messages SET state = ? WHERE id = ? AND state IN (?,?,?,?)`,
		protocol.StateReplied, orig.ID, protocol.StateStored, protocol.StateDispatched, protocol.StateDelivered, protocol.StateHeldBySession); err != nil {
		return none, err
	}
	if _, err = tx.Exec(`DELETE FROM delivery_retries WHERE message_id=? AND EXISTS (SELECT 1 FROM messages WHERE id=? AND state='replied')`, orig.ID, orig.ID); err != nil {
		return none, err
	}
	s.event(tx, "msg.handoff", "", p.Sender, m.ID, strings.TrimPrefix(pairs("from", orig.ID, "to", m.To, "bytes", len(m.Body)), " "))
	if err = tx.Commit(); err != nil {
		return none, err
	}
	s.logMessage(m)
	out, _, err := s.Message(m.ID)
	return out, err
}

// storeHandoffCopy stores the lead's copy of a reply to a handed-off message,
// in the transaction that stores the reply. It does nothing for other replies.
func (s *Store) storeHandoffCopy(tx *sql.Tx, parentID string, reply protocol.Message) error {
	var lead string
	if err := tx.QueryRow(`SELECT handed_off_by FROM messages WHERE id=?`, parentID).Scan(&lead); err != nil || lead == "" {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	body := fmt.Sprintf("[agent-net] Copy of %s's reply to %s, on the request you handed off (message %s). This is for your information; the asker already has it.\n\n%s",
		sessionLabel(tx, reply.From), sessionLabel(tx, reply.To), parentID, reply.Body)
	now := s.now()
	_, err := tx.Exec(`INSERT INTO messages (id, conversation_id, parent_id, sender, recipient, type, body, hop,
		idem_key, created_at, expires_at, state, sender_cto, owner_approved, worker_task, handed_off_by) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		protocol.NewID("m"), reply.ConversationID, "", reply.From, lead, protocol.TypeNotification, body, reply.Hop+1,
		handoffCopyKey(reply.ID), now.UnixNano(), now.Add(protocol.DefaultTTL).UnixNano(), protocol.StateStored, false, false, false, "")
	return err
}

// HandoffCopy returns the lead's copy of a reply, if the gateway stored one.
func (s *Store) HandoffCopy(replyID string) (protocol.Message, bool, error) {
	var sender string
	if err := s.db.QueryRow(`SELECT sender FROM messages WHERE id=?`, replyID).Scan(&sender); err != nil {
		if err == sql.ErrNoRows {
			return protocol.Message{}, false, nil
		}
		return protocol.Message{}, false, err
	}
	return s.message(s.db, "m.sender = ? AND m.idem_key = ?", sender, handoffCopyKey(replyID))
}

// isPinnedLeadQ says whether session is the Agent's pinned lead session.
func isPinnedLeadQ(q leadDB, agent, session string) bool {
	var pinned string
	_ = q.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id=?`, agent).Scan(&pinned)
	return pinned == session
}

// isWorkerSession says whether a session is an agent-net worker.
func (s *Store) isWorkerSession(session string) (bool, error) {
	var worker bool
	err := s.db.QueryRow(`SELECT worker<>'' FROM sessions WHERE id=?`, session).Scan(&worker)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return worker, err
}
