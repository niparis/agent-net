package daemon

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// Resolve against the target machine so remote starts cannot inherit the
// requesting machine's harness inventory.
func (d *Daemon) namedModelHarness(ctx context.Context, node, harness, model string) (string, error) {
	if model == "" {
		return firstNonEmpty(harness, "claude"), nil
	}
	q := protocol.MachineGetRequest{Machine: node, Include: []string{"models"}, ModelFilter: model}
	offered := map[string]bool{}
	for {
		out, err := decodeReply[protocol.MachineGetResult](d.call(ctx, "query.machine_get", q))
		if err != nil {
			return "", err
		}
		if out.Models == nil {
			break
		}
		for _, row := range out.Models.Items {
			if row.ID == model {
				offered[row.Harness] = true
			}
		}
		q.Cursor = out.Models.NextCursor
		if q.Cursor == "" {
			break
		}
	}
	if harness != "" && offered[harness] {
		return harness, nil
	}
	names := make([]string, 0, len(offered))
	for name := range offered {
		names = append(names, name)
	}
	sort.Strings(names)
	if harness == "" && len(names) == 1 {
		return names[0], nil
	}
	available := strings.Join(names, ", ")
	if available == "" {
		available = "none"
	}
	return "", fmt.Errorf("model %q cannot be selected with harness %q; harnesses offering it on this machine: %s", model, harness, available)
}
