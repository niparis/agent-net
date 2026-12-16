package gateway

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	dbapps "github.com/niparis/agent-net/internal/db/apps"
	dborg "github.com/niparis/agent-net/internal/db/org"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// A bot app may act under several names (decision 0118). Each distinct name of
// an app has its own bot session and its own agent node, so a message shows who
// sent it and a reply comes back to that name only. A call without a name keeps
// the app's shared session. The name is a label, not a security boundary: every
// name of an app has the same token and the same grants.
//
// A named session is a row of sessions with harness "bot", node_id the app ID
// and native_id "as:<key>", where key is the name folded to lower case. Its
// agent node is a row of agents with role "bot" and the ID "<app ID>/<key>", so
// the node is a child of the app's node by its ID. Triggers (botNamesTriggers)
// rename and archive these nodes with the app.

const (
	botNameMaxLen   = 32
	botNameHeader   = "X-Agent-Net-As"
	botNameClientAs = "as:"
	botNativePrefix = "as:"
)

// parseBotName checks a name and returns it cleaned (spaces trimmed and
// collapsed) with its key (lower case). A name is 1 to 32 characters: letters,
// digits, space, - and _.
func parseBotName(raw string) (name, key string, err error) {
	bad := fmt.Errorf("as must be 1 to %d characters: letters, digits, space, - and _", botNameMaxLen)
	if utf8.RuneCountInString(raw) > botNameMaxLen {
		return "", "", bad
	}
	for _, r := range raw {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '-' || r == '_') {
			return "", "", bad
		}
	}
	name = strings.Join(strings.Fields(raw), " ")
	if name == "" {
		return "", "", bad
	}
	return name, strings.ToLower(name), nil
}

// botCallName finds the name a call acts under: the per-call as argument, else
// the X-Agent-Net-As header, else a clientInfo name written "as:<name>". An
// empty result is the shared session. A clientInfo name without the "as:"
// marker is an ordinary client name (such as "Cursor") and is ignored, so no
// existing bot changes session.
func botCallName(in map[string]any, req *mcp.CallToolRequest) (string, error) {
	if v, ok := in["as"]; ok {
		s, isString := v.(string)
		if !isString {
			return "", fmt.Errorf("as must be a string")
		}
		return s, nil
	}
	if req != nil && req.Extra != nil {
		if h := headerValue(req.Extra.Header, botNameHeader); h != "" {
			return h, nil
		}
	}
	if req != nil && req.Session != nil {
		if p := req.Session.InitializeParams(); p != nil && p.ClientInfo != nil {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(p.ClientInfo.Name), botNameClientAs); ok {
				return rest, nil
			}
		}
	}
	return "", nil
}

func headerValue(h http.Header, name string) string {
	if h == nil {
		return ""
	}
	return strings.TrimSpace(h.Get(name))
}

// touchBotNamed returns the session of one name of an active bot app, and
// creates it, with its agent node, on first use.
func (s *Store) touchBotNamed(app App, raw string) (string, error) {
	name, key, err := parseBotName(raw)
	if err != nil {
		return "", err
	}
	now := s.now().UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var appName string
	if appName, err = dbapps.On(tx).BotAppName(stmtCtx, app.ID); err != nil {
		return "", fmt.Errorf("app is not active")
	}
	agent := app.ID + "/" + key
	display := name + " (" + appName + ")"
	if err = dborg.New(tx).InsertBotAgent(stmtCtx, dborg.InsertBotAgentParams{ID: agent, DisplayName: display, CreatedAt: now, UpdatedAt: now}); err != nil {
		return "", err
	}
	id := protocol.NewID("s")
	q := dbsessions.On(tx)
	if err = q.TouchBotAliasSession(stmtCtx, dbsessions.TouchBotAliasSessionParams{ID: id, NodeID: app.ID, NativeID: botNativePrefix + key, Name: display,
		LastSeen: now, LastActive: now, CreatedAt: now, AgentID: sql.NullString{String: agent, Valid: true}}); err != nil {
		return "", err
	}
	if id, err = q.BotSessionID(stmtCtx, dbsessions.BotSessionIDParams{NodeID: app.ID, NativeID: botNativePrefix + key}); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// botNames lists the names each app has used, sorted, without the app suffix.
func (s *Store) botNames() (map[string][]string, error) {
	rows, err := dbsessions.On(s.db).BotAliasNames(stmtCtx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, r := range rows {
		out[r.NodeID] = append(out[r.NodeID], strings.TrimSuffix(r.Name, " ("+r.AppName+")"))
	}
	return out, nil
}
