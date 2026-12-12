package setup

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

// isOurCommand tells whether a hook command is "<agent-net binary> <sub>".
func isOurCommand(cmd, sub string) bool {
	cmd = strings.TrimSpace(cmd)
	if !strings.HasSuffix(cmd, " "+sub) {
		return false
	}
	exe := strings.Trim(strings.TrimSpace(strings.TrimSuffix(cmd, " "+sub)), `"'`)
	return strings.HasPrefix(filepath.Base(exe), "agent-net")
}

// ---- the hooks object ----

type hookGroup map[string]json.RawMessage

// hooksOf returns the "hooks" member as ordered events, each a list of groups.
func hooksOf(doc *settingsDoc) (*settingsDoc, error) {
	i := doc.indexOf("hooks")
	if i < 0 {
		return &settingsDoc{}, nil
	}
	return parseObject(doc.members[i].val)
}

func groupsOf(raw json.RawMessage) ([]json.RawMessage, error) {
	var gs []json.RawMessage
	if err := json.Unmarshal(raw, &gs); err != nil {
		return nil, err
	}
	return gs, nil
}

func groupHas(g json.RawMessage, ours func(string) bool) (all, some bool, hooks []json.RawMessage) {
	var m hookGroup
	if json.Unmarshal(g, &m) != nil {
		return false, false, nil
	}
	if json.Unmarshal(m["hooks"], &hooks) != nil || len(hooks) == 0 {
		return false, false, nil
	}
	all = true
	for _, h := range hooks {
		var c struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(h, &c) == nil && ours(c.Command) {
			some = true
		} else {
			all = false
		}
	}
	return all, some, hooks
}

func setMember(d *settingsDoc, key string, val json.RawMessage) {
	if i := d.indexOf(key); i >= 0 {
		d.members[i].val = val
		return
	}
	d.members = append(d.members, member{key, val})
}

func dropMember(d *settingsDoc, key string) {
	if i := d.indexOf(key); i >= 0 {
		d.members = append(d.members[:i], d.members[i+1:]...)
	}
}

// encodeObject writes members as a JSON object (compact; the settings file is
// indented as a whole).
func encodeObject(d *settingsDoc) json.RawMessage {
	var sb strings.Builder
	sb.WriteString("{")
	for i, m := range d.members {
		if i > 0 {
			sb.WriteString(",")
		}
		k, _ := json.Marshal(m.key)
		sb.Write(k)
		sb.WriteString(":")
		sb.Write(m.val)
	}
	sb.WriteString("}")
	return json.RawMessage(sb.String())
}

// withoutHooks removes the hooks whose command ours accepts.
func withoutHooks(doc *settingsDoc, ours func(string) bool) (changed bool, err error) {
	hooks, err := hooksOf(doc)
	if err != nil {
		return false, err
	}
	for i := 0; i < len(hooks.members); i++ {
		m := hooks.members[i]
		gs, err := groupsOf(m.val)
		if err != nil {
			continue // not a list: not ours, leave it
		}
		var keep []json.RawMessage
		touched := false
		for _, g := range gs {
			all, some, hs := groupHas(g, ours)
			switch {
			case all:
				touched = true
			case some:
				// Mixed group: take out only our entries.
				var gm hookGroup
				json.Unmarshal(g, &gm)
				var rest []json.RawMessage
				for _, h := range hs {
					var c struct {
						Command string `json:"command"`
					}
					if json.Unmarshal(h, &c) == nil && ours(c.Command) {
						continue
					}
					rest = append(rest, h)
				}
				gm["hooks"], _ = json.Marshal(rest)
				ng, _ := json.Marshal(gm)
				keep = append(keep, ng)
				touched = true
			default:
				keep = append(keep, g)
			}
		}
		if !touched {
			continue
		}
		changed = true
		if len(keep) == 0 {
			hooks.members = append(hooks.members[:i], hooks.members[i+1:]...)
			i--
			continue
		}
		hooks.members[i].val, _ = json.Marshal(keep)
	}
	if !changed {
		return false, nil
	}
	if len(hooks.members) == 0 {
		dropMember(doc, "hooks")
	} else {
		setMember(doc, "hooks", encodeObject(hooks))
	}
	return true, nil
}

// withHooks adds cmd on each event (after removing older hooks of ours).
func withHooks(doc *settingsDoc, cmd string, ours func(string) bool, events []struct{ event, matcher string }, timeout int) (changed bool, err error) {
	if hooksAreCurrent(doc, cmd, ours, events, timeout) {
		return false, nil
	}
	before := string(doc.encode())
	if _, err := withoutHooks(doc, ours); err != nil {
		return false, err
	}
	hooks, err := hooksOf(doc)
	if err != nil {
		return false, err
	}
	for _, ev := range events {
		entry := map[string]any{"type": "command", "command": cmd, "timeout": timeout}
		group := map[string]any{"hooks": []any{entry}}
		if ev.matcher != "" {
			group = map[string]any{"matcher": ev.matcher, "hooks": []any{entry}}
		}
		var gs []json.RawMessage
		if i := hooks.indexOf(ev.event); i >= 0 {
			if gs, err = groupsOf(hooks.members[i].val); err != nil {
				return false, fmt.Errorf("hooks.%s in settings is not a list", ev.event)
			}
		}
		gb, _ := json.Marshal(group)
		gs = append(gs, gb)
		raw, _ := json.Marshal(gs)
		setMember(hooks, ev.event, raw)
	}
	setMember(doc, "hooks", encodeObject(hooks))
	return string(doc.encode()) != before, nil
}

// hooksAreCurrent says whether every event already has exactly one group of
// ours, with this command and timeout. Then a setup or daemon run does not
// rewrite the file, which would move our hooks after the owner's others.
func hooksAreCurrent(doc *settingsDoc, cmd string, ours func(string) bool, events []struct{ event, matcher string }, timeout int) bool {
	hooks, err := hooksOf(doc)
	if err != nil {
		return false
	}
	for _, ev := range events {
		i := hooks.indexOf(ev.event)
		if i < 0 {
			return false
		}
		gs, err := groupsOf(hooks.members[i].val)
		if err != nil {
			return false
		}
		found := false
		for _, g := range gs {
			all, some, hs := groupHas(g, ours)
			if !some {
				continue
			}
			if !all || found || len(hs) != 1 {
				return false
			}
			var m hookGroup
			if json.Unmarshal(g, &m) != nil {
				return false
			}
			var matcher string
			json.Unmarshal(m["matcher"], &matcher)
			var entry struct {
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			}
			if json.Unmarshal(hs[0], &entry) != nil || matcher != ev.matcher || entry.Command != cmd || entry.Timeout != timeout {
				return false
			}
			found = true
		}
		if !found {
			return false
		}
	}
	return true
}
