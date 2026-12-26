package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// yoloMarkerPath is the file the daemon keeps for a conversation whose owner
// launches use the harness's own permission skip. The tests write and read it
// directly, so they also fail when the daemon stops keeping it.
func yoloMarkerPath(stateDir, harness, native string) string {
	return filepath.Join(stateDir, "yolo", harness+"-"+native)
}

func setYoloMarker(t *testing.T, stateDir, harness, native string) {
	t.Helper()
	p := yoloMarkerPath(stateDir, harness, native)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func hasYoloMarker(t *testing.T, stateDir, harness, native string) bool {
	t.Helper()
	_, err := os.Stat(yoloMarkerPath(stateDir, harness, native))
	return err == nil
}

func toolHasProperty(t *testing.T, name, property string) bool {
	t.Helper()
	tools := append(toolcatalog.ForRole(toolcatalog.RoleCTO), toolcatalog.ForRole(toolcatalog.RoleAgent)...)
	tools = append(tools, toolcatalog.ForRole(toolcatalog.RoleWorker)...)
	for _, tool := range tools {
		if tool.Name != name {
			continue
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatalf("%s schema: %v", name, err)
		}
		_, ok := schema.Properties[property]
		return ok
	}
	t.Fatalf("tool %s is not in the catalog", name)
	return false
}

func ctoControlYolo(t *testing.T, n *node, action, session string, yolo any) (any, error) {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"action": action, "session_id": session, "yolo": yolo, "reason": "test"})
	return n.d.runCTOTool(context.Background(), "session_change", args)
}

// The CTO starts an agy owner session with yolo: the pane command carries
// agy's own permission skip, and the conversation keeps it for later resumes.
func TestCTOSessionStartYoloAgyAddsTheSkip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)
	registerCTO(t, n.d)

	res, err := ctoTrustCall(t, n.d, map[string]any{"action": "session_start", "project": "shop", "harness": "agy", "yolo": true})
	if err != nil {
		t.Fatal(err)
	}
	start, ok := res.(protocol.StartedSession)
	if !ok || start.ID == "" {
		t.Fatalf("start result: %#v", res)
	}
	requireHerdrOpened(t, log, "shop", "--dangerously-skip-permissions")

	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + start.ID})
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-yolo-start", "SessionStart", start.ID)
	eventually(t, "the yolo agy start binds to its conversation", func() bool {
		var r sessionStartTestResult
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": start.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v", r)
		}
		return r.Status == "started" && r.NativeID == "conv-yolo-start"
	})
	if !hasYoloMarker(t, n.d.cfg.StateDir, "agy", "conv-yolo-start") {
		t.Fatal("the yolo agy start left no marker for the conversation")
	}
}

// The CTO starts a Claude owner session with yolo: the background launch
// carries --dangerously-skip-permissions, and the conversation keeps it.
func TestCTOSessionStartYoloClaudeAddsTheSkip(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	registerCTO(t, c.d)

	res, err := ctoTrustCall(t, c.d, map[string]any{"action": "session_start", "project": "shop", "harness": "claude", "yolo": true})
	if err != nil {
		t.Fatal(err)
	}
	start, ok := res.(protocol.StartedSession)
	if !ok || start.ID == "" {
		t.Fatalf("start result: %#v", res)
	}
	t.Cleanup(func() {
		raw, _ := os.ReadFile(filepath.Join(repo, "fake-claude.json"))
		var rec fakeClaudeRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Pgid > 1 {
			_ = syscall.Kill(-rec.Pgid, syscall.SIGKILL)
		}
	})
	eventually(t, "the yolo claude start registers", func() bool {
		var r sessionStartTestResult
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": start.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v", r)
		}
		return r.Status == "started" && r.NativeID != ""
	})
	var r sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": start.ID}), &r)
	rec := readClaude(t, repo)
	if !slices.Contains(rec.Args, "--dangerously-skip-permissions") {
		t.Fatalf("the yolo Claude launch has no skip flag: %v", rec.Args)
	}
	if !hasYoloMarker(t, c.d.cfg.StateDir, "claude", r.NativeID) {
		t.Fatalf("the yolo Claude start left no marker for %s", r.NativeID)
	}
}

// awaitAgyResumeRef waits until the daemon registers an active resume wait for
// native and returns its start ID.
func awaitAgyResumeRef(t *testing.T, d *Daemon, native string) string {
	t.Helper()
	var ref string
	eventually(t, "the agy resume registers its start ID", func() bool {
		d.mu.Lock()
		for id, s := range d.agyStarts {
			if s.resume && s.native == native && !s.closed {
				ref = id
				break
			}
		}
		d.mu.Unlock()
		return ref != ""
	})
	return ref
}

// registerResumedAgyViaMCP verifies the opened pane environment carries
// AGENT_NET_SESSION=ref and sends the MCP hello that real agent-net mcp sends.
func (rg *resumedAgyRig) registerResumedAgyViaMCP(t *testing.T, ref string, pid int) {
	t.Helper()
	// Wait for the pane run whose env file carries this resume's start ID
	// (a test may restart and wake more than once).
	re := regexp.MustCompile(regexp.QuoteMeta(os.TempDir()) + `/agent-net-herdr-env-[0-9]+`)
	want := "export " + protocol.SessionEnv + "=" + ref
	eventually(t, "the pane environment carries "+want, func() bool {
		raw, err := os.ReadFile(rg.log)
		if err != nil {
			return false
		}
		lastEnv := ""
		for _, line := range strings.Split(string(raw), "\n") {
			if _, cmd, ok := strings.Cut(line, "pane run w1:p1 "); ok {
				if f := re.FindString(cmd); f != "" {
					lastEnv = f
				}
			}
		}
		if lastEnv == "" {
			return false
		}
		b, err := os.ReadFile(lastEnv)
		return err == nil && strings.Contains(string(b), want)
	})
	rg.paneRuns(t, pid)
	lc := &localConn{d: rg.n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", Cwd: rg.repo, StartRef: ref}, pid); err != nil {
		t.Fatal(err)
	}
}

// An automatic resume (the gateway wake) of a conversation that keeps the
// marker opens the harness with the same skip, without any new CTO call.
func TestYoloSurvivesAnAutomaticAgyResume(t *testing.T) {
	old := processList
	processList = func() []int { return nil }
	t.Cleanup(func() { processList = old })
	rg := newResumedAgyRig(t, scaled(8*time.Second))
	setYoloMarker(t, rg.n.d.cfg.StateDir, "agy", rg.native)

	done := make(chan error, 1)
	go func() { done <- rg.n.d.wakeSession(context.Background(), rg.id, "", true) }()
	ref := awaitAgyResumeRef(t, rg.n.d, rg.native)
	rg.registerResumedAgyViaMCP(t, ref, rg.runAgy(t, rg.repo))
	if err := <-done; err != nil {
		t.Fatalf("wake: %v", err)
	}
	if calls := herdrLaunch(t, rg.log); !strings.Contains(calls, "--dangerously-skip-permissions") {
		t.Fatalf("the automatic resume dropped the skip: %s", calls)
	}
	if !hasYoloMarker(t, rg.n.d.cfg.StateDir, "agy", rg.native) {
		t.Fatal("the automatic resume dropped the marker")
	}
}

// A CTO restart without yolo is the one way off: the marker goes, and the
// resumed agy opens with no skip.
func TestCTORestartWithoutYoloDropsIt(t *testing.T) {
	old := processList
	processList = func() []int { return nil }
	t.Cleanup(func() { processList = old })
	rg := newResumedAgyRig(t, scaled(8*time.Second))
	registerCTO(t, rg.n.d)
	setYoloMarker(t, rg.n.d.cfg.StateDir, "agy", rg.native)

	args := json.RawMessage(`{"action":"restart","session_id":"` + rg.id + `","reason":"test"}`)
	done := make(chan error, 1)
	go func() {
		_, err := rg.n.d.runCTOTool(context.Background(), "session_change", args)
		done <- err
	}()
	eventually(t, "the restart opens its conversation", func() bool {
		return strings.Contains(herdrLaunch(t, rg.log), "--conversation "+rg.native)
	})
	if calls := herdrLaunch(t, rg.log); strings.Contains(calls, "--dangerously-skip-permissions") {
		t.Fatalf("a restart without yolo kept the skip: %s", calls)
	}
	if hasYoloMarker(t, rg.n.d.cfg.StateDir, "agy", rg.native) {
		t.Fatal("a restart without yolo kept the marker")
	}
	ref := awaitAgyResumeRef(t, rg.n.d, rg.native)
	rg.registerResumedAgyViaMCP(t, ref, rg.runAgy(t, rg.repo))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A CTO restart with yolo turns the skip on for the conversation, and the
// next automatic resume keeps it. Before the restart there was no marker, so
// the restart is what wrote it.
func TestCTORestartWithYoloKeepsIt(t *testing.T) {
	old := processList
	processList = func() []int { return nil }
	t.Cleanup(func() { processList = old })
	rg := newResumedAgyRig(t, scaled(8*time.Second))
	registerCTO(t, rg.n.d)
	if hasYoloMarker(t, rg.n.d.cfg.StateDir, "agy", rg.native) {
		t.Fatal("the fixture already has a yolo marker")
	}

	args := json.RawMessage(`{"action":"restart","session_id":"` + rg.id + `","yolo":true,"reason":"test"}`)
	done := make(chan error, 1)
	go func() {
		_, err := rg.n.d.runCTOTool(context.Background(), "session_change", args)
		done <- err
	}()
	eventually(t, "the restart opens its conversation", func() bool {
		return strings.Contains(herdrLaunch(t, rg.log), "--conversation "+rg.native)
	})
	if calls := herdrLaunch(t, rg.log); !strings.Contains(calls, "--dangerously-skip-permissions") {
		t.Fatalf("a restart with yolo has no skip: %s", calls)
	}
	if !hasYoloMarker(t, rg.n.d.cfg.StateDir, "agy", rg.native) {
		t.Fatal("a restart with yolo left no marker")
	}
	ref := awaitAgyResumeRef(t, rg.n.d, rg.native)
	firstPID := rg.runAgy(t, rg.repo)
	firstStart := agyProcessStart(firstPID)
	rg.registerResumedAgyViaMCP(t, ref, firstPID)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// End the restarted agy, close its fake herdr pane as real herdr does on
	// exit, and let the adapter drop it so the next automatic resume launches
	// a new one instead of focusing or re-attaching to the old pane.
	_ = syscall.Kill(firstPID, syscall.SIGKILL)
	_ = os.Remove(filepath.Join(filepath.Dir(rg.log), "created"))
	eventually(t, "the restarted agy exits and is dropped", func() bool {
		if a, ok := rg.n.d.adapters["agy"].(*agyAdapter); ok {
			a.refresh()
		}
		return !agyMainLive(firstPID, firstStart) && rg.n.d.sessionByID(rg.id) == nil
	})

	// The next automatic resume, with no CTO call at all.
	if err := rg.g.gw.Store().SetSessionOffline(rg.n.d.cfg.NodeID, rg.id); err != nil {
		t.Fatal(err)
	}
	wakeDone := make(chan error, 1)
	go func() { wakeDone <- rg.n.d.wakeSession(context.Background(), rg.id, "", true) }()
	var wakeRef string
	eventually(t, "the wake registers its start ID", func() bool {
		select {
		case err := <-wakeDone:
			t.Fatalf("wake returned before registering a resume: %v", err)
		default:
		}
		rg.n.d.mu.Lock()
		for id, s := range rg.n.d.agyStarts {
			if s.resume && s.native == rg.native && !s.closed {
				wakeRef = id
				break
			}
		}
		rg.n.d.mu.Unlock()
		return wakeRef != ""
	})
	rg.registerResumedAgyViaMCP(t, wakeRef, rg.runAgy(t, rg.repo))
	if err := <-wakeDone; err != nil {
		t.Fatalf("wake: %v", err)
	}
	if calls := herdrLaunch(t, rg.log); !strings.Contains(calls, "--dangerously-skip-permissions") {
		t.Fatalf("the resume after a yolo restart dropped the skip: %s", calls)
	}
}

// The relay carries the yolo choice to the machine that holds the Claude
// session, and a restart without it turns the skip off there.
func TestCTOYoloClaudeResumeAndRestartRelayTheChoice(t *testing.T) {
	f := newCTOControlFixture(t)
	if _, err := ctoControlYolo(t, f.cto.node, "resume", f.old, true); err != nil {
		t.Fatal(err)
	}
	first := readClaude(t, f.repo)
	if !slices.Contains(first.Args, "--dangerously-skip-permissions") {
		t.Fatalf("the yolo resume has no skip: %v", first.Args)
	}
	if !hasYoloMarker(t, f.remote.d.cfg.StateDir, "claude", f.native) {
		t.Fatalf("the yolo resume left no marker on the machine that holds the session")
	}
	live := f.online(t)

	if _, err := ctoControlYolo(t, f.cto.node, "restart", live, false); err != nil {
		t.Fatal(err)
	}
	second := readClaude(t, f.repo)
	if slices.Contains(second.Args, "--dangerously-skip-permissions") {
		t.Fatalf("a restart without yolo kept the skip: %v", second.Args)
	}
	if hasYoloMarker(t, f.remote.d.cfg.StateDir, "claude", first.Session) || hasYoloMarker(t, f.remote.d.cfg.StateDir, "claude", second.Session) {
		t.Fatal("a restart without yolo kept the marker")
	}

	if _, err := ctoControlYolo(t, f.cto.node, "restart", live, true); err != nil {
		t.Fatal(err)
	}
	third := readClaude(t, f.repo)
	if !slices.Contains(third.Args, "--dangerously-skip-permissions") {
		t.Fatalf("a restart with yolo has no skip: %v", third.Args)
	}
}

// Only the CTO's session_change asks for yolo. The owner's own start request
// refuses the field, so it cannot become a second way in.
func TestOwnerStartCannotAskForYolo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)

	if _, err := n.cli.call("session_start", map[string]any{"project": "shop", "harness": "agy", "yolo": true}); err == nil || !strings.Contains(err.Error(), "CTO") {
		t.Fatalf("an owner start asked for yolo: %v", err)
	}
	if calls := herdrLaunch(t, log); strings.Contains(calls, "--dangerously-skip-permissions") {
		t.Fatalf("the refused start still opened a pane with the skip: %s", calls)
	}
}

// The skip is only the CTO's, for an agy or Claude owner session. No worker
// tool offers it, so an agent cannot ask for a worker that runs with it.
func TestYoloIsNotAWorkerOption(t *testing.T) {
	if !toolHasProperty(t, "session_change", "yolo") {
		t.Fatal("session_change does not offer the CTO its yolo field")
	}
	for _, name := range []string{"agent_worker_start", "agent_worker_start_override", "agent_handback"} {
		if toolHasProperty(t, name, "yolo") {
			t.Errorf("%s offers a yolo field", name)
		}
	}
}
