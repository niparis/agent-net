package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Build plan part 8 (docs/design/start-sessions.md): an owner session start,
// resume or stop on another machine is relayed through the gateway with the
// owner flag. The receiving daemon checks that flag against the gateway.

func TestSessionStartRelaysToAnotherMachine(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, nil)
	b := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = map[string]string{"opencode": os.Args[0]}
	})
	repo := newRepo(t, "homelab")
	b.register(t, repo)
	var creates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/session":
			creates.Add(1)
			helloOpenCode(t, b.node, "ses_relay", repo)
			fmt.Fprint(w, `{"data":{"id":"ses_relay"}}`)
		case "POST /api/session/ses_relay/prompt":
			fmt.Fprint(w, `{"data":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)

	// The TUI sends the node ID of the project row. Without it, the daemon
	// finds the one machine that holds the project.
	if target, err := a.d.sessionStartMachine(context.Background(), protocol.SessionStartRequest{Project: "homelab"}); err != nil || target != b.d.NodeID() {
		t.Fatalf("machine for the project: %q %v", target, err)
	}
	req := protocol.SessionStartRequest{Project: "homelab", Harness: "opencode", NodeID: b.d.NodeID(),
		FirstMessage: "Set up the lab", Folder: "~/src/homelab"}
	var r protocol.StartedSession
	mustJSON(t, a.cli.mustCall("session_start", req), &r)
	if r.ID == "" || r.NodeID != b.d.NodeID() {
		t.Fatalf("relayed start: %+v", r)
	}
	eventually(t, "the start on the other machine finishes", func() bool {
		mustJSON(t, a.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("relayed start failed: %+v", r)
		}
		return r.Status == "started" && r.SessionID != ""
	})
	if r.Hostname == "" || r.NodeID != b.d.NodeID() {
		t.Fatalf("relayed result names the wrong machine: %+v", r)
	}
	if b.d.sessionByID(r.SessionID) == nil {
		t.Fatal("the session was not started on the other machine")
	}
	if creates.Load() != 1 {
		t.Fatalf("the other machine created %d OpenCode sessions", creates.Load())
	}
	// The gateway saw the owner flag and the machine that sent it.
	owner := a.ownerID()
	if len(g.logs.lines("session.started", "owner="+owner, "from_node="+a.d.NodeID())) == 0 {
		t.Fatalf("gateway log has no session.started with the owner flag: %v", g.logs.lines("session.started"))
	}
}

// relayStopAdapter is the fake Claude adapter with a background reference, so
// the stop path can be exercised as it is on a real machine.
type relayStopAdapter struct {
	*fsClaudeAdapter
	native string
}

func (a *relayStopAdapter) EnterRef(native string) (kind, job string) {
	if native == a.native {
		return "bg", "job-abcd1234"
	}
	return "", ""
}

func TestSessionResumeAndStopRelayToAnotherMachine(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, nil)
	sessions, stops := useFakeClaude(t)
	native := "11111111-0000-4000-8000-000000000000"
	b := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.ClaudeSessionsDir = sessions
		c.Adapters = append(c.Adapters, &relayStopAdapter{fsClaudeAdapter: &fsClaudeAdapter{dir: sessions}, native: native})
		c.HarnessPaths = map[string]string{"claude": os.Args[0]}
	})
	repo := newRepo(t, "shop")
	b.register(t, repo)
	old, err := g.gw.Store().UpsertSession(b.d.NodeID(), protocol.SessionInfo{Harness: "claude", NativeID: native, Cwd: repo, Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(b.d.NodeID(), old); err != nil {
		t.Fatal(err)
	}
	var r protocol.StartedSession
	mustJSON(t, a.cli.mustCall("session_resume", protocol.SessionResumeRequest{SessionID: old, NodeID: b.d.NodeID()}), &r)
	if r.ID == "" || r.NodeID != b.d.NodeID() {
		t.Fatalf("relayed resume: %+v", r)
	}
	eventually(t, "the other machine resumes the session", func() bool {
		mustJSON(t, a.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("relayed resume failed: %+v", r)
		}
		return r.Status == "started" && r.SessionID != ""
	})
	rec := readClaude(t, repo)
	if argValue(rec.Args, "--resume") != native || r.NativeID != rec.Session {
		t.Fatalf("resume on the other machine: %+v record %+v", r, rec)
	}
	note := a.cli.mustCall("session_stop", map[string]string{"session_id": r.SessionID})
	if !strings.Contains(string(note), "conversation is kept") {
		t.Fatalf("relayed stop note: %s", note)
	}
	stopsOf := func() []string {
		raw, _ := os.ReadFile(stops)
		return strings.Fields(strings.ReplaceAll(string(raw), "stop ", ""))
	}
	eventually(t, "the other machine stops the session", func() bool { return len(stopsOf()) > 0 })
	if len(g.logs.lines("session.stopped", "owner="+a.ownerID(), "from_node="+a.d.NodeID())) == 0 {
		t.Fatalf("gateway log has no session.stopped with the owner flag: %v", g.logs.lines("session.stopped"))
	}
}

// An agy resume relayed from another machine carries the owner's yes to the
// folder (trust_folder) through the gateway, so the resume on the machine that
// holds the conversation runs with the folder trusted. Without the yes, the
// folder stays untrusted.
func TestRelayedAgyResumeCarriesTrustFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	a := startWorkerNode(t, g, shortSet, nil)
	b := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	b.register(t, repo)
	for _, tc := range []struct {
		native string
		trust  bool
	}{{"11111111-2222-4333-8444-555555555551", true}, {"11111111-2222-4333-8444-555555555552", false}} {
		id, err := g.gw.Store().UpsertSession(b.d.NodeID(), protocol.SessionInfo{Harness: "agy", NativeID: tc.native, Cwd: repo, Name: "shop"})
		if err != nil {
			t.Fatal(err)
		}
		if err := g.gw.Store().SetSessionOffline(b.d.NodeID(), id); err != nil {
			t.Fatal(err)
		}
		var r protocol.StartedSession
		mustJSON(t, a.cli.mustCall("session_resume", protocol.SessionResumeRequest{SessionID: id, NodeID: b.d.NodeID(), TrustFolder: tc.trust}), &r)
		requireHerdrOpened(t, log, "shop", bins["agy"], "--conversation", tc.native)
		trusted := strings.Contains(agySettingsOf(t, b.d.cfg.StateDir, tc.native), `"trustedWorkspaces":["`+repo+`"]`)
		if trusted != tc.trust {
			t.Errorf("relayed resume with trust_folder %v: the resume on the other machine trusts the folder: %v (%s)", tc.trust, trusted, agySettingsOf(t, b.d.cfg.StateDir, tc.native))
		}
	}
}

func TestSessionRelayRefusesAnAgentSession(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, nil)
	b := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "homelab")
	b.register(t, repo)
	_, agentID := helloPi(t, a.node, "pi_agent", repo, true)
	eventually(t, "the gateway knows the agent session", func() bool {
		_, err := a.d.call(context.Background(), "query.agent", protocol.QueryAgent{SessionID: agentID})
		return err == nil
	})
	for _, typ := range []string{protocol.FrameSessionStart, protocol.FrameSessionResume, protocol.FrameSessionStop} {
		var frame any
		switch typ {
		case protocol.FrameSessionStart:
			frame = protocol.SessionStartRelay{Owner: agentID, NodeID: b.d.NodeID(),
				SessionStartRequest: protocol.SessionStartRequest{Project: "homelab", Harness: "pi"}}
		default:
			frame = protocol.SessionRelay{Owner: agentID, NodeID: b.d.NodeID(), SessionID: "s_unknown"}
		}
		_, err := a.d.call(context.Background(), typ, frame)
		if err == nil || !strings.Contains(err.Error(), "owner session") {
			t.Errorf("%s from an agent session: %v", typ, err)
		}
	}
}

func TestSessionRelayRefusesAnOfflineMachine(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, nil)
	b := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "homelab")
	b.register(t, repo)
	target := b.d.NodeID()
	host := b.d.cfg.Hostname
	b.d.Stop()
	_, err := a.cli.call("session_start", protocol.SessionStartRequest{Project: "homelab", Harness: "claude", NodeID: target})
	if err == nil || !strings.Contains(err.Error(), "offline") || !strings.Contains(err.Error(), host) {
		t.Fatalf("offline machine: %v", err)
	}
}

// Codex has no background start: on another machine the plan must run ssh to
// that machine, in the owner's terminal, not a local Codex.
func TestSessionStartRelaysCodexThroughSSH(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, nil)
	f, target := startFakeSharedStopped(t)
	bin, _ := fakeCodexDaemonStart(t, target, false)
	b := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = map[string]string{"codex": bin}
		c.CodexHome = f.home
		c.CodexInterval = 20 * time.Millisecond
	})
	repo := newRepo(t, "homelab")
	b.register(t, repo)
	var r protocol.StartedSession
	mustJSON(t, a.cli.mustCall("session_start", protocol.SessionStartRequest{Project: "homelab", Harness: "codex",
		Model: "model-x", NodeID: b.d.NodeID()}), &r)
	if r.Status != "started" || r.NativeID == "" || r.SessionID == "" {
		t.Fatalf("Codex on another machine: %+v", r)
	}
	// The start opens nothing. Enter on the session shows the ssh command that
	// resumes the thread on the other machine.
	var p protocol.EnterPlan
	mustJSON(t, a.cli.mustCall("session_enter", protocol.EnterRequest{SessionID: r.SessionID}), &p)
	if len(p.Argv) < 2 || p.Argv[0] != "ssh" {
		t.Fatalf("Enter plan: %+v", p)
	}
	run := p.Argv[len(p.Argv)-1]
	if !strings.Contains(run, "codex") || !strings.Contains(run, "resume") || !strings.Contains(run, r.NativeID) || !strings.Contains(run, repo) {
		t.Fatalf("remote Codex command %q", run)
	}
	// The model goes to the thread the other machine creates on its app server.
	f.mu.Lock()
	th := f.threads[r.NativeID]
	f.mu.Unlock()
	if th == nil || th.Model != "model-x" {
		t.Fatalf("thread on the other machine: %+v, want model-x", th)
	}
	if r.EnterNote == "" || !strings.Contains(r.EnterNote, "ssh to "+remoteTarget(b.d.hostName())) {
		t.Fatalf("enter note: %q", r.EnterNote)
	}
}

// The folder choice of the form is carried to the machine that runs the
// start. Part 10 adds the checks and the confirm; this part only relays it.
func TestSessionStartRelayCarriesTheFolderField(t *testing.T) {
	raw, err := json.Marshal(protocol.SessionOwnerRequest{
		Owner: "s_owner", FromNode: "n_a",
		SessionStartRequest: protocol.SessionStartRequest{Project: "garden", Folder: "~/code/garden-planner"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var back protocol.SessionOwnerRequest
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Folder != "~/code/garden-planner" {
		t.Fatalf("the relay dropped the folder field: %s", raw)
	}
}
