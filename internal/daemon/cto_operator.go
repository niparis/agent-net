package daemon

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/niparis/agent-net/internal/protocol"
)

// executeCTOOperator fronts the same owner handlers as the TUI. The operation
// table is explicit and excludes consent completion and UI acknowledgements.
func (d *Daemon) executeCTOOperator(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Method    string          `json:"method"`
		Arguments json.RawMessage `json:"arguments"`
		Reason    string          `json:"reason"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	_, ok := protocol.CTOOperatorMethods()[p.Method]
	if !ok {
		return nil, fmt.Errorf("unknown owner operation %q", p.Method)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, fmt.Errorf("bad owner operation")
	}
	delete(fields, "reason")
	for key := range fields {
		if key != "method" && key != "arguments" {
			return nil, fmt.Errorf("field %q is not valid for an owner operation", key)
		}
	}
	if p.Method == "" {
		return nil, fmt.Errorf("method is required")
	}
	var arguments map[string]json.RawMessage
	if json.Unmarshal(p.Arguments, &arguments) != nil || arguments == nil {
		return nil, fmt.Errorf("operator arguments must be an object")
	}
	// Attribution is supplied by the daemon, never by tool arguments.
	ctx = context.WithValue(ctx, ctoActorKey{}, "cto")
	lc := &localConn{d: d, client: "cli", cto: true}
	call := func(method string, args json.RawMessage) (any, error) {
		if method == "session_enter" || method == "cto_enter" {
			var q struct {
				SessionID string `json:"session_id"`
				UINodeID  string `json:"ui_node_id"`
			}
			if err := json.Unmarshal(args, &q); err != nil {
				return nil, err
			}
			return d.requestOwnerEnter(ctx, method, q.SessionID, q.UINodeID)
		}

		result, handled, err := lc.dispatchOwner(ctx, method, args)
		if !handled {
			result, handled, err = lc.dispatchActions(ctx, "cli", method, args)
		}
		if !handled {
			return lc.dispatch(ctx, method, args)
		}
		return result, err
	}
	return runOwnerOperation(p.Method, p.Arguments, p.Reason, call, d.recordCTOAction, func(text string) error {
		d.Logf("cto.action %s", text)
		return nil
	})
}
