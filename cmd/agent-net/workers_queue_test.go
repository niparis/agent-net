package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A start that has no room says so, with the place in the queue and how to
// cancel it.
func TestStartCommandQueued(t *testing.T) {
	f := &fakeOp{result: protocol.WorkerStartResult{Status: "queued", QueueID: "q_ab12", Position: 2, Harness: "opencode",
		Project: "shop", QueueReason: "queued #2: waiting for a machine with room"}}
	var out bytes.Buffer
	if err := runStart(context.Background(), f, &out, []string{"--project", "shop", "do", "it"}); err != nil {
		t.Fatal(err)
	}
	t.Logf("$ agent-net start --project shop \"do it\"\n%s", out.String())
	for _, s := range []string{"queued #2: waiting for a machine with room", "q_ab12", "waits for a machine with room. See `agent-net workers` for when it starts",
		"agent-net stop q_ab12"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "started worker") {
		t.Errorf("a queued start was reported as started:\n%s", out.String())
	}
}

// `agent-net workers` shows each machine's worker count and room.
func TestWorkersCommandShowsMachineRoom(t *testing.T) {
	f := &fakeOp{usage: protocol.UsageResult{NodeID: "n_1", Hostname: "mac",
		Local: &protocol.UsageReport{Workers: &protocol.WorkerLoad{Running: 2, Room: protocol.RoomCPU}},
		Gateway: &protocol.UsageAnswer{Nodes: []protocol.UsageNode{
			{NodeID: "n_1", Hostname: "mac", Usage: protocol.UsageReport{Workers: &protocol.WorkerLoad{Running: 9, Room: protocol.RoomOK}}},
			{NodeID: "n_2", Hostname: "research", Usage: protocol.UsageReport{Workers: &protocol.WorkerLoad{Running: 3, Room: protocol.RoomOK}}},
			{NodeID: "n_3", Hostname: "old"},
		}}}}
	var out bytes.Buffer
	if err := runWorkers(context.Background(), f, &out, nil); err != nil {
		t.Fatal(err)
	}
	want := "mac: workers 2 running \u00b7 room: cpu\nresearch: workers 3 running \u00b7 room: ok\n"
	if !strings.HasPrefix(out.String(), want) {
		t.Errorf("output:\n%s\nwant it to start with:\n%s", out.String(), want)
	}
	if strings.Contains(out.String(), "old:") || strings.Contains(out.String(), "running \u00b7 room: ok\nmac") {
		t.Errorf("a machine with no report or a duplicate is listed:\n%s", out.String())
	}
}

// The starts that wait at the gateway show in the table and in the JSON, and
// each machine's room says why.
func TestWorkersCommandShowsQueuedStarts(t *testing.T) {
	q := protocol.QueuedWorker{QueueID: "q_ab12", Position: 1, Harness: "opencode", Model: "deepseek/x",
		Owner: "s_owner", Project: "shop", QueuedAt: 1700000000, Reason: "waiting for a machine with room"}
	f := &fakeOp{usage: protocol.UsageResult{NodeID: "n_1", Hostname: "mac",
		Local:   &protocol.UsageReport{Workers: &protocol.WorkerLoad{Room: protocol.RoomMem}},
		Gateway: &protocol.UsageAnswer{Queue: []protocol.QueuedWorker{q}}}}
	var out bytes.Buffer
	if err := runWorkers(context.Background(), f, &out, nil); err != nil {
		t.Fatal(err)
	}
	t.Logf("$ agent-net workers\n%s", out.String())
	for _, s := range []string{"mac: workers 0 running \u00b7 room: mem", "q_ab12", "shop", "opencode", "deepseek/x", "s_owner", "waiting for a machine with room"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("table lacks %q:\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "no workers") {
		t.Errorf("said no workers while a start is queued:\n%s", out.String())
	}
	out.Reset()
	if err := runWorkers(context.Background(), f, &out, []string{"-json"}); err != nil {
		t.Fatal(err)
	}
	var res protocol.WorkersResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || len(res.Queued) != 1 || res.Queued[0].QueueID != "q_ab12" {
		t.Errorf("json: %v %s", err, out.String())
	}
}

// The Claude Code panel runs `agent-net workers -json -recent -owner-claude ID`
// for every session every three seconds. It reads the rows of that session
// only. The machines' queues are not the session's, and reading them costs a
// usage call to the gateway for the whole network, so this call does not make it.
func TestWorkersOfOneClaudeSessionDoNotReadMachineUsage(t *testing.T) {
	f := &fakeOp{workers: []protocol.WorkerView{{SessionID: "s_w1", Name: "w1", Hostname: "research", Status: "busy", Online: true}},
		usage: protocol.UsageResult{Gateway: &protocol.UsageAnswer{Queue: []protocol.QueuedWorker{{QueueID: "q_1"}}}}}
	var out bytes.Buffer
	if err := runWorkers(context.Background(), f, &out, []string{"-json", "-recent", "-owner-claude", "abc"}); err != nil {
		t.Fatal(err)
	}
	if f.usageCalls != 0 {
		t.Fatalf("the panel's call read machine usage %d times", f.usageCalls)
	}
	if f.workersQ.OwnerClaude != "abc" || !f.workersQ.Recent {
		t.Fatalf("query %+v", f.workersQ)
	}
	var res struct {
		Workers      []protocol.WorkerView   `json:"workers"`
		Queued       []protocol.QueuedWorker `json:"queued"`
		PanelVersion string                  `json:"panel_version"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || len(res.Workers) != 1 || res.PanelVersion == "" || len(res.Queued) != 0 {
		t.Fatalf("json %v: %s", err, out.String())
	}
	// Without a session the command still shows the queue of every machine.
	out.Reset()
	if err := runWorkers(context.Background(), f, &out, []string{"-json"}); err != nil {
		t.Fatal(err)
	}
	if f.usageCalls != 1 || !strings.Contains(out.String(), "q_1") {
		t.Fatalf("usage calls %d: %s", f.usageCalls, out.String())
	}
}

// When the machines' room and queue cannot be read, the owner is told in one
// line, in the table and in the JSON. A silent empty list hides the starts that
// wait.
func TestWorkersCommandSaysWhenUsageCannotBeRead(t *testing.T) {
	const line = "the machines' room and queued starts are not shown: gateway busy"
	for name, f := range map[string]*fakeOp{
		"read fails":     {usageErr: errors.New("gateway busy")},
		"gateway failed": {usage: protocol.UsageResult{GatewayError: "gateway busy"}},
	} {
		var out bytes.Buffer
		if err := runWorkers(context.Background(), f, &out, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), line) {
			t.Errorf("%s: table lacks the line %q:\n%s", name, line, out.String())
		}
		out.Reset()
		if err := runWorkers(context.Background(), f, &out, []string{"-json"}); err != nil {
			t.Fatal(err)
		}
		var res struct {
			UsageError string `json:"usage_error"`
		}
		if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.UsageError != "gateway busy" {
			t.Errorf("%s: json usage_error %q (%v): %s", name, res.UsageError, err, out.String())
		}
	}
}

// The workers read and the usage read each get their own time. A slow workers
// read must not leave the usage read with what is left of one shared budget.
func TestWorkersUsageReadHasItsOwnBudget(t *testing.T) {
	f := &fakeOp{workersDelay: 10 * time.Millisecond}
	if err := runWorkers(context.Background(), f, &bytes.Buffer{}, nil); err != nil {
		t.Fatal(err)
	}
	workersBy, ok1 := f.workersCtx.Deadline()
	usageBy, ok2 := f.usageCtx.Deadline()
	if !ok1 || !ok2 {
		t.Fatal("a read has no deadline")
	}
	if !usageBy.After(workersBy) {
		t.Errorf("usage read deadline %v is not after the workers read's %v: they share one budget", usageBy, workersBy)
	}
}
