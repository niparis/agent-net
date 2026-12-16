package gateway

import (
	"strings"

	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
	"github.com/niparis/agent-net/internal/protocol"
)

// ResolveSettingsTarget turns one named selector into a typed target. The
// level disambiguates kinds, so repo shop and agent shop never collide. A name
// is looked up only in its own kind. An ambiguous name returns typed choices;
// an unknown name is refused and never guessed.
func (s *Store) ResolveSettingsTarget(t protocol.SettingsTarget) (protocol.SettingsTargetResolution, error) {
	level, name := strings.TrimSpace(t.Level), strings.TrimSpace(t.Name)
	out := protocol.SettingsTargetResolution{Level: level, Name: name}
	switch level {
	case "network":
		if name != "" {
			return out, reject("network target takes no name")
		}
		out.Target = &protocol.SettingsRef{Kind: "network", ID: "network", Name: "network"}
		return out, nil
	case "repo", "agent", "machine":
		if name == "" {
			return out, reject("%s target needs a name", level)
		}
		ids, names, err := s.settingsTargets(level, name)
		if err != nil {
			return out, err
		}
		if len(ids) == 0 {
			return out, reject("unknown %s name %q", level, name)
		}
		if len(ids) > 1 {
			for i := range ids {
				out.Choices = append(out.Choices, protocol.SettingsTargetChoice{
					Ref:  protocol.SettingsRef{Kind: level, ID: ids[i], Name: names[i]},
					Name: names[i],
				})
			}
			return out, nil
		}
		out.Target = &protocol.SettingsRef{Kind: level, ID: ids[0], Name: names[0]}
		return out, nil
	}
	return out, reject("unknown settings target level %q", level)
}

// settingsTargets reads the IDs and names of one kind that a name selects. A
// machine is also selected by its ID.
func (s *Store) settingsTargets(level, name string) (ids, names []string, err error) {
	q := dbnodes.On(s.db)
	add := func(id, display string) { ids, names = append(ids, id), append(names, display) }
	switch level {
	case "repo":
		rows, err := q.RepoTargets(stmtCtx, name)
		for _, r := range rows {
			add(r.ID, r.DisplayName)
		}
		return ids, names, err
	case "agent":
		rows, err := q.AgentTargets(stmtCtx, name)
		for _, r := range rows {
			add(r.ID, r.DisplayName)
		}
		return ids, names, err
	}
	rows, err := q.MachineTargets(stmtCtx, name)
	for _, r := range rows {
		add(r.ID, r.Hostname)
	}
	return ids, names, err
}

// ambiguousSettingsTargetError names every candidate and never picks one.
func ambiguousSettingsTargetError(t protocol.SettingsTarget, choices []protocol.SettingsTargetChoice) error {
	parts := make([]string, 0, len(choices))
	for _, c := range choices {
		parts = append(parts, c.Ref.Kind+" "+c.Name+" (id "+c.Ref.ID+")")
	}
	return reject("%s name %q is ambiguous: %s", t.Level, t.Name, strings.Join(parts, ", "))
}
