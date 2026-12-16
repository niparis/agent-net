package gateway

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The machine rows show the capability tags and the reserved flag the owner
// wrote, and a machine with no settings shows an empty set and false.
func TestFindMachinesShowsTagsAndReserved(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	tagged, _, err := s.CreateNode("box", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateNode("plain", "linux"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE nodes SET seen_at=1`); err != nil {
		t.Fatal(err)
	}
	changes := []SettingsChange{
		{Key: "machines.tags", Level: "machine", Scope: tagged, Value: json.RawMessage(`["gpu","linux"]`)},
		{Key: "machines.reserved", Level: "machine", Scope: tagged, Value: json.RawMessage(`true`)},
	}
	if _, err := s.WriteSettings(changes, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{store: s}
	page, err := g.FindMachines(protocol.MachinesFindRequest{})
	if err != nil {
		t.Fatal(err)
	}
	checkOutput(t, "agent_machines_find", page)
	rows := map[string]protocol.MachineRow{}
	for _, row := range page.Items {
		rows[row.Name] = row
	}
	if got := rows["box"].Tags; len(got) != 2 || got[0] != "gpu" || got[1] != "linux" || !rows["box"].Reserved {
		t.Fatalf("box = %+v", rows["box"])
	}
	if got := rows["plain"].Tags; got == nil || len(got) != 0 || rows["plain"].Reserved {
		t.Fatalf("plain = %+v", rows["plain"])
	}
	one, err := g.MachineGet(context.Background(), protocol.MachineGetRequest{Machine: "box"})
	if err != nil || len(one.Machine.Tags) != 2 || !one.Machine.Reserved {
		t.Fatalf("one machine = %+v, %v", one.Machine, err)
	}
}
