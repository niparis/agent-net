package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoDirectSettingsTools are the CTO's direct tools that change what a
// settings_change area changes, by the concrete name of that area. They keep
// their own call, so the gateway records them as before, and they leave the
// same Inbox line and undo as the area.
var ctoDirectSettingsTools = map[string]string{
	"agent_protected_providers_set": "protected_providers_set",
	"agent_worker_profile_add":      "worker_profile_add",
	"agent_worker_profile_remove":   "worker_profile_remove",
}

// executeImmediateCTOTool runs a resolved change at once through the owner's
// own handlers and records a durable Inbox notice with its undo.
func (d *Daemon) executeImmediateCTOTool(ctx context.Context, call ctoResolved) (any, error) {
	words := verifiedWords(ctx)
	if call.Class == ctoOwnerOnly {
		return d.applyOnOwnerWords(ctx, call, words)
	}
	// Every path below is the CTO's. An owner-value write acts as the CTO, or
	// as the owner when his verified words approve it.
	ctx = context.WithValue(ctx, ctoActorKey{}, "cto")
	if call.Tool == "settings_change" && call.Concrete == "owner_operation" {
		return d.executeCTOOperator(ctx, call.Args)
	}
	direct := ctoDirectSettingsTools[call.Tool]
	if call.Class != ctoMinor && direct == "" {
		return d.executeCTOTool(ctx, call.Tool, call.Raw)
	}
	concrete, args := call.Concrete, call.Args
	var fields map[string]json.RawMessage
	if len(args) > 0 && json.Unmarshal(args, &fields) != nil {
		return nil, fmt.Errorf("bad CTO arguments")
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	var reason string
	if value, ok := fields["reason"]; ok && json.Unmarshal(value, &reason) != nil {
		return nil, fmt.Errorf("reason must be a string")
	}
	if concrete != "settings_values_write" && concrete != "protected_providers_set" {
		delete(fields, "reason")
	}
	if concrete == "session_resume" || concrete == "session_restart" {
		// trust:true is the yes to trusting an agy session's folder for this
		// run and later resumes. It takes the start's rule: the owner's
		// verified words count too. A trust_folder the CTO writes is dropped.
		delete(fields, "trust_folder")
		var on bool
		if value, ok := fields["trust"]; ok {
			if json.Unmarshal(value, &on) != nil {
				return nil, fmt.Errorf("trust must be a boolean")
			}
			delete(fields, "trust")
		}
		if on || words != "" {
			fields["trust_folder"] = json.RawMessage("true")
		}
	}
	if concrete == "session_start" {
		// trust:true trusts the folder as its own audited action, then starts.
		// A trust_folder in the CTO's own arguments is dropped: only the yes
		// below sets it.
		delete(fields, "trust_folder")
		var on bool
		if value, ok := fields["trust"]; ok {
			if json.Unmarshal(value, &on) != nil {
				return nil, fmt.Errorf("trust must be a boolean")
			}
			delete(fields, "trust")
		}
		// The owner's verified words are his yes to the folder trust too.
		if on || words != "" {
			if err := d.ctoTrustBeforeStart(ctx, fields); err != nil {
				return nil, err
			}
			// Carry the owner's yes into the start so it also approves the
			// folder's own .mcp.json servers, as a trust click does.
			fields["trust_claude"] = json.RawMessage("true")
			// agy takes the trust on its command line, so there is no file
			// to change and no undo; the start carries the yes.
			fields["trust_folder"] = json.RawMessage("true")
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	args = encoded
	// This call is the CTO's, so an owner-value write acts as the CTO, or as
	// the owner when his verified words approve it.
	var result any
	if direct != "" {
		result, err = d.executeCTOTool(ctx, concrete, args)
	} else {
		result, err = d.executeCTOAction(ctx, concrete, args)
	}
	if err != nil {
		return nil, err
	}
	text := "CTO applied " + strings.ReplaceAll(concrete, "_", " ")
	for _, key := range []string{"name", "node", "project", "path", "session", "session_id", "old_session", "server", "node_id"} {
		var value string
		if json.Unmarshal(fields[key], &value) == nil && strings.TrimSpace(value) != "" {
			text += " " + cleanLine(value)
			break
		}
	}
	if concrete == "session_replace" {
		var q protocol.SessionReplaceRequest
		if json.Unmarshal(args, &q) == nil {
			text = fmt.Sprintf("CTO moved the work of %s to %s", cleanLine(q.OldSession), cleanLine(q.NewSession))
		}
	}
	text += onOwnerWords(words)
	if reason = cleanLine(reason); reason != "" {
		text += ": " + reason
	}
	d.Logf("cto.action %s", text)
	return result, nil
}

func (d *Daemon) ctoGraphHistory(ctx context.Context, after int64) ([]protocol.CTOGraphChange, error) {
	raw, err := d.call(ctx, "cto.graph_history", map[string]any{"after": after})
	if err != nil {
		return nil, err
	}
	var history []protocol.CTOGraphChange
	err = json.Unmarshal(raw, &history)
	return history, err
}

// applyOnOwnerWords runs one of the owner-only actions (node_remove,
// repo_archive, agent_tombstone, machine_remove, machine_rotate) at once,
// because the owner typed the words the CTO quotes (decision 0165). It acts
// as protocol.CTOOwnerWordsActor, which the gateway accepts as the owner's
// authority. The Inbox gets one line with his words, and the graph undo where
// there is one. Without his words routeCTOTool refuses the call before this.
func (d *Daemon) applyOnOwnerWords(ctx context.Context, call ctoResolved, words string) (any, error) {
	concrete, args := call.Concrete, call.Args
	var fields map[string]json.RawMessage
	if len(args) > 0 && json.Unmarshal(args, &fields) != nil {
		return nil, errors.New("bad CTO arguments")
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	var reason string
	if value, ok := fields["reason"]; ok {
		if json.Unmarshal(value, &reason) != nil {
			return nil, errors.New("reason must be a string")
		}
		delete(fields, "reason")
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	args = encoded
	// The newest CTO graph change is read before the lock: the lock makes this
	// change the newest one when the history is read under it, which is all
	// the undo needs, and no gateway read waits under the lock.
	var last int64
	if call.Tool == "graph_change" {
		data, e := d.call(ctx, "cto.graph_latest", nil)
		if e != nil {
			return nil, e
		}
		var latest struct {
			ID int64 `json:"id"`
		}
		if e = json.Unmarshal(data, &latest); e != nil {
			return nil, e
		}
		last = latest.ID
	}
	result, history, err := d.ownerWordsGraphChange(ctx, call.Tool, concrete, args, last)
	if err != nil {
		return nil, err
	}
	text := "CTO applied " + strings.ReplaceAll(concrete, "_", " ")
	for _, key := range []string{"name", "node_id"} {
		var value string
		if json.Unmarshal(fields[key], &value) == nil && strings.TrimSpace(value) != "" {
			text += " " + cleanLine(value)
			break
		}
	}
	var ref struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(fields["ref"], &ref) == nil && ref.ID != "" {
		text += " " + cleanLine(ref.ID)
	}
	text += onOwnerWords(words)
	if reason = cleanLine(reason); reason != "" {
		text += ": " + reason
	}
	// The CTO server wraps this as a completed action: applied names the
	// change, undo is the graph_change call that takes it back.
	out := map[string]any{"applied": text, "result": result}
	if len(history) > 0 {
		h := history[len(history)-1]
		out["undo"] = map[string]any{"tool": "graph_change", "arguments": map[string]any{"action": "undo", "id": h.ID}}
	}
	d.Logf("cto.action %s", text)
	return out, nil
}

// ownerWordsGraphChange runs the owner-only action as
// protocol.CTOOwnerWordsActor. A graph change runs under the CTO graph lock
// and returns the CTO graph history after last, so its undo is the newest row.
func (d *Daemon) ownerWordsGraphChange(ctx context.Context, name, concrete string, args json.RawMessage, last int64) (any, []protocol.CTOGraphChange, error) {
	ctx = context.WithValue(ctx, ctoActorKey{}, protocol.CTOOwnerWordsActor)
	if name != "graph_change" {
		result, err := d.executeCTOAction(ctx, concrete, args)
		return result, nil, err
	}
	d.ctoGraphMu.Lock()
	defer d.ctoGraphMu.Unlock()
	result, err := d.executeCTOAction(ctx, concrete, args)
	if err != nil {
		return nil, nil, err
	}
	history, err := d.ctoGraphHistory(ctx, last)
	return result, history, err
}

// errOwnerWordsNeeded is the refusal of an owner-only action the CTO called
// without the owner's words. Nothing is stored: the CTO asks the owner, then
// calls again with his words.
func errOwnerWordsNeeded(name string, raw json.RawMessage) error {
	action := name
	if _, _, a, err := ctoConcreteCall(name, raw); err == nil && a != "" {
		action = a
	}
	return fmt.Errorf("%s needs the owner's approval, so nothing was applied. Ask the owner in this chat, then call again with owner_words quoting his exact words", action)
}

// executeCTOAction runs one concrete CTO change through the owner's own
// handlers. ctx carries the actor: "cto", or protocol.CTOOwnerWordsActor for
// an owner-only action on his words.
func (d *Daemon) executeCTOAction(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	switch name {
	case "project_add", "project_remove":
		return d.projectChange(ctx, name, raw)
	case "merger_start", "merger_stop":
		var p protocol.SessionStartRequest
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		project, node, err := d.mergerProject(ctx, p)
		if err != nil {
			return nil, err
		}
		if name == "merger_stop" {
			stopped, err := d.setMerger(ctx, project.Name, node, "", ctoActor(ctx))
			if err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "stopped_session": stopped}, nil
		}
		p.Project, p.NodeID, p.Merger, p.CTOProposal = project.Name, node, true, true
		p.Folder, p.Branch, p.Create = "", "", false
		p.FirstMessage, p.FirstMessageByOwner = MergerFirstMessage, false
		// The merger is a role, not a special case: its ordered list goes
		// through the one gate (decision 0162). A model the CTO named is the
		// only candidate, so the gate runs it or refuses it, never swaps it
		// for the merger.models list.
		var asked []protocol.RoleModel
		if p.Model != "" || p.Harness != "" {
			harness, err := d.namedModelHarness(ctx, node, p.Harness, p.Model)
			if err != nil {
				return nil, err
			}
			asked = []protocol.RoleModel{{Harness: harness, Model: p.Model}}
		}
		pick, err := d.pickRoleOnMachine(ctx, protocol.RoleMerger, node, asked, protocol.RoleModel{}, false)
		if err != nil {
			return nil, errors.New("merger model: " + err.Error())
		}
		p.Harness, p.Model = pick.Harness, pick.Model
		return d.sessionStart(ctx, p)
	case "session_stop", "session_resume", "session_restart":
		return d.ctoSessionControl(ctx, name, raw)
	case "session_start", "project_create":
		var p protocol.SessionStartRequest
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		if name == "project_create" {
			p.Create = true
		}
		if name == "session_start" && p.Model != "" {
			target, err := d.sessionStartMachine(ctx, p)
			if err != nil {
				return nil, err
			}
			p.Harness, err = d.namedModelHarness(ctx, firstNonEmpty(target, d.cfg.NodeID), p.Harness, p.Model)
			if err != nil {
				return nil, err
			}
		}
		p.TrustClaude = false
		p.CTOProposal = true
		// The CTO wrote the first message; the owner did not type it.
		p.FirstMessageByOwner = false
		// The CTO asked for this start, so the CTO is told if it fails later.
		ctx = context.WithValue(ctx, startRequesterKey{}, d.ctoSessionID())
		return d.sessionStart(ctx, p)
	}
	return d.executeCTOTool(ctx, name, raw)
}
