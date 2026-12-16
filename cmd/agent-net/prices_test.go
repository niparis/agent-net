package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// fakeCaller answers one local socket call and keeps what it was asked.
type fakeCaller struct {
	method string
	params protocol.MachinesFindRequest
	answer protocol.MachinesPage
}

func (f *fakeCaller) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	f.method = method
	f.params = params.(protocol.MachinesFindRequest)
	return json.Marshal(f.answer)
}

func pricesAnswer() protocol.MachinesPage {
	return protocol.MachinesPage{Prices: &protocol.PricesView{
		Machines: []protocol.MachinePrice{
			{ID: "n_1", Name: "mac", Online: true, Live: true, Tags: []string{"gpu"}, Reserved: true, Running: 2, Room: protocol.RoomCap, Headroom: 0.25,
				SlotHeld: true, SlotClass: protocol.SlotClassGate, SlotQueued: 1, SlotDraining: true},
			{ID: "n_2", Name: "old", Tags: []string{}, Headroom: -1},
		},
		Providers: []protocol.ProviderPrice{{Provider: "codex", Running: 2, BurnHold: "5 running would run it out",
			Windows: []protocol.ProviderWindowPrice{{ID: "5h", PercentUsed: 40, Headroom: 60, Pace: "ahead"}}}},
		MergeQueue:       []protocol.MergeQueuePrice{{Project: "alpha", Depth: 3, Claimed: 1, OldestWaitS: 900, P50WaitS: 300, P90WaitS: 900}},
		ActiveFiles:      []protocol.ActiveFilesPrice{{Project: "alpha", Path: "a.go", Changes: []string{"ch_a", "ch_b"}}},
		ActiveFilesTotal: 1,
	}}
}

// `agent-net prices` asks for the prices category, passes the filters on, and
// prints one section per reading.
func TestPricesCommandPrintsEverySection(t *testing.T) {
	f := &fakeCaller{answer: pricesAnswer()}
	var out bytes.Buffer
	if err := runPrices(context.Background(), f, &out, []string{"--project", "alpha", "--machine", "mac"}); err != nil {
		t.Fatal(err)
	}
	t.Logf("$ agent-net prices --project alpha --machine mac\n%s", out.String())
	if f.method != "machines_find" || len(f.params.Include) != 1 || f.params.Include[0] != "prices" || f.params.Project != "alpha" || f.params.Machine != "mac" {
		t.Errorf("call = %s %+v", f.method, f.params)
	}
	for _, want := range []string{"MACHINES", "mac", "gpu", "cap", "25%", "gate held, 1 queued, draining",
		"PROVIDERS", "codex", "5h 40% used", "5 running would run it out",
		"MERGE QUEUE", "alpha", "15m0s", "5m0s",
		"ACTIVE FILES", "a.go", "ch_a, ch_b"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	// A machine that reported no load shows a dash, not a made up number.
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, "old") && strings.Contains(line, "-1") {
			t.Errorf("unknown headroom printed as a number: %q", line)
		}
	}
}

// --json prints the view itself.
func TestPricesCommandJSON(t *testing.T) {
	f := &fakeCaller{answer: pricesAnswer()}
	var out bytes.Buffer
	if err := runPrices(context.Background(), f, &out, []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	var got protocol.PricesView
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got.MergeQueue) != 1 || got.MergeQueue[0].P90WaitS != 900 {
		t.Errorf("json = %s, %v", out.String(), err)
	}
}
