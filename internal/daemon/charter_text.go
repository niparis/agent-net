package daemon

import (
	"context"
	"errors"

	"github.com/niparis/agent-net/internal/protocol"
)

// joinCharter puts the node's context and the agent's charter in one text.
func joinCharter(node, agent string) string {
	switch {
	case node != "" && agent != "":
		return node + "\n" + agent
	case node != "":
		return node
	}
	return agent
}

// charterTextCall serves MethodCharterText. It is for the tools of a session,
// not for the command line.
func (lc *localConn) charterTextCall(ctx context.Context, client string, ls *localSession) (any, error) {
	if client == "cli" {
		return nil, errors.New("charter text is for session tools")
	}
	return protocol.CharterTextResult{Text: lc.d.charterTextFor(ctx, ls)}, nil
}

// charterTextFor is the charter text for a session: its node and its agent. A
// connection with no registered session gets no charter.
func (d *Daemon) charterTextFor(ctx context.Context, ls *localSession) string {
	if ls != nil && charterEveryTurn(ls.info.Harness) {
		return ""
	}
	if ls != nil {
		// The turn answer (policyOf) already holds the node charter, the agent's
		// charter. A session start reuses it, so the gateway is
		// read once for both.
		if sid := d.currentSessionID(ls); sid != "" {
			if got, ok := d.policyOf(ctx, sid); ok {
				if text := got.Charter; text != "" {
					if ls.info.Harness == "codex" {
						d.charterSends.seed(sid, got.Charter)
					}
					return text
				}
			}
		}
	}
	return ""
}

// charterEveryTurn tells whether a harness already gets the charter text on
// every turn: Pi and OpenCode through their plugins, Claude Code through the
// policy hook when setup installed it. Such a session leaves the charter out
// of its start instructions, so it does not read it twice, the second time cut
// to fit the instructions limit.
func charterEveryTurn(harness string) bool {
	switch harness {
	case "pi", "opencode":
		return true
	case "claude":
		return policyHookInstalled()
	}
	return false
}
