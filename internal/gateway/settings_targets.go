package gateway

import (
	"strings"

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
		query := `SELECT id,display_name FROM repos WHERE display_name=? ORDER BY id`
		switch level {
		case "agent":
			query = `SELECT id,display_name FROM agents WHERE display_name=? AND tombstone=0 ORDER BY id`
		case "machine":
			query = `SELECT id,hostname FROM nodes WHERE (hostname=? OR id=?) AND removed=0 ORDER BY id`
		}
		args := []any{name}
		if level == "machine" {
			args = append(args, name)
		}
		rows, err := s.db.Query(query, args...)
		if err != nil {
			return out, err
		}
		var ids, names []string
		for rows.Next() {
			var id, display string
			if err = rows.Scan(&id, &display); err != nil {
				rows.Close()
				return out, err
			}
			ids = append(ids, id)
			names = append(names, display)
		}
		err = rows.Err()
		rows.Close()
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

// ambiguousSettingsTargetError names every candidate and never picks one.
func ambiguousSettingsTargetError(t protocol.SettingsTarget, choices []protocol.SettingsTargetChoice) error {
	parts := make([]string, 0, len(choices))
	for _, c := range choices {
		parts = append(parts, c.Ref.Kind+" "+c.Name+" (id "+c.Ref.ID+")")
	}
	return reject("%s name %q is ambiguous: %s", t.Level, t.Name, strings.Join(parts, ", "))
}
