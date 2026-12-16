package workers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// tagRig is a coordinator with two machines that both hold project "demo", so
// a start has to choose between them. Its settings are the ones the owner
// wrote for a machine (Wave 3B).
type tagRig struct{ *orchestration }

func openTagRig(t *testing.T, running map[string]int) *tagRig {
	t.Helper()
	o := openOrchestration(t)
	o.profiles(t, "gpt-6.1-terra")
	launch := true
	var nodes []protocol.NodeView
	for _, m := range []struct{ id, host string }{{"n1", "near"}, {"n2", "far"}} {
		nodes = append(nodes, protocol.NodeView{NodeID: m.id, Hostname: m.host, Online: true, Launch: &launch,
			Harnesses: []protocol.HarnessInfo{{Name: "codex", Models: []string{"gpt-6.1-terra"}}}})
	}
	o.c.deps.Nodes = func() ([]protocol.NodeView, error) { return nodes, nil }
	o.c.deps.NodesInfo = func() (protocol.NodesInfo, error) { return protocol.NodesInfo{Nodes: nodes}, nil }
	o.c.deps.Projects = func(string) ([]protocol.ProjectView, error) {
		return []protocol.ProjectView{
			{Name: "demo", NodeID: "n1", Hostname: "near", Path: "/repo/demo"},
			{Name: "demo", NodeID: "n2", Hostname: "far", Path: "/repo/demo"},
		}, nil
	}
	o.c.deps.NodeLoads = func(time.Time) map[string]NodeLoad {
		return map[string]NodeLoad{
			"n1": {RoomKnown: true, Load: protocol.WorkerLoad{Room: protocol.RoomOK, Running: running["n1"]}},
			"n2": {RoomKnown: true, Load: protocol.WorkerLoad{Room: protocol.RoomOK, Running: running["n2"]}},
		}
	}
	o.answer = func(method string, _ any) (any, error) {
		if method == "worker.launch" {
			return protocol.WorkerLaunched{SessionID: "s_new"}, nil
		}
		return nil, nil
	}
	return &tagRig{o}
}

// machineSettings writes machines.tags and machines.reserved for the rig's
// nodes the way the owner's settings write does.
func (r *tagRig) machineSettings(t *testing.T, tags map[string][]string, reserved ...string) {
	t.Helper()
	var values []settings.Value
	for node, list := range tags {
		raw, err := json.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		values = append(values, settings.Value{Key: "machines.tags", Level: "machine", Scope: node, Value: raw})
	}
	for _, node := range reserved {
		values = append(values, settings.Value{Key: "machines.reserved", Level: "machine", Scope: node, Value: json.RawMessage(`true`)})
	}
	r.s.deps.Settings = func() (settings.Snapshot, error) { return settings.Snapshot{Values: values}, nil }
}

func (r *tagRig) start(t *testing.T, p protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
	t.Helper()
	if p.Owner == "" {
		p.Owner = "s_owner"
	}
	if p.Project == "" {
		p.Project = "demo"
	}
	if p.Task == "" {
		p.Task = "do the work"
	}
	return r.c.StartFrame(t.Context(), "n1", p)
}

// A reserved machine is out of a generic start, so placement does not send a
// worker there even when it has the most room.
func TestReservedMachineIsSkippedByAGenericStart(t *testing.T) {
	t.Parallel()
	r := openTagRig(t, map[string]int{"n1": 2, "n2": 0})
	r.machineSettings(t, nil, "n2")
	ans, err := r.start(t, protocol.WorkerStartFrame{})
	if err != nil || ans.NodeID != "n1" || ans.SessionID != "s_new" {
		t.Fatalf("start on a reserved machine = %+v, %v", ans, err)
	}
}

// A required tag picks the machine that has it, including a reserved one, and
// the tags compare without case or surrounding space.
func TestRequiresTagsPickTheTaggedReservedMachine(t *testing.T) {
	t.Parallel()
	r := openTagRig(t, map[string]int{"n1": 0, "n2": 2})
	r.machineSettings(t, map[string][]string{"n1": {"cpu"}, "n2": {" GPU "}}, "n2")
	ans, err := r.start(t, protocol.WorkerStartFrame{WorkerStartRequest: protocol.WorkerStartRequest{Requires: []string{"gpu"}}})
	if err != nil || ans.NodeID != "n2" {
		t.Fatalf("start with requires gpu = %+v, %v", ans, err)
	}
}

// A start that names the machine runs there even when it is reserved.
func TestExplicitMachineRunsOnAReservedMachine(t *testing.T) {
	t.Parallel()
	r := openTagRig(t, map[string]int{"n1": 0, "n2": 2})
	r.machineSettings(t, nil, "n2")
	ans, err := r.start(t, protocol.WorkerStartFrame{WorkerStartRequest: protocol.WorkerStartRequest{Machine: "far"}})
	if err != nil || ans.NodeID != "n2" {
		t.Fatalf("explicit machine on a reserved machine = %+v, %v", ans, err)
	}
}

// A tag no machine has refuses the start and names the tag.
func TestRequiresTagNoMachineHasRefusesTheStart(t *testing.T) {
	t.Parallel()
	r := openTagRig(t, map[string]int{})
	r.machineSettings(t, map[string][]string{"n1": {"cpu"}, "n2": {"cpu"}})
	_, err := r.start(t, protocol.WorkerStartFrame{WorkerStartRequest: protocol.WorkerStartRequest{Requires: []string{"gpu"}}})
	if err == nil || !strings.Contains(err.Error(), "required tag") || !strings.Contains(err.Error(), "gpu") {
		t.Fatalf("missing tag: %v", err)
	}
}

// When every machine that holds the project is reserved, a generic start says
// so and names them.
func TestAllReservedMachinesRefuseTheStart(t *testing.T) {
	t.Parallel()
	r := openTagRig(t, map[string]int{})
	r.machineSettings(t, nil, "n1", "n2")
	_, err := r.start(t, protocol.WorkerStartFrame{})
	if err == nil || !strings.Contains(err.Error(), "reserved") || !strings.Contains(err.Error(), "near") || !strings.Contains(err.Error(), "far") {
		t.Fatalf("all reserved: %v", err)
	}
}

// A waiting start runs through the same filter: when its machines became
// reserved while it waited, it leaves the queue with the reason.
func TestQueuedStartLeavesTheQueueWhenItsMachinesAreReserved(t *testing.T) {
	t.Parallel()
	r := openTagRig(t, map[string]int{})
	r.machineSettings(t, nil, "n1", "n2")
	p := protocol.WorkerStartFrame{Owner: "s_owner", WorkerStartRequest: protocol.WorkerStartRequest{Project: "demo", Task: "do the work"}}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`INSERT INTO gateway_worker_queue(id,caller,owner,request,created_at) VALUES('q_reserved','n1','s_owner',?,0)`, string(raw)); err != nil {
		t.Fatal(err)
	}
	r.c.runQueuedStart(context.Background(), &workerQueueAttempt{id: "q_reserved"}, "n1", p)
	var left int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue WHERE id='q_reserved'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("queued rows left: %d, %v", left, err)
	}
	var body string
	if err := r.db.QueryRow(`SELECT body FROM messages WHERE recipient='s_owner' ORDER BY created_at DESC LIMIT 1`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "reserved") {
		t.Fatalf("notice does not say why: %q", body)
	}
}

// A start that waits is placed again from its stored request, so the tags it
// asked for must be in that row.
func TestQueuedStartKeepsRequiredTags(t *testing.T) {
	t.Parallel()
	r := openTagRig(t, map[string]int{})
	r.machineSettings(t, map[string][]string{"n2": {"gpu"}})
	r.c.deps.NodeLoads = func(time.Time) map[string]NodeLoad { return nil }
	ans, err := r.start(t, protocol.WorkerStartFrame{WorkerStartRequest: protocol.WorkerStartRequest{Requires: []string{"gpu"}}})
	if err != nil || !ans.Queued {
		t.Fatalf("start with no room = %+v, %v", ans, err)
	}
	var raw string
	if err := r.db.QueryRow(`SELECT request FROM gateway_worker_queue WHERE id=?`, ans.QueueID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored protocol.WorkerStartFrame
	if err := json.Unmarshal([]byte(raw), &stored); err != nil || len(stored.Requires) != 1 || stored.Requires[0] != "gpu" {
		t.Fatalf("queued requires = %q, %v", stored.Requires, err)
	}
}
