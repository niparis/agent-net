package daemon

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/niparis/agent-net/internal/protocol"
)

// sessionLeadCall serves MethodSessionLead. A session asks for its own lead,
// so the Claude Code hint hook can send a denied step there. It is a
// read: it changes nothing. A plugin or MCP client is bound to its session; the
// command line names the harness and native ID of the session it runs for.
func (lc *localConn) sessionLeadCall(ctx context.Context, client string, ls *localSession, raw json.RawMessage) (any, error) {
	var p protocol.SessionLeadRequest
	if json.Unmarshal(raw, &p) != nil {
		return nil, errors.New("bad session_lead params")
	}
	d := lc.d
	if client == "cli" {
		d.mu.Lock()
		ls = d.sessions[key(p.Harness, p.NativeID)]
		d.mu.Unlock()
		if ls == nil || p.NativeID == "" {
			return protocol.SessionLeadResult{}, nil // not a session of this daemon: silent
		}
	} else if ls == nil {
		return nil, errors.New("this method needs a bound session")
	}
	sid := d.currentSessionID(ls)
	if sid == "" {
		return protocol.SessionLeadResult{}, nil
	}
	data, err := d.call(ctx, "query.session_lead", protocol.QuerySessionLead{SessionID: sid})
	if err != nil {
		return protocol.SessionLeadResult{}, err
	}
	var res protocol.SessionLeadResult
	err = json.Unmarshal(data, &res)
	return res, err
}
