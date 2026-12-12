package daemon

// The CTO's one read of everything that waits for the owner: held requests.
// Each row names the exact call that resolves it, so the CTO can act without
// the owner's screen. cto_owner_items_find carries it, with a kind filter.

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoOwnerKindFilter accepts the same values as the catalog schema.
func ctoOwnerKindFilter(kind string) (string, error) {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return "all", nil
	}
	switch kind {
	case "all", "held":
		return kind, nil
	}
	return "", errors.New(`kind must be all or held. Example: {"kind":"held"}`)
}

// ctoOwnerItemRows reads the held requests as the flat rows of
// cto_owner_items_find.
func (d *Daemon) ctoOwnerItemRows(ctx context.Context, kind string) ([]map[string]any, error) {
	val, err := d.call(ctx, "held.list", struct{}{})
	if err != nil {
		return nil, err
	}
	var res struct {
		Messages []protocol.Message `json:"messages"`
	}
	if err := ctoDecode(val, &res); err != nil {
		return nil, err
	}
	var rows []map[string]any
	for _, m := range res.Messages {
		rows = append(rows, ctoOwnerHeldRow(m))
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, _ := rows[i]["created"].(string)
		b, _ := rows[j]["created"].(string)
		if a != b {
			return a > b
		}
		return rows[i]["id"].(string) < rows[j]["id"].(string)
	})
	return rows, nil
}

// ctoOwnerCall is the exact tool call that resolves one row.
func ctoOwnerCall(tool string, arguments map[string]any) string {
	raw, _ := json.Marshal(arguments)
	return tool + " " + string(raw)
}

// ctoOwnerHeldRow summarizes a held request using metadata only so private
// message bodies between sessions are never exposed through CTO reads.
func ctoOwnerHeldRow(m protocol.Message) map[string]any {
	from := m.From
	if from == "" {
		from = "gateway"
	}
	summary := "Held request from " + from
	if m.To != "" {
		summary += " to " + m.To
	}
	row := map[string]any{
		"id": m.ID, "tool": "answer", "action": "a", "status": "open", "reason": summary,
		"created": ctoCatalogTime(m.CreatedAt), "kind": "held", "from": from,
		"summary": summary, "options": []string{"approve", "refuse"},
		"answer": ctoOwnerCall("answer", map[string]any{"kind": "held", "message_id": m.ID, "action": "a"}),
	}
	if m.To != "" {
		row["to"] = m.To
	}
	return row
}

func ctoCatalogTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
