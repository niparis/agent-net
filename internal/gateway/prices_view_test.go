package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// pricesFixture fills one gateway with every reading the prices view shows:
// a tagged machine with a held gate slot, a codex quota with workers running,
// a merge queue with three waiting steps, and two open changes that touch the
// same file. It returns the gateway, the node ID and the clock.
func pricesFixture(t *testing.T) (*Gateway, string, *clock) {
	t.Helper()
	g, node, c := burnGateway(t)
	// A node that never connected is not listed.
	if _, err := g.store.db.Exec(`UPDATE nodes SET seen_at=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.WriteSettings([]SettingsChange{
		{Key: "machines.tags", Level: "machine", Scope: node, Value: json.RawMessage(`["gpu"]`)},
		{Key: "machines.reserved", Level: "machine", Scope: node, Value: json.RawMessage(`true`)},
	}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	g.usage.set(node, c.now(), protocol.UsageReport{
		Workers:  &protocol.WorkerLoad{Running: 2, Room: protocol.RoomCap, Headroom: 0.25, Reason: "2 workers is the cap"},
		TestSlot: &protocol.TestSlotUsage{Held: true, Class: protocol.SlotClassGate, Draining: true, Queued: []protocol.TestSlotWaiter{{Class: protocol.SlotClassHeavy}}},
		Quotas: &protocol.Quotas{GeneratedAt: c.now().Unix(), Providers: []protocol.QuotaProvider{{
			Provider: "codex", Plan: "pro",
			Windows: []protocol.QuotaWindow{{ID: "5h", PercentUsed: 40, ResetsAt: c.now().Add(time.Hour).Unix(), Pace: protocol.QuotaPaceAhead}},
		}}},
	})
	for i := 0; i < 2; i++ {
		if _, err := g.store.UpsertSession(node, protocol.SessionInfo{Harness: "codex", NativeID: "run" + string(rune('a'+i)), Model: "gpt-6.1-sol", Status: "busy",
			Worker: &protocol.WorkerInfo{ID: "w" + string(rune('a'+i)), Tokens: 1000, StartedAt: c.now().Add(-20 * time.Minute).Unix()}}); err != nil {
			t.Fatal(err)
		}
	}
	now := c.now().Unix()
	change := func(id, project, state, stat string) {
		t.Helper()
		if _, err := g.store.db.Exec(`INSERT INTO delivery_changes (id,project,branch,head_commit,origin,state,revision,created_at,updated_at) VALUES (?,?,?,?,?,?,1,?,?)`,
			id, project, "b/"+id, "abc", "{}", state, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := g.store.db.Exec(`INSERT INTO delivery_revisions (change_id,number,branch,commit_hash,at,diff_stat) VALUES (?,1,?,?,?,?)`, id, "b/"+id, "abc", now, stat); err != nil {
			t.Fatal(err)
		}
	}
	task := func(id, step, owner, claimedBy string, waited int64) {
		t.Helper()
		if _, err := g.store.db.Exec(`INSERT INTO delivery_step_tasks (change_id,revision,step,owner_node,claimed_by,created_at) VALUES (?,1,?,?,?,?)`,
			id, step, owner, claimedBy, now-waited); err != nil {
			t.Fatal(err)
		}
	}
	change("ch_a", "alpha", "open", " a.go | 3 ++-\n b.go | 1 +\n 2 files changed, 3 insertions(+), 1 deletion(-)")
	change("ch_b", "alpha", "open", " a.go | 2 +-\n 1 file changed, 1 insertion(+), 1 deletion(-)")
	change("ch_c", "alpha", "open", " c.go | 2 +-")
	change("ch_d", "alpha", "merged", " a.go | 9 +++++++++")
	change("ch_e", "beta", "open", " e.go | 1 +")
	task("ch_a", "merge", "/merger", "", 100)
	task("ch_b", "merge", "/merger", "", 300)
	task("ch_c", "merge", "/merger", "", 900)
	task("ch_e", "merge", "/merger", "s_merger", 50)
	// A review task, and a merge task of a change that already merged, are not the queue.
	task("ch_a", "review", "/caller", "", 5000)
	task("ch_d", "merge", "/merger", "", 7000)
	return g, node, c
}

// The prices view gives the machine's room, slot and tags, the provider's
// headroom and running workers, each project's merge queue waits, and the
// files that more than one open change touches.
func TestFindMachinesPrices(t *testing.T) {
	t.Parallel()
	g, node, c := pricesFixture(t)
	page, err := g.FindMachines(protocol.MachinesFindRequest{Include: []string{"prices"}})
	if err != nil {
		t.Fatal(err)
	}
	checkOutput(t, "agent_machines_find", page)
	if page.Prices == nil {
		t.Fatal("no prices in the page")
	}
	p := page.Prices
	if p.GeneratedAt != c.now().Unix() {
		t.Errorf("generated_at = %d", p.GeneratedAt)
	}
	var m *protocol.MachinePrice
	for i := range p.Machines {
		if p.Machines[i].ID == node {
			m = &p.Machines[i]
		}
	}
	if m == nil {
		t.Fatalf("machine %s missing: %+v", node, p.Machines)
	}
	want := protocol.MachinePrice{ID: node, Name: m.Name, Online: m.Online, Tags: []string{"gpu"}, Reserved: true, Live: true,
		Running: 2, Room: protocol.RoomCap, Headroom: 0.25, Reason: "2 workers is the cap",
		SlotHeld: true, SlotClass: protocol.SlotClassGate, SlotQueued: 1, SlotDraining: true}
	if got, wantJSON := mustJSON(t, m), mustJSON(t, want); string(got) != string(wantJSON) {
		t.Errorf("machine price\n got %s\nwant %s", got, wantJSON)
	}

	if len(p.Providers) != 1 || p.Providers[0].Provider != "codex" {
		t.Fatalf("providers = %+v", p.Providers)
	}
	codex := p.Providers[0]
	if codex.Running != 2 || len(codex.Windows) != 1 || codex.Windows[0].Headroom != 60 || codex.Windows[0].Exhausted {
		t.Errorf("codex = %+v", codex)
	}

	queue := map[string]protocol.MergeQueuePrice{}
	for _, q := range p.MergeQueue {
		queue[q.Project] = q
	}
	if got, want := queue["alpha"], (protocol.MergeQueuePrice{Project: "alpha", Depth: 3, OldestWaitS: 900, P50WaitS: 300, P90WaitS: 900}); got != want {
		t.Errorf("alpha queue = %+v, want %+v", got, want)
	}
	if got, want := queue["beta"], (protocol.MergeQueuePrice{Project: "beta", Claimed: 1}); got != want {
		t.Errorf("beta queue = %+v, want %+v", got, want)
	}

	// The merged change's file is not active. The file with the most open
	// changes comes first.
	var files []string
	for _, f := range p.ActiveFiles {
		files = append(files, f.Project+":"+f.Path+"="+strings.Join(f.Changes, "+"))
	}
	if got, want := strings.Join(files, " "), "alpha:a.go=ch_a+ch_b alpha:b.go=ch_a alpha:c.go=ch_c beta:e.go=ch_e"; got != want || p.ActiveFilesTotal != 4 {
		t.Errorf("active files = %q (total %d), want %q", got, p.ActiveFilesTotal, want)
	}
}

// The project and machine filters narrow the view, and the view refuses to
// share a call with another include category.
func TestFindMachinesPricesFilters(t *testing.T) {
	t.Parallel()
	g, node, _ := pricesFixture(t)
	page, err := g.FindMachines(protocol.MachinesFindRequest{Include: []string{"prices"}, Project: "beta", Machine: node})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Prices.MergeQueue) != 1 || page.Prices.MergeQueue[0].Project != "beta" || len(page.Prices.ActiveFiles) != 1 || page.Prices.ActiveFiles[0].Path != "e.go" {
		t.Errorf("beta view = %+v", page.Prices)
	}
	if len(page.Prices.Machines) != 1 || page.Prices.Machines[0].ID != node || len(page.Items) != 1 {
		t.Errorf("machine filter: prices %+v items %d", page.Prices.Machines, len(page.Items))
	}
	if _, err := g.FindMachines(protocol.MachinesFindRequest{Include: []string{"prices", "models"}}); err == nil || !strings.Contains(err.Error(), "prices") {
		t.Errorf("mixed include error = %v", err)
	}
	if _, err := g.FindMachines(protocol.MachinesFindRequest{Include: []string{"prices"}, Machine: "nope"}); err == nil {
		t.Error("an unknown machine gave no error")
	}
}

// The diff stat gives paths for plain files, renames and binary files, and
// skips the summary line and a line cut at the size limit.
func TestDiffStatPaths(t *testing.T) {
	t.Parallel()
	stat := " cmd/a.go                 |  3 ++-\n internal/{old => new}/b.go |  2 +-\n old.txt => new.txt        |  0\n img/x.png                 | Bin 0 -> 12 bytes\n ...\n 4 files changed, 3 insertions(+)"
	if got, want := strings.Join(diffStatPaths(stat), " "), "cmd/a.go internal/new/b.go new.txt img/x.png"; got != want {
		t.Errorf("paths = %q, want %q", got, want)
	}
}
