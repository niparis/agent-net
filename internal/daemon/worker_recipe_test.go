package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

func TestWorkerRecipeRuntime(t *testing.T) {
	snap := settings.Snapshot{Values: []settings.Value{
		{Key: "workers.auto_continue", Level: "repo", Scope: "shop", Value: json.RawMessage(`false`)},
		{Key: "workers.auto_continue_max", Level: "network", Scope: "network", Value: json.RawMessage(`1`)},
		{Key: "workers.max_age", Level: "repo", Scope: "shop", Value: json.RawMessage(`"30m"`)},
	}}
	if !autoContinueEnabledWith(snap, "shop", nil) {
		t.Error("the fixed auto continue rule is off")
	}
	off := false
	if autoContinueEnabledWith(snap, "shop", &off) {
		t.Error("the run opt-out was ignored")
	}
	w := &worker{autoContinue: true, sessionID: "s"}
	if !autoContinueEligibleWith(w, snap, "shop") {
		t.Error("a fresh worker could not continue")
	}
	w.autoContinueCount = 2
	if autoContinueEligibleWith(w, snap, "other") {
		t.Error("the fixed continue maximum was ignored")
	}
	w.autoContinue = false
	w.autoContinueCount = 0
	if autoContinueEligibleWith(w, snap, "other") {
		t.Error("run opted out but was continued")
	}
	d := &Daemon{}
	if got := d.workerSettingsWith(snap, "shop").MaxAge; got != 4*time.Hour {
		t.Errorf("max age = %s, want the fixed 4h", got)
	}
	if c := defaultWorkerCostWith(snap); c.RAM != 629145600 || c.Cores != 1 {
		t.Errorf("cost = %+v, want the fixed defaults", c)
	}
	load := MachineLoad{Known: true, Cores: 4, CPU1: 85, CPU5: 10, Total: 16 << 30, Avail5: 8 << 30, Samples: 3}
	if got := admitWithHot((WorkerSettings{}).filled(), load, WorkerCost{}, nil, 0, time.Time{}, time.Now(), 95); got.OK || got.Room != protocol.RoomCPU {
		t.Errorf("hot cap = %+v", got)
	}
}

func TestWorkerRecipeIsolation(t *testing.T) {
	snap := settings.Snapshot{Values: []settings.Value{{Key: "workers.isolation_minimum", Level: "repo", Scope: "shop", Value: json.RawMessage(`"worktree-required"`)}}}
	if err := validateWorkerIsolation(snap, "shop", protocol.IsolationNone); err != nil {
		t.Fatalf("cut isolation minimum still applied: %v", err)
	}
	if err := validateWorkerIsolation(snap, "shop", protocol.IsolationWorktree); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerRecipeCostHistoryAndMemory(t *testing.T) {
	t.Parallel()
	snap := settings.Snapshot{Values: []settings.Value{
		{Key: "workers.memory_reserve_min", Level: "network", Scope: "network", Value: json.RawMessage(`100`)},
		{Key: "workers.memory_reserve_share", Level: "network", Scope: "network", Value: json.RawMessage(`0.25`)},
	}}
	got, err := snap.Resolve("workers.memory_reserve", settings.Where{Host: settings.Host{RAMBytes: 1000}})
	if err != nil || string(got.Value) != "1610612736" {
		t.Fatalf("reserve: %s %v", got.Value, err)
	}
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	for i := 0; i < 25; i++ {
		if err := st.addCost(workerCost{Harness: "test", Model: "m", EndedAt: time.Now()}, 20); err != nil {
			t.Fatal(err)
		}
	}
	costs, err := st.costs("test", "m")
	if err != nil || len(costs) != 20 {
		t.Fatalf("cost retention: %d %v", len(costs), err)
	}
}

func TestWorkerRecipeFixedTextOnLaunch(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	for _, key := range []string{"workers.isolation_minimum", "workers.brief_preamble"} {
		value := json.RawMessage(`"worktree-required"`)
		if key == "workers.brief_preamble" {
			value = json.RawMessage(`"Project specific worker introduction."`)
		}
		if _, err := g.gw.Store().WriteSettings([]protocol.SettingsChange{{Key: key, Level: "repo", Scope: "shop", Value: value}}, "owner", "test"); err == nil {
			t.Fatalf("cut setting %s accepted a write", key)
		}
	}
	if err := validateWorkerIsolation(settings.Snapshot{}, "shop", protocol.IsolationNone); err != nil {
		t.Fatalf("isolation none was refused: %v", err)
	}
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "FAKE:handback", Isolation: protocol.IsolationWorktree})
	if res.Task == nil || !strings.HasPrefix(res.Task.Body, "[agent-net worker brief] Another agent started you") {
		t.Fatalf("brief: %+v", res.Task)
	}
}
