package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	dbmessages "github.com/niparis/agent-net/internal/db/messages"
	"github.com/niparis/agent-net/internal/protocol"
)

// Decision 0196: the owner has no Desk. The few gateway events that genuinely
// need the owner's attention (held messages, @owner delivery steps and
// permission proposals) send one plain message to the CTO session (or log when
// there is no CTO).

// askDB is what both *sql.DB and *sql.Tx offer.
type askDB interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// askDBX is an askDB seen through the context-first handle the messages domain
// takes. A session store callback hands the plain interface (AskDB), and the
// statements of internal/db/messages take the context one.
type askDBX struct{ db askDB }

func (a askDBX) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	return a.db.Exec(query, args...)
}

func (a askDBX) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	return a.db.Query(query, args...)
}

func (a askDBX) QueryRowContext(_ context.Context, query string, args ...any) *sql.Row {
	return a.db.QueryRow(query, args...)
}

// PrepareContext is part of the generated handle interface and no messages
// statement prepares. It never runs.
func (a askDBX) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errors.New("the messages domain does not prepare statements")
}

// agentNetSender is the reserved sender of gateway-generated messages.
const agentNetSender = "agent-net"

// ownerItemKeyPrefix starts the idempotency key of a message an owner item sends.
const ownerItemKeyPrefix = "owner_item:"

// askFirstLine is the first line of s, cut to max runes.
func askFirstLine(s string, max int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	s = strings.TrimSpace(protocol.CleanWaitingText(s))
	if r := []rune(s); len(r) > max {
		s = string(r[:max-1]) + "…"
	}
	return s
}

// sendToCTO stores one plain message to the CTO session in db, or logs when
// none is registered. A session's item goes as its own request; the CTO cannot
// send itself one, so its items go as a notice from agent-net. If ref is
// non-empty, duplicate sends with the same ref and normalized body are ignored.
// Messages stored inside a transaction are dispatched on the next tick by
// dispatchOwnerItems.
func (s *Store) sendToCTO(db askDB, from, ref, body string) (protocol.Message, bool, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return protocol.Message{}, false, nil
	}
	cto, err := ctoSessionQ(db)
	if err != nil {
		return protocol.Message{}, false, err
	}
	if cto == "" {
		if s.logf != nil {
			s.logf("cto.no_cto", "from", from, "ref", ref, "text", askFirstLine(body, 160))
		}
		return protocol.Message{}, false, nil
	}
	typ := protocol.TypeRequest
	if from == "" || from == agentNetSender || from == cto {
		from, typ = agentNetSender, protocol.TypeNotification
	} else {
		var known int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id=?`, from).Scan(&known); err != nil {
			return protocol.Message{}, false, err
		}
		if known == 0 {
			from, typ = agentNetSender, protocol.TypeNotification
		}
	}
	return s.storeOwnerNotice(db, from, cto, typ, ref, body)
}

// sendToLeadOrCTO sends one idempotent agent-net notification to the online
// repo lead of project when one exists (and is not excludeSession), otherwise
// falls back to the CTO session via sendToCTO (skipping if the CTO itself is
// excludeSession).
func (s *Store) sendToLeadOrCTO(db askDB, project, excludeSession, ref, body string) (protocol.Message, bool, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return protocol.Message{}, false, nil
	}
	if project != "" {
		lead, err := onlineProjectLeadSession(db, project)
		if err != nil {
			return protocol.Message{}, false, err
		}
		if lead != "" && lead != excludeSession {
			return s.storeOwnerNotice(db, agentNetSender, lead, protocol.TypeNotification, ref, body)
		}
	}
	if excludeSession != "" {
		cto, err := ctoSessionQ(db)
		if err != nil {
			return protocol.Message{}, false, err
		}
		if cto == excludeSession {
			return protocol.Message{}, false, nil
		}
	}
	return s.sendToCTO(db, agentNetSender, ref, body)
}

// onlineProjectLeadSession returns the online pinned lead session for project's
// repo lead.
func onlineProjectLeadSession(db askDB, project string) (string, error) {
	var id string
	err := db.QueryRow(`SELECT s.id FROM repos r
		JOIN agents a ON a.id=r.lead_agent_id
		JOIN sessions s ON s.id=a.lead_session
		WHERE r.id=? AND a.tombstone=0 AND s.online=1 AND s.archived_at=0 AND s.worker='' LIMIT 1`, project).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *Store) storeOwnerNotice(db askDB, from, to, typ, ref, body string) (protocol.Message, bool, error) {
	key := ownerItemKeyPrefix + protocol.NewID("k")
	if ref != "" {
		sum := sha256.Sum256([]byte(protocol.NormalizeAskText(body)))
		key = ownerItemKeyPrefix + ref + ":" + hex.EncodeToString(sum[:6])
		sent, err := dbmessages.NoticeByKey(askDBX{db}, from, key)
		if err == nil {
			return protocol.Message{ID: sent, From: from, To: to, Type: typ}, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return protocol.Message{}, false, err
		}
	}
	if len(body) > protocol.MaxBodyBytes {
		body = strings.ToValidUTF8(body[:protocol.MaxBodyBytes], "")
	}
	now := s.now().UTC()
	m := protocol.Message{
		ID: protocol.NewID("m"), ConversationID: protocol.NewID("c"),
		From: from, To: to, Type: typ, Body: body, IdempotencyKey: key,
		CreatedAt: now, ExpiresAt: now.Add(protocol.DefaultTTL), State: protocol.StateStored,
	}
	if err := dbmessages.InsertNotification(askDBX{db}, m); err != nil {
		return protocol.Message{}, false, err
	}
	if s.logf != nil {
		s.logf("cto.notice", "from", from, "to", to, "ref", ref, "message", m.ID)
	}
	return m, true, nil
}

// dispatchOwnerItems dispatches stored owner items written inside a store
// transaction.
func (g *Gateway) dispatchOwnerItems(ctx context.Context) {
	rows, err := g.store.db.Query(msgSelect+` WHERE m.state=? AND m.idem_key LIKE ?`, protocol.StateStored, ownerItemKeyPrefix+"%")
	if err != nil {
		return
	}
	var msgs []protocol.Message
	for rows.Next() {
		if m, err := scanMessage(rows); err == nil {
			msgs = append(msgs, m)
		}
	}
	rows.Close()
	for _, m := range msgs {
		g.dispatch(ctx, m)
	}
}

// ctoOpCallText is the exact CTO call an owner item or log line names:
// cto_op with the method and its arguments.
func ctoOpCallText(method string, args map[string]any) string {
	return "cto_op " + callArgsText(struct {
		Method string         `json:"method"`
		Args   map[string]any `json:"args"`
	}{method, args})
}

// callArgsText is the JSON of a call an agent is asked to make. It leaves <, >
// and & as typed: the reader is an agent, not a web page.
func callArgsText(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}
