package gateway

import (
	"fmt"
	"strings"
	"time"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// maxRunsShown keeps a task readable when a revision recorded many suites.
// Every run over the cap is still counted.
const maxRunsShown = 20

func (g *Gateway) stepMachineFacts(_ protocol.Change, session string) string {
	node, err := dbsessions.On(g.store.db).SessionNode(stmtCtx, session)
	if err != nil || node == "" {
		return ""
	}
	entry, ok := g.usage.all()[node]
	if !ok || g.store.now().Sub(entry.at) > protocol.UsageStaleSeconds*time.Second {
		return ""
	}
	m := entry.rep.Machine
	if m.Cores <= 0 {
		return ""
	}
	lines := []string{fmt.Sprintf("machine: %d cores, 5-min load %.2f", m.Cores, m.Load[1])}
	if slot := entry.rep.TestSlot; slot != nil {
		lines = append(lines, testSlotFact(slot))
	}
	return strings.Join(lines, "\n")
}

// testSlotFact says who holds the test slot, who waits, and the core budget a
// suite gets. A session is named only by its agent-net name and ID.
func testSlotFact(slot *protocol.TestSlotUsage) string {
	var b strings.Builder
	if slot.Held {
		b.WriteString("test slot: held by ")
		b.WriteString(slotName(slot.HeldBy, slot.HeldByName))
		fmt.Fprintf(&b, ", budget %d cores", slot.Parallel)
	} else {
		fmt.Fprintf(&b, "test slot: free, budget %d cores", slot.Parallel)
	}
	if len(slot.Queued) > 0 {
		names := make([]string, 0, len(slot.Queued))
		for _, q := range slot.Queued {
			names = append(names, slotName(q.SessionID, q.Name))
		}
		b.WriteString("; queued: " + strings.Join(names, ", "))
	}
	return b.String()
}

func slotName(id, name string) string {
	switch {
	case name != "" && id != "":
		return name + " (" + id + ")"
	case name != "":
		return name
	case id != "":
		return id
	default:
		return "a session"
	}
}
