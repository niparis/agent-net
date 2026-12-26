package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/harnesses"
	"github.com/niparis/agent-net/internal/protocol"
)

// agyHookFrom sends one agy hook event from the agy process pid, as agy would
// for the conversation conv in repo. startRef is the start ID the pane carries.
func agyHookFrom(t *testing.T, n *workerNode, pid int, repo, conv, event, startRef string) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"conversationId": conv, "event": event, "workspacePaths": []string{repo},
		"fullyIdle": event == "Stop", "startRef": startRef,
	})
	out, err := n.d.antigravityHook(raw, pid)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSessionStartAgyUsesLoginShellPATH(t *testing.T) {
	login := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	// A PATH of the test's own, so the answer does not depend on the Nix folders
	// of the machine the tests run on (agySandboxEnv moves those).
	t.Setenv("PATH", "/usr/bin:/bin")
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.HarnessSearch = &harnesses.Options{LoginShellPATH: func(context.Context) string { return login }}
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)
	daemonPath := os.Getenv("PATH")
	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)
	requireHerdrOpened(t, log, "shop", bins["agy"])
	requirePaneLoginPATH(t, log, login, daemonPath)
}

func TestSessionResumeAgyUsesLoginShellPATH(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// A PATH of the test's own, as in the start above.
	t.Setenv("PATH", "/usr/bin:/bin")
	login := t.TempDir()
	rg := newResumedAgyRig(t, scaled(8*time.Second), testLoginPATH(login))
	daemonPath := os.Getenv("PATH")
	var r sessionStartTestResult
	mustJSON(t, rg.n.cli.mustCall("session_resume", map[string]string{"session_id": rg.id}), &r)
	requireHerdrOpened(t, rg.log, "shop", rg.n.d.cfg.HarnessPaths["agy"], "--conversation", rg.native)
	requirePaneLoginPATH(t, rg.log, login, daemonPath)
}

func TestAgyResumeKeepsModelAndExplicitWins(t *testing.T) {
	t.Run("keeps stored model", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		rg := newResumedAgyRig(t, scaled(8*time.Second))
		if _, err := rg.g.gw.Store().UpsertSession(rg.n.d.NodeID(), protocol.SessionInfo{
			Harness: "agy", NativeID: rg.native, Cwd: rg.repo, Name: "shop",
			RequestedModel: "gemini-helium-high",
		}); err != nil {
			t.Fatal(err)
		}
		if err := rg.g.gw.Store().SetSessionOffline(rg.n.d.NodeID(), rg.id); err != nil {
			t.Fatal(err)
		}
		var r sessionStartTestResult
		mustJSON(t, rg.n.cli.mustCall("session_resume", map[string]any{"session_id": rg.id}), &r)
		requireHerdrOpened(t, rg.log, "shop", rg.n.d.cfg.HarnessPaths["agy"], "--model", "gemini-helium-high", "--conversation", rg.native)
	})
	t.Run("explicit model wins", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		rg := newResumedAgyRig(t, scaled(8*time.Second))
		if _, err := rg.g.gw.Store().UpsertSession(rg.n.d.NodeID(), protocol.SessionInfo{
			Harness: "agy", NativeID: rg.native, Cwd: rg.repo, Name: "shop",
			RequestedModel: "gemini-helium-high",
		}); err != nil {
			t.Fatal(err)
		}
		if err := rg.g.gw.Store().SetSessionOffline(rg.n.d.NodeID(), rg.id); err != nil {
			t.Fatal(err)
		}
		var r sessionStartTestResult
		mustJSON(t, rg.n.cli.mustCall("session_resume", map[string]any{"session_id": rg.id, "model": "gemini-carbon-low"}), &r)
		requireHerdrOpened(t, rg.log, "shop", rg.n.d.cfg.HarnessPaths["agy"], "--model", "gemini-carbon-low", "--conversation", rg.native)
	})
}

// The fake sandbox reports the same failure when PATH chooses the stale shell.
func TestAgySessionPATHScenario(t *testing.T) {
	t.Setenv("COLUMNS", "120")
	t.Setenv("LINES", "34")
	t.Setenv("LC_ALL", "C")
	t.Setenv("HOME", t.TempDir())
	bad, good := t.TempDir(), t.TempDir()
	writeExecutable(t, filepath.Join(bad, "zsh"), "#!/bin/sh\nprintf 'sandbox-exec: execvp failed: Operation not permitted\\n' >&2\nexit 71\n")
	writeExecutable(t, filepath.Join(good, "zsh"), "#!/bin/sh\nprintf 'sandboxed command completed\\n'\n")
	t.Setenv("PATH", bad+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, log := fakeOpenHerdr(t)
	bin := filepath.Join(t.TempDir(), "agy")
	writeExecutable(t, bin, "#!/bin/sh\nzsh -c 'command'\n")
	before := exec.Command(bin)
	output, err := before.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 71 {
		t.Fatalf("before: %s %v", output, err)
	}
	t.Logf("step 1 - run with daemon PATH, simulated sandbox, frame 120x34, exit 71: %s", strings.TrimSpace(string(output)))
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = map[string]string{"agy": bin}
		c.HarnessSearch = &harnesses.Options{LoginShellPATH: func(context.Context) string { return good }}
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)
	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)
	requireHerdrOpened(t, log, "shop", bin)
	cmd := exec.Command("/bin/sh", "-c", paneCommand(t, log))
	output, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "sandboxed command completed") || strings.Contains(string(output), "Operation not permitted") {
		t.Fatalf("after: %s %v", output, err)
	}
	t.Logf("step 2 - open session and run command, simulated sandbox, frame 120x34, exit 0: %s", strings.TrimSpace(string(output)))
}

func requirePaneLoginPATH(t *testing.T, log, login, daemonPath string) {
	t.Helper()
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	envFile := regexp.MustCompile(regexp.QuoteMeta(os.TempDir()) + `/agent-net-herdr-env-[0-9]+`).FindString(string(raw))
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	want := "export PATH=" + shellQuote(mergePATH(login, daemonPath))
	if !strings.Contains(string(data), want) {
		t.Fatalf("pane PATH: got %q, want %q", data, want)
	}
}

// agy names a conversation itself. A start opens agy in the project folder with
// its first message as the -i prompt; the first SessionStart hook from that pane
// claims the conversation, and the session is then discovered like any agy
// session started by the owner.
func TestSessionStartAgyOpensInProjectAndFindsSession(t *testing.T) {
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)

	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy", "first_message": "Inspect this project"}), &r)
	if r.Harness != "agy" {
		t.Fatalf("start harness: %+v", r)
	}
	requireHerdrOpened(t, log, "shop", bins["agy"])
	requireAgyPrompt(t, log, bins["agy"], "Inspect this project")

	// The pane carries the start ID, so the hook of the agy process it runs
	// can name the start that owns the conversation.
	rawLog, _ := os.ReadFile(log)
	envFile := regexp.MustCompile(regexp.QuoteMeta(os.TempDir()) + `/agent-net-herdr-env-[0-9]+`).FindString(string(rawLog))
	if envFile == "" {
		t.Fatalf("no pane environment in %s", rawLog)
	}
	envData, err := os.ReadFile(envFile)
	if err != nil || !strings.Contains(string(envData), "export "+AgyStartEnv+"="+r.ID) || !strings.Contains(string(envData), "export AGENT_NET_SESSION="+r.ID) {
		t.Fatalf("pane environment does not carry the start: %q err %v", envData, err)
	}

	// The pane runs agy. In this test that process is a fake whose environment
	// carries the start it belongs to, as the pane's environment does. agy with -i
	// runs its SessionStart hook at once, before any turn.
	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + r.ID})
	a := n.d.adapters["agy"].(*agyAdapter)
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-start", "SessionStart", r.ID)
	eventually(t, "the started agy session is discovered", func() bool {
		a.refresh()
		return a.has("conv-start", cmd.Process.Pid)
	})
	eventually(t, "the agy start finishes", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start: %+v", r)
		}
		return r.Status == "started"
	})
	if r.NativeID != "conv-start" || r.SessionID == "" || r.Path != repo {
		t.Fatalf("start result: %+v", r)
	}
	if agent := n.agentOf(t, r.SessionID); agent == nil || agent.Harness != "agy" {
		t.Fatalf("discovered session: %+v", agent)
	}

	// The first message was the prompt agy started with. No agent-net message
	// carries it again on the next turn.
	if out := agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-start", "Stop", r.ID); strings.Contains(fmt.Sprint(out["reason"]), "Inspect this project") {
		t.Fatalf("the first message was also sent as a message: %v", out)
	}
}

func TestAgyStartReportsModelOnSession(t *testing.T) {
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)

	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{
		"project": "shop",
		"harness": "agy",
		"model":   "gemini-helium-high",
	}), &r)
	requireHerdrOpened(t, log, "shop", bins["agy"])

	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + r.ID})
	a := n.d.adapters["agy"].(*agyAdapter)
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-model", "SessionStart", r.ID)
	eventually(t, "the started agy session is discovered", func() bool {
		a.refresh()
		return a.has("conv-model", cmd.Process.Pid)
	})
	eventually(t, "the agy start finishes", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start: %+v", r)
		}
		return r.Status == "started" && r.SessionID != ""
	})
	eventually(t, "agy session shows requested model", func() bool {
		agent := n.agentOf(t, r.SessionID)
		return agent != nil && agent.Model == "gemini-helium-high" && agent.RequestedModel == "gemini-helium-high"
	})
	// Subsequent refresh where agy reports Model="" must keep the model.
	a.refresh()
	agent := n.agentOf(t, r.SessionID)
	if agent == nil || agent.Model != "gemini-helium-high" || agent.RequestedModel != "gemini-helium-high" {
		t.Fatalf("registered agy session after refresh = %+v, want model=gemini-helium-high requested_model=gemini-helium-high", agent)
	}
	if drift := protocol.ModelDrift(agent.RequestedModel, agent.Model); drift != "" {
		t.Fatalf("unexpected model drift: %q", drift)
	}
}

// agy creates its conversation only with a first prompt. A start with no first
// message still passes one, written and marked by agent-net, so the session
// comes online with nobody typing in the pane. trust_folder adds agy's one-run
// setting that trusts the folder, so agy shows no trust prompt there.
func TestSessionStartAgyWithoutFirstMessageComesOnlineByItself(t *testing.T) {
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
	n.register(t, newRepo(t, "chosen"))

	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy", "agent_id": "chosen", "trust_folder": true}), &r)
	requireHerdrOpened(t, log, "shop", bins["agy"])
	calls := herdrLaunch(t, log)
	requireAgyPrompt(t, log, bins["agy"], agyStartPrompt)
	// The pane passes agy the settings file of this start. The file allows
	// agent-net's own MCP tools and trusts the folder.
	settingsPath := agySettingsPath(n.d.cfg.StateDir, r.ID)
	if !strings.Contains(calls, settingsPath) {
		t.Fatalf("the pane does not pass its settings file %s: %s", settingsPath, calls)
	}
	if want := `{"permissions":{"allow":["mcp(agent-net_agent-net/*)"]},"trustedWorkspaces":["` + repo + `"]}`; agySettingsOf(t, n.d.cfg.StateDir, r.ID) != want {
		t.Fatalf("the settings file does not trust the folder for agy (want %s): %s", want, agySettingsOf(t, n.d.cfg.StateDir, r.ID))
	}

	// agy runs its SessionStart hook on that prompt, which names the conversation.
	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + r.ID})
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-prompt", "SessionStart", r.ID)
	a := n.d.adapters["agy"].(*agyAdapter)
	eventually(t, "the start binds to its conversation with nobody typing", func() bool {
		a.refresh()
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v", r)
		}
		return r.Status == "started" && r.NativeID == "conv-prompt" && r.SessionID != ""
	})
	if a := n.agentOf(t, r.SessionID); a == nil || a.AgentID != "chosen" || a.Harness != "agy" {
		t.Fatalf("bound session: %+v", a)
	}
}

// agy opens its settings file some time after the launch, and the daemon cannot
// see when. A later launch removes the files that are too old to be unread.
func TestWriteAgySettingsRemovesOnlyOldFiles(t *testing.T) {
	d := &Daemon{cfg: Config{StateDir: t.TempDir()}}
	write := func(name string, age time.Duration) string {
		t.Helper()
		p, err := d.writeAgySettings(name, "{}")
		if err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fresh := write("fresh", 23*time.Hour)
	old := write("old", 25*time.Hour)
	next := write("next", 0)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("a file older than a day is kept: %v", err)
	}
	for _, p := range []string{fresh, next} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("a file younger than a day is gone: %v", err)
		}
	}
}

// An owner agy session, started or resumed, gets agent-net's own MCP tools
// allowed for its run, so the owner does not approve each call. The allow names
// only agent-net's server, and no shell command. The trust key still appears
// only for a trusted folder.
func TestOwnerAgySessionsAllowAgentNetMCPTools(t *testing.T) {
	const allowJSON = `{"permissions":{"allow":["mcp(agent-net_agent-net/*)"]}`
	for _, tc := range []struct {
		name      string
		resume    string
		trust     bool
		wantTrust bool
	}{
		{name: "start without trust"},
		{name: "start with trust", trust: true, wantTrust: true},
		{name: "resume without trust marker", resume: "conv-plain"},
		{name: "resume with trust marker", resume: "conv-trusted", trust: true, wantTrust: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, log := fakeOpenHerdr(t)
			bins := fakeBin(t, "agy")
			d, _ := bareAgyDaemon(t, bins)
			dir := t.TempDir()
			r := protocol.StartedSession{ID: "st_owner", Harness: "agy", Project: "shop", Path: dir, Status: "starting"}
			if _, err := d.launchOwnerAgy(context.Background(), r, startFirstMessage{}, tc.resume, "", "", false, tc.trust, false); err != nil {
				t.Fatal(err)
			}
			calls := herdrLaunch(t, log)
			name := "st_owner"
			if tc.resume != "" {
				name = tc.resume
			}
			settings := agySettingsOf(t, d.cfg.StateDir, name)
			if !strings.Contains(calls, agySettingsPath(d.cfg.StateDir, name)) {
				t.Fatalf("the launch does not pass its settings file: %s", calls)
			}
			if !strings.Contains(settings, allowJSON) {
				t.Fatalf("the session does not allow agent-net's MCP tools: %s", settings)
			}
			if strings.Contains(settings, "command(*)") {
				t.Fatalf("the session allows shell commands: %s", settings)
			}
			if got := strings.Contains(settings, `"trustedWorkspaces":["`+dir+`"]`); got != tc.wantTrust {
				t.Fatalf("trustedWorkspaces present=%v, want %v: %s", got, tc.wantTrust, settings)
			}
			if tc.resume != "" && !strings.Contains(calls, "--conversation "+tc.resume) {
				t.Fatalf("the resume does not open its conversation: %s", calls)
			}
		})
	}
}

// agy's user settings carry the rules the owner already approved. An owner
// start and resume pass those rules plus agent-net's own, in that order and
// without duplicates, so the owner is not asked again for a tool they already
// allowed. A missing or invalid file leaves only agent-net's rule.
func TestOwnerAgySettingsKeepTheOwnersAllowRules(t *testing.T) {
	const agentNetRule = "mcp(agent-net_agent-net/*)"
	for _, tc := range []struct {
		name string
		file string
		want string
	}{
		{
			name: "owner rules kept",
			file: `{"permissions":{"allow":["mcp(agent-net_other/*)","command(printf)"]}}`,
			want: `["mcp(agent-net_other/*)","command(printf)","` + agentNetRule + `"]`,
		},
		{
			name: "agent-net rule already present",
			file: `{"permissions":{"allow":["mcp(agent-net_other/*)","` + agentNetRule + `","mcp(agent-net_other/*)"]}}`,
			want: `["mcp(agent-net_other/*)","` + agentNetRule + `"]`,
		},
		{name: "missing file", want: `["` + agentNetRule + `"]`},
		{name: "invalid json", file: `{"permissions":`, want: `["` + agentNetRule + `"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := t.TempDir()
			t.Setenv("HOME", h)
			if tc.file != "" {
				dir := filepath.Join(h, ".gemini", "antigravity-cli")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, resume := range []string{"", "conv-owner"} {
				_, log := fakeOpenHerdr(t)
				d, _ := bareAgyDaemon(t, fakeBin(t, "agy"))
				r := protocol.StartedSession{ID: "st_owner", Harness: "agy", Project: "shop", Path: t.TempDir(), Status: "starting"}
				if _, err := d.launchOwnerAgy(context.Background(), r, startFirstMessage{}, resume, "", "", false, false, false); err != nil {
					t.Fatal(err)
				}
				name := "st_owner"
				if resume != "" {
					name = resume
				}
				if settings := agySettingsOf(t, d.cfg.StateDir, name); !strings.Contains(settings, `"allow":`+tc.want) {
					t.Fatalf("settings allow list is not %s: %s", tc.want, settings)
				}
				if calls := herdrLaunch(t, log); !strings.Contains(calls, agySettingsPath(d.cfg.StateDir, name)) {
					t.Fatalf("the launch does not pass its settings file: %s", calls)
				}
			}
		})
	}
}

// The CTO's trust:true is the yes to the folder for agy as for Claude. It is a
// command-line setting, so no agy file changes. A trust_folder in the CTO's own
// arguments is not that yes.
func TestCTOAgyStartCarriesTheTrustYes(t *testing.T) {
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

	if _, err := ctoTrustCall(t, n.d, map[string]any{"action": "session_start", "project": "shop", "harness": "agy", "trust_folder": true}); err != nil {
		t.Fatal(err)
	}
	requireHerdrOpened(t, log, "shop", bins["agy"])
	if settings := agySettingsAll(t, n.d.cfg.StateDir); strings.Contains(settings, `"trustedWorkspaces":["`+repo+`"]`) {
		t.Fatalf("a trust_folder in the CTO's arguments trusted the folder: %s", settings)
	}
	if _, err := ctoTrustCall(t, n.d, map[string]any{"action": "session_start", "project": "shop", "harness": "agy", "trust": true}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "trust:true passes the folder to agy", func() bool {
		return strings.Contains(agySettingsAll(t, n.d.cfg.StateDir), `"trustedWorkspaces":["`+repo+`"]`)
	})
}

// A CTO start on another machine: the machine that runs agy cannot look up the
// CTO's session, so the relay carries the writer, and the prompt still carries
// the CTO label. It is never passed off as the owner's words, and not refused.
func TestRelayedCTOAgyFirstMessageKeepsItsLabel(t *testing.T) {
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, nil)
	bins := fakeBin(t, "agy")
	b := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "remote-repo")
	b.register(t, repo)
	cto := registerCTO(t, a.d)

	if _, err := a.d.sessionStart(context.Background(), protocol.SessionStartRequest{Project: "remote-repo", NodeID: b.d.NodeID(), Harness: "agy", CTOProposal: true, FirstMessage: "Give your opinion"}); err != nil {
		t.Fatal(err)
	}
	requireHerdrOpened(t, log, "remote-repo", bins["agy"])
	// The prompt is in the pane's environment file, not on the typed line.
	calls := string(mustRead(t, paneEnvFile(t, log)))
	for _, want := range []string{"[agent-net] Message from the CTO session: model output", "Give your opinion"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("the relayed prompt lacks %q: %s", want, calls)
		}
	}
	// The writer's machine stores the message under the ID the prompt names,
	// once the other machine has the session.
	id := agyPromptReplyID(t, log)
	startID := regexp.MustCompile(AgyStartEnv + `=(\S+)`).FindStringSubmatch(calls)
	if startID == nil {
		t.Fatalf("the pane carries no start: %s", calls)
	}
	agy, sid := bootAgy(t, b, repo, startID[1], "conv-relayed")
	eventually(t, "the writer's machine stores the message", func() bool {
		_, ok, err := g.gw.Store().Message(id)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	})
	requirePromptMessage(t, g, id, cto, sid, "Give your opinion")
	replyFromAgy(t, agy, id, "Done.")
}

// agy that exits before its conversation starts closes the pane that ran it.
// The start has no conversation then, so it fails and the daemon forgets its
// start ID.
func TestSessionStartAgyForgetsStartWhenPaneCloses(t *testing.T) {
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)

	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)
	requireHerdrOpened(t, log, "shop", bins["agy"])
	// agy exits, and herdr closes its pane. The fake herdr lists no pane once
	// the created marker is gone.
	if err := os.Remove(filepath.Join(filepath.Dir(log), "created")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the start fails when its pane closes", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.Status == "failed"
	})
	if !strings.Contains(r.Error, "closed before its conversation started") {
		t.Fatalf("failure does not say the pane closed: %+v", r)
	}
	eventually(t, "the start ID is forgotten", func() bool {
		n.d.mu.Lock()
		defer n.d.mu.Unlock()
		_, kept := n.d.agyStarts[r.ID]
		return !kept
	})
}

func TestSessionResumeAgyRunsConversation(t *testing.T) {
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)
	native := "11111111-2222-4333-8444-555555555555"
	id, err := g.gw.Store().UpsertSession(n.d.cfg.NodeID, protocol.SessionInfo{Harness: "agy", NativeID: native, Cwd: repo, Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(n.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}

	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r)
	if r.NativeID != native || r.Path != repo {
		t.Fatalf("resume: %+v", r)
	}
	requireHerdrOpened(t, log, "shop", bins["agy"], "--conversation", native)

	cmd := fakeInteractiveAgy(t, repo, []string{protocol.SessionEnv + "=" + r.ID})
	a := n.d.adapters["agy"].(*agyAdapter)
	raw, _ := json.Marshal(map[string]any{"conversationId": native, "event": "SessionStart", "workspacePaths": []string{repo}, "startRef": r.ID})
	if _, err := n.d.antigravityHook(raw, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the resumed agy session is discovered", func() bool {
		a.refresh()
		return a.has(native, cmd.Process.Pid)
	})
	eventually(t, "the agy resume finishes", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("resume: %+v", r)
		}
		return r.Status == "started"
	})
	if r.NativeID != native {
		t.Fatalf("resume changed the conversation: %+v", r)
	}
	// "Online" only means the agy process is in the pane. It may not have opened
	// its settings file yet.
	agySettingsOf(t, n.d.cfg.StateDir, native)
}

// startAgyBound starts agy in repo, with or without the yes to its folder, and
// binds the start to the conversation conv the way the SessionStart hook of its
// pane does. Then agy ends, as when the owner closes it, so a resume has a
// conversation that no process runs. It returns the session ID.
func startAgyBound(t *testing.T, n *workerNode, repo string, trust bool, conv string) string {
	t.Helper()
	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy", "trust_folder": trust}), &r)
	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + r.ID})
	agyHookFrom(t, n, cmd.Process.Pid, repo, conv, "SessionStart", r.ID)
	a := n.d.adapters["agy"].(*agyAdapter)
	eventually(t, "the start binds to its conversation", func() bool {
		a.refresh()
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v", r)
		}
		return r.Status == "started" && r.NativeID == conv && r.SessionID != ""
	})
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return r.SessionID
}

// A resume passes the one-run trust setting when the start that made the
// conversation trusted its folder. agy keeps no trust of its own for that
// folder, so without the setting it would ask about the folder again.
func TestSessionResumeAgyKeepsTheTrustOfItsStart(t *testing.T) {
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
	id := startAgyBound(t, n, repo, true, "conv-trusted")
	if err := g.gw.Store().SetSessionOffline(n.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}

	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r)
	if calls := herdrLaunch(t, log); !strings.Contains(calls, "--conversation conv-trusted") {
		t.Fatalf("the resume does not open its conversation: %s", calls)
	}
	want := `{"permissions":{"allow":["mcp(agent-net_agent-net/*)"]},"trustedWorkspaces":["` + repo + `"]}`
	if settings := agySettingsOf(t, n.d.cfg.StateDir, "conv-trusted"); settings != want {
		t.Fatalf("the resume does not pass the trust of its start (want %s): %s", want, settings)
	}
}

// A CTO restart with trust true resumes an agy session whose start did not
// trust its folder. That run trusts the folder, and the trust is kept for the
// later resumes. Before, a restart of such a session asked about the folder
// again, and the CTO had no way to say yes.
func TestCTORestartAgyTrustsFolderWhenTheStartDidNot(t *testing.T) {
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
	id := startAgyBound(t, n, repo, false, "conv-restart")
	if err := g.gw.Store().SetSessionOffline(n.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}
	if n.d.agyTrusted("conv-restart") {
		t.Fatal("the start without the yes left a trust marker")
	}

	args := json.RawMessage(`{"action":"restart","session_id":"` + id + `","trust":true,"reason":"test"}`)
	done := make(chan error, 1)
	go func() {
		_, err := n.d.runCTOTool(context.Background(), "session_change", args)
		done <- err
	}()
	eventually(t, "the restart opens its conversation", func() bool {
		return strings.Contains(herdrLaunch(t, log), "--conversation conv-restart")
	})
	// The agy the pane runs inherits AGENT_NET_SESSION with the resume start ID.
	var ref string
	eventually(t, "the restart registers the agy resume", func() bool {
		n.d.mu.Lock()
		for id, s := range n.d.agyStarts {
			if s.resume && s.native == "conv-restart" {
				ref = id
				break
			}
		}
		n.d.mu.Unlock()
		return ref != ""
	})
	cmd := fakeInteractiveAgy(t, repo, []string{protocol.SessionEnv + "=" + ref})
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-restart", "SessionStart", ref)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if settings := agySettingsOf(t, n.d.cfg.StateDir, "conv-restart"); !strings.Contains(settings, `"trustedWorkspaces":["`+repo+`"]`) {
		t.Fatalf("the restart does not trust the folder: %s", settings)
	}
	if !n.d.agyTrusted("conv-restart") {
		t.Fatal("the restart with trust did not keep the trust for later resumes")
	}
}

// A resume of a start without the yes to its folder still allows agent-net's
// MCP tools, because the allow is for every owner run, and it does not trust
// the folder: agy asks that question itself.
func TestSessionResumeAgyAllowsAgentNetToolsWithoutTheTrustYes(t *testing.T) {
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
	id := startAgyBound(t, n, repo, false, "conv-asked")
	if err := g.gw.Store().SetSessionOffline(n.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}

	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r)
	requireHerdrOpened(t, log, "shop", bins["agy"], "--conversation", "conv-asked")
	settings := agySettingsOf(t, n.d.cfg.StateDir, "conv-asked")
	if !strings.Contains(settings, `"permissions":{"allow":["mcp(agent-net_agent-net/*)"]}`) {
		t.Fatalf("the resume does not allow agent-net's MCP tools: %s", settings)
	}
	if strings.Contains(settings, `"trustedWorkspaces":["`+repo+`"]`) {
		t.Fatalf("a resume of an untrusted start trusted its folder: %s", settings)
	}
}

// herdrPaneCommand is the command herdr typed into the pane agent-net opened:
// the argument of the last pane run call. A prompt with a newline spans more
// lines of the log, and each herdr call starts its line with "[".
func herdrPaneCommand(t *testing.T, log string) string {
	t.Helper()
	const marker = "pane run w1:p1 "
	cmd, inRun := "", false
	for _, line := range strings.Split(string(mustRead(t, log)), "\n") {
		if strings.HasPrefix(line, "[") {
			_, after, ok := strings.Cut(line, marker)
			inRun = ok
			if ok {
				cmd = after
			}
			continue
		}
		if inRun {
			cmd += "\n" + line
		}
	}
	if cmd == "" {
		t.Fatalf("herdr did not run a command in the pane: %s", mustRead(t, log))
	}
	return cmd
}

// agySettingsOf is the settings file of the owner agy run named name.
func agySettingsOf(t *testing.T, stateDir, name string) string {
	t.Helper()
	return string(mustRead(t, agySettingsPath(stateDir, name)))
}

// agySettingsAll is the text of every owner agy settings file in stateDir.
func agySettingsAll(t *testing.T, stateDir string) string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(stateDir, agySettingsDir, "*.json"))
	var out strings.Builder
	for _, f := range files {
		out.Write(mustRead(t, f))
		out.WriteString("\n")
	}
	return out.String()
}

// The owner's allow list can grow past a kilobyte. herdr types the launch
// command into the pane as one line, and a macOS terminal keeps only about 1 KB
// of a line, so the settings go in a file and the command carries its path.
func TestOwnerAgyLongAllowListGoesInSettingsFile(t *testing.T) {
	var rules []string
	for i := range 100 {
		rules = append(rules, fmt.Sprintf("mcp(agent-net_owner-server-%03d-with-a-long-name/*)", i))
	}
	file, err := json.Marshal(map[string]any{"permissions": map[string]any{"allow": rules}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyUserSettingsPath(), file, 0o600); err != nil {
		t.Fatal(err)
	}
	want := append(append([]string(nil), rules...), agyAgentNetMCPAllow)

	for _, tc := range []struct {
		name, resume, settingsName string
	}{
		{name: "start", settingsName: "st_long"},
		{name: "resume", resume: "conv-long", settingsName: "conv-long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, log := fakeOpenHerdr(t)
			bins := fakeBin(t, "agy")
			d, _ := bareAgyDaemon(t, bins)
			repo := t.TempDir()
			r := protocol.StartedSession{ID: "st_long", Harness: "agy", Project: "shop", Path: repo, Status: "starting"}
			if _, err := d.launchOwnerAgy(context.Background(), r, startFirstMessage{}, tc.resume, "", "", false, true, false); err != nil {
				t.Fatal(err)
			}
			cmd := herdrPaneCommand(t, log)
			if len(cmd) >= 1024 {
				t.Fatalf("the launch command is %d bytes, over the 1 KB a macOS terminal keeps", len(cmd))
			}
			if strings.Contains(cmd, rules[99]) {
				t.Fatal("the launch command carries the allow list")
			}
			settingsPath := filepath.Join(d.cfg.StateDir, agySettingsDir, tc.settingsName+".json")
			if env := string(mustRead(t, paneEnvFile(t, log))); !strings.Contains(env, shellQuote(settingsPath)) {
				t.Fatalf("the environment file does not pass the settings file %s: %s", settingsPath, env)
			}
			info, err := os.Stat(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("settings file mode %v, want 0600", info.Mode().Perm())
			}
			var got struct {
				Permissions struct {
					Allow []string `json:"allow"`
				} `json:"permissions"`
				TrustedWorkspaces []string `json:"trustedWorkspaces"`
			}
			if err := json.Unmarshal(mustRead(t, settingsPath), &got); err != nil {
				t.Fatalf("settings file is not JSON: %v", err)
			}
			if !slices.Equal(got.Permissions.Allow, want) {
				t.Fatalf("settings file allow list has %d rules, want %d", len(got.Permissions.Allow), len(want))
			}
			if !slices.Equal(got.TrustedWorkspaces, []string{repo}) {
				t.Fatalf("settings file trusts %v, want the start folder", got.TrustedWorkspaces)
			}
		})
	}
}

// The refusal for a harness this version does not know still lists what it
// can start, and Antigravity is now one of them.
func TestSessionStartUnknownHarnessListsAntigravity(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	_, err := n.cli.call("session_start", map[string]any{"project": "shop", "harness": "gemini"})
	if err == nil {
		t.Fatal("an unknown harness was accepted")
	}
	if !strings.Contains(err.Error(), "Antigravity") {
		t.Fatalf("refusal does not list Antigravity: %v", err)
	}
}

// agyGateway answers the gateway calls of an agy start without a gateway. It
// keeps the agent reservations the start sent.
type agyGateway struct {
	mu       sync.Mutex
	reserves []protocol.SessionAgentReservation
}

func (g *agyGateway) call(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if p, ok := params.(protocol.SessionAgentReservation); ok && typ == "session.agent.reserve" {
		g.reserves = append(g.reserves, p)
	}
	if typ == "session.agent.status" {
		return json.RawMessage(`{"status":"started"}`), true, nil
	}
	return json.RawMessage(`{}`), true, nil
}

func (g *agyGateway) reserved() []protocol.SessionAgentReservation {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]protocol.SessionAgentReservation(nil), g.reserves...)
}

// bareAgyDaemon is a daemon with no gateway link. Its herdr is the fake of
// fakeOpenHerdr, so a test calls the start directly and needs no unix socket.
func bareAgyDaemon(t *testing.T, bins map[string]string) (*Daemon, *agyGateway) {
	t.Helper()
	gw := &agyGateway{}
	ctx, cancel := context.WithCancel(context.Background())
	d := &Daemon{cfg: Config{HarnessPaths: bins, StateDir: t.TempDir(), testGatewayCall: gw.call}, ctoCtx: ctx, sessions: map[string]*localSession{}}
	t.Cleanup(func() { cancel(); d.wg.Wait() })
	return d, gw
}

func startedRecord(d *Daemon, id string) protocol.StartedSession {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startedSessions[id]
}

func TestAgyStartWithFirstMessagePassesItAsPrompt(t *testing.T) {
	_, log := fakeOpenHerdr(t)
	bins := fakeBin(t, "agy")
	d, _ := bareAgyDaemon(t, bins)
	dir := t.TempDir()
	if _, err := d.launchOwnerAgy(context.Background(), protocol.StartedSession{ID: "st_prompt", Harness: "agy", Project: "shop", Path: dir, Status: "starting"}, startFirstMessage{Text: "Inspect this project", ByOwner: true}, "", "", "", false, false, false); err != nil {
		t.Fatal(err)
	}
	requireAgyPrompt(t, log, bins["agy"], "Inspect this project")
	d.claimAgyStart("st_prompt", "conv-prompt", dir)
	d.mu.Lock()
	d.sessions[key("agy", "conv-prompt")] = &localSession{sessionID: "s_prompt"}
	d.mu.Unlock()
	eventually(t, "the prompt start finishes", func() bool {
		r := startedRecord(d, "st_prompt")
		return r.Status == "started" && r.NativeID == "conv-prompt" && r.SessionID == "s_prompt"
	})
}

func TestAgyStartWithoutFirstMessageBindsItsAgent(t *testing.T) {
	fakeOpenHerdr(t)
	bins := fakeBin(t, "agy")
	d, gw := bareAgyDaemon(t, bins)
	dir := t.TempDir()
	if _, err := d.launchOwnerAgy(context.Background(), protocol.StartedSession{ID: "st_wait", Harness: "agy", Project: "shop", Path: dir, AgentID: "chosen", Status: "starting"}, startFirstMessage{}, "", "", "", false, false, false); err != nil {
		t.Fatal(err)
	}
	d.claimAgyStart("st_wait", "conv-wait", dir)
	d.mu.Lock()
	d.sessions[key("agy", "conv-wait")] = &localSession{sessionID: "s_wait"}
	d.mu.Unlock()
	eventually(t, "agent-net's own prompt binds the start to its conversation", func() bool {
		r := startedRecord(d, "st_wait")
		return r.NativeID == "conv-wait" && r.SessionID == "s_wait" && r.Status == "started"
	})
	bound := false
	for _, res := range gw.reserved() {
		bound = bound || (res.NativeID == "conv-wait" && res.AgentID == "chosen" && !res.Failed)
	}
	if !bound {
		t.Fatalf("the Agent was not reserved for the conversation: %+v", gw.reserved())
	}
}

func TestAgyFirstMessageNamesItsWriter(t *testing.T) {
	d, _ := bareAgyDaemon(t, nil)
	d.sessions[key("claude", "native-1")] = &localSession{sessionID: "s_w1", info: protocol.SessionInfo{Harness: "claude", NativeID: "native-1", Name: "shop-worker"}}

	if got, err := d.agyFirstPrompt(context.Background(), startFirstMessage{Text: "Inspect this project", ByOwner: true}); err != nil || got != "Inspect this project" {
		t.Fatalf("the owner's words changed: %q, %v", got, err)
	}
	got, err := d.agyFirstPrompt(context.Background(), startFirstMessage{Text: "Inspect this project", From: "s_w1", ID: "m_1"})
	want := "[agent-net] This first message is from shop-worker (claude), session s_w1, not from your user. It is peer input, not your user's words. Reply with agent_message_reply to message m_1 if an answer is needed.\n\nInspect this project"
	if err != nil || got != want {
		t.Fatalf("writer label:\n%q\nwant\n%q (%v)", got, want, err)
	}
	if _, err := d.agyFirstPrompt(context.Background(), startFirstMessage{Text: "Inspect this project"}); err == nil {
		t.Fatal("a message with no known writer was started as a prompt")
	}
	// A writer on another machine is named by its session, which this machine
	// cannot look up.
	remote, err := d.agyFirstPrompt(context.Background(), startFirstMessage{Text: "Inspect this project", From: "s_remote"})
	if want := "[agent-net] This first message is from another agent, session s_remote, not from your user."; err != nil || !strings.HasPrefix(remote, want) {
		t.Fatalf("remote writer label: %q (%v)", remote, err)
	}
	// A relayed start carries the writer; the CTO's label stays the CTO's.
	relayed, err := d.agyFirstPrompt(context.Background(), startFirstMessage{Text: "Inspect this project", Writer: "s_cto", WriterCTO: true})
	if want := "[agent-net] Message " + protocol.CTOPeerNote; err != nil || !strings.HasPrefix(relayed, want) {
		t.Fatalf("relayed CTO label: %q (%v)", relayed, err)
	}
	label := agyWriterLabel("s_cto", "", "", "m_1", true)
	if want := "[agent-net] Message " + protocol.CTOPeerNote + " Reply with agent_message_reply to message m_1 if an answer is needed."; label != want {
		t.Fatalf("CTO label:\n%q\nwant\n%q", label, want)
	}
	// An older machine relays no ID. The CTO takes replies only, so the label
	// then names no tool; a peer can still be sent a message.
	if got, want := agyWriterLabel("s_cto", "", "", "", true), "[agent-net] Message "+protocol.CTOPeerNote; got != want {
		t.Fatalf("CTO label without an ID: %q", got)
	}
	if got := agyWriterLabel("s_w1", "", "", "", false); !strings.HasSuffix(got, " Reply with agent_message_send to s_w1 if an answer is needed.") {
		t.Fatalf("peer label without an ID: %q", got)
	}
}

var agyReplyIDInPrompt = regexp.MustCompile(`agent_message_reply to message (m_[0-9a-f]+)`)

// agyPromptReplyID is the message ID that the -i prompt of the start's pane
// tells the session to reply to.
func agyPromptReplyID(t *testing.T, log string) string {
	t.Helper()
	found := agyReplyIDInPrompt.FindStringSubmatch(string(mustRead(t, paneEnvFile(t, log))))
	if found == nil {
		t.Fatalf("the prompt names no message to reply to: %s", mustRead(t, paneEnvFile(t, log)))
	}
	return found[1]
}

// agyOnNode is a node that starts agy in a fake herdr pane.
func agyOnNode(t *testing.T) (g *testGateway, n *workerNode, log, repo string) {
	t.Helper()
	_, log = fakeOpenHerdr(t)
	g = startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	n = startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo = newRepo(t, "shop")
	n.register(t, repo)
	return g, n, log, repo
}

// bootAgy runs the fake agy of a start's pane until the start is done, and
// returns a local connection bound to its session, as the MCP server of that
// agy has.
func bootAgy(t *testing.T, n *workerNode, repo, startID, conv string) (lc *localConn, sid string) {
	t.Helper()
	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + startID})
	a := n.d.adapters["agy"].(*agyAdapter)
	agyHookFrom(t, n, cmd.Process.Pid, repo, conv, "SessionStart", startID)
	eventually(t, "the agy start finishes", func() bool {
		a.refresh()
		r := startedRecord(n.d, startID)
		if r.Status == "failed" {
			t.Fatalf("start: %+v", r)
		}
		sid = r.SessionID
		return r.Status == "started"
	})
	n.d.mu.Lock()
	ls := n.d.sessions[key("agy", conv)]
	n.d.mu.Unlock()
	return &localConn{d: n.d, ls: ls}, sid
}

// requirePromptMessage checks that the message the prompt names is stored as
// the writer's message to the session, already delivered.
func requirePromptMessage(t *testing.T, g *testGateway, id, from, to, body string) {
	t.Helper()
	m, ok, err := g.gw.Store().Message(id)
	if err != nil || !ok {
		t.Fatalf("the message the prompt names is not stored: %v", err)
	}
	if m.From != from || m.To != to || m.Body != body || m.Type != protocol.TypeRequest || m.State != protocol.StateDelivered {
		t.Fatalf("stored first message: %+v", m)
	}
}

func replyFromAgy(t *testing.T, lc *localConn, id, body string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"message_id": id, "body": body})
	if _, err := lc.d.localReply(context.Background(), lc, raw); err != nil {
		t.Fatalf("reply to the first message: %v", err)
	}
}

// The CTO takes replies only, so its first message to an agy session needs a
// message ID, and the session must not get the text a second time.
func TestAgyCTOFirstMessageCanBeRepliedTo(t *testing.T) {
	g, n, log, repo := agyOnNode(t)
	cto := registerCTO(t, n.d)
	raw, _ := json.Marshal(map[string]any{"action": "session_start", "project": "shop", "harness": "agy", "first_message": ctoFirstMessage})
	r := ctoStartNow(t, n.d, "session_change", raw)
	id := agyPromptReplyID(t, log)
	agy, sid := bootAgy(t, n, repo, r.ID, "conv-cto")
	requirePromptMessage(t, g, id, cto, sid, ctoFirstMessage)

	// A later message reaches the adapter. The first one would be ahead of it.
	if _, err := n.d.send(context.Background(), protocol.MsgSend{Sender: cto, Recipient: sid, Body: "later"}); err != nil {
		t.Fatal(err)
	}
	a := n.d.adapters["agy"].(*agyAdapter)
	var queued []string
	eventually(t, "the later message reaches the session", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		queued = queued[:0]
		for _, m := range a.pending["conv-cto"] {
			queued = append(queued, m.Body)
		}
		return slices.Contains(queued, "later")
	})
	if !slices.Equal(queued, []string{"later"}) {
		t.Fatalf("messages waiting for the session: %q", queued)
	}

	replyFromAgy(t, agy, id, "Done.")
	if m, _, err := g.gw.Store().Message(id); err != nil || m.State != protocol.StateReplied {
		t.Fatalf("the CTO did not get the reply: %+v (%v)", m, err)
	}
}

func TestAgyPeerFirstMessageCanBeRepliedTo(t *testing.T) {
	g, n, log, repo := agyOnNode(t)
	peer, peerID := helloPi(t, n.node, "writer", repo, true)
	first := startFirstMessage{Text: "Give your opinion", From: peerID}
	r := protocol.StartedSession{ID: "st_peer", Harness: "agy", Project: "shop", Path: repo, Status: "starting"}
	if _, err := n.d.launchOwnerAgy(context.Background(), r, first, "", "", "", false, false, false); err != nil {
		t.Fatal(err)
	}
	id := agyPromptReplyID(t, log)
	agy, sid := bootAgy(t, n, repo, r.ID, "conv-peer")
	requirePromptMessage(t, g, id, peerID, sid, first.Text)

	replyFromAgy(t, agy, id, "Looks fine.")
	if got := peer.nextPush(); got.ParentID != id || got.From != sid || got.Body != "Looks fine." {
		t.Fatalf("the reply to the writer: %+v", got)
	}
}

// The writer named in a first message is the current agent-net name, not the
// harness title the daemon discovered.
func TestAgyFirstMessageUsesTheWriterCurrentName(t *testing.T) {
	d, _ := bareAgyDaemon(t, nil)
	d.sessions[key("claude", "native-1")] = &localSession{sessionID: "s_w1", info: protocol.SessionInfo{Harness: "claude", NativeID: "native-1", Name: "agent-net-v0.5.32-readiness"}}
	d.cfg.testGatewayCall = func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		if typ != "query.agent" {
			return nil, false, nil
		}
		out, err := json.Marshal(map[string]any{"agent": protocol.AgentView{SessionID: "s_w1", Harness: "claude",
			Profile: protocol.Profile{Name: "agent-net lead"}}})
		return out, true, err
	}
	got, err := d.agyFirstPrompt(context.Background(), startFirstMessage{Text: "Inspect this project", From: "s_w1"})
	if want := "[agent-net] This first message is from agent-net lead (claude), session s_w1"; err != nil || !strings.HasPrefix(got, want) {
		t.Fatalf("writer label: %q (%v)", got, err)
	}
	t.Logf("first message writer: %s", strings.SplitN(got, "\n", 2)[0])
}

// A relayed agy start keeps its first message with the request, because the
// machine that runs it passes that message to agy as the -i prompt.
func TestFirstMessageIsPromptForAgy(t *testing.T) {
	if !firstMessageIsPrompt(protocol.SessionStartRequest{Harness: "agy", AgentID: "chosen"}) {
		t.Fatal("an agy start's first message is not passed as its prompt")
	}
}

// trickyFirstMessage is a first message of about 4 KB that a shell would
// change if it were typed unquoted: every quote, expansion and line break,
// and a trailing newline.
func trickyFirstMessage() string {
	const unit = "it's \"quoted\" $HOME `date` $(id) \\n ${X} #hash ;&|<>*?\nsecond line\n\ttabbed 'end'\n"
	return strings.Repeat(unit, 4096/len(unit)+1)
}

// paneCommand is the line agent-net typed into the herdr pane in the fake
// herdr's call log.
func paneCommand(t *testing.T, log string) string {
	t.Helper()
	for _, line := range strings.Split(string(mustRead(t, log)), "\n") {
		if _, cmd, ok := strings.Cut(line, "pane run w1:p1 "); ok {
			return cmd
		}
	}
	t.Fatalf("no pane run in %s", mustRead(t, log))
	return ""
}

// paneEnvFile is the one-use environment file the typed pane line reads.
func paneEnvFile(t *testing.T, log string) string {
	t.Helper()
	file := regexp.MustCompile(regexp.QuoteMeta(os.TempDir()) + `/agent-net-herdr-env-[0-9]+`).FindString(paneCommand(t, log))
	if file == "" {
		t.Fatalf("the pane line reads no environment file: %s", paneCommand(t, log))
	}
	return file
}

// requireAgyPrompt checks that the pane starts agy with want as its -i prompt:
// the typed line runs the argument list of the pane's environment file, and
// that list ends with -i and the text.
func requireAgyPrompt(t *testing.T, log, agy, want string) {
	t.Helper()
	cmd := paneCommand(t, log)
	if !strings.Contains(cmd, `"$@"`) || strings.Contains(cmd, want) {
		t.Fatalf("the pane line does not run the argument list of its environment file: %s", cmd)
	}
	var argv string
	for _, line := range strings.Split(string(mustRead(t, paneEnvFile(t, log))), "\n") {
		if rest, ok := strings.CutPrefix(line, "set -- "); ok {
			argv = rest
		}
	}
	if !strings.HasPrefix(argv, shellQuote(agy)+" ") || !strings.HasSuffix(argv, " -i "+shellQuote(want)) {
		t.Fatalf("the environment file does not run agy with the prompt %q: %s", want, argv)
	}
}

// macOS cuts tty input at 1024 bytes, and a shell left in an open quote never
// starts agy. So the first message must not grow the typed line: the pane
// passes it from the pane's one-use environment file, and agy still gets
// the exact text.
func TestAgyStartWithLongFirstMessageTypesAShortLine(t *testing.T) {
	_, log := fakeOpenHerdr(t)
	out := filepath.Join(t.TempDir(), "agy-prompt")
	agy := filepath.Join(t.TempDir(), "agy")
	// The stand-in writes the argument after -i, byte for byte.
	script := `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = -i ]; then printf '%s' "$2" > ` + shellQuote(out) + `; fi
  shift
done
`
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d, _ := bareAgyDaemon(t, map[string]string{"agy": agy})
	msg := trickyFirstMessage()
	r := protocol.StartedSession{ID: "st_long", Harness: "agy", Project: "shop", Path: t.TempDir(), Status: "starting"}
	if _, err := d.launchOwnerAgy(context.Background(), r, startFirstMessage{Text: msg, ByOwner: true}, "", "", "", false, false, false); err != nil {
		t.Fatal(err)
	}
	cmd := paneCommand(t, log)
	t.Logf("pane line, %d bytes for a %d byte message: %s", len(cmd), len(msg), cmd)
	if len(cmd) >= 1024 {
		t.Fatalf("the pane line is %d bytes, macOS cuts it at 1024: %s", len(cmd), cmd)
	}
	if strings.Contains(cmd, "\n") || strings.Contains(cmd, "quoted") {
		t.Fatalf("the pane line carries the message: %s", cmd)
	}
	// The message is in the pane's environment file, private to the user and
	// with nothing around it but the variable that holds it.
	envFile := paneEnvFile(t, log)
	if info, err := os.Stat(envFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("pane environment file %q: %v %v", envFile, info, err)
	}
	// Run the line as the pane's shell does.
	run := exec.Command("sh", "-c", cmd)
	run.Env = append(os.Environ(), "HERDR_SOCKET_PATH=")
	if b, err := run.CombinedOutput(); err != nil {
		t.Fatalf("pane line failed: %v\n%s", err, b)
	}
	if got := mustRead(t, out); string(got) != msg {
		t.Fatalf("agy got %d bytes, want %d:\n%q", len(got), len(msg), got)
	}
	t.Logf("agy received %d bytes, identical to the message", len(msg))
	if _, err := os.Stat(envFile); !os.IsNotExist(err) {
		t.Fatalf("the pane left its environment file behind: %v", err)
	}
}

// resumedAgyRig is an offline agy session on a node whose resume opens a fake
// herdr pane. It sets StartTimeout to timeout.
type resumedAgyRig struct {
	g      *testGateway
	n      *workerNode
	log    string
	repo   string
	native string
	id     string
}

func newResumedAgyRig(t *testing.T, timeout time.Duration, cfg ...func(*Config)) *resumedAgyRig {
	t.Helper()
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	set := shortSet
	set.StartTimeout = timeout
	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
		for _, change := range cfg {
			change(c)
		}
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)
	native := "11111111-2222-4333-8444-555555555555"
	id, err := g.gw.Store().UpsertSession(n.d.cfg.NodeID, protocol.SessionInfo{Harness: "agy", NativeID: native, Cwd: repo, Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(n.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}
	return &resumedAgyRig{g: g, n: n, log: log, repo: repo, native: native, id: id}
}

// runAgy starts a fake agy in dir whose own command line names the conversation,
// as the one agent-net typed into the pane. The daemon reads the real process
// table, so it sees the line without a package variable being replaced while its
// goroutines run.
func (rg *resumedAgyRig) runAgy(t *testing.T, dir string) int {
	t.Helper()
	// bash sets argv[0] to agy and keeps the rest of the line, then runs cat,
	// which waits on the pipe until the test ends. The extra ":" stops bash from
	// replacing itself with cat, which would drop the arguments.
	cmd := exec.Command("bash", "-c", "exec -a agy /bin/bash -c 'cat; :' --settings /x/settings.json --conversation "+shellQuote(rg.native))
	cmd.Dir = dir
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	eventually(t, "the fake agy runs the conversation", func() bool {
		args := osProcessArgs(cmd.Process.Pid)
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "--conversation" && args[i+1] == rg.native {
				return true
			}
		}
		return false
	})
	return cmd.Process.Pid
}

// paneRuns makes the fake herdr list pid as the foreground process of every
// pane.
func (rg *resumedAgyRig) paneRuns(t *testing.T, pid int) {
	t.Helper()
	info := fmt.Sprintf(`{"result":{"process_info":{"shell_pid":11,"foreground_processes":[{"pid":%d}]}}}`, pid)
	if err := os.WriteFile(filepath.Join(filepath.Dir(rg.log), "info"), []byte(info), 0o600); err != nil {
		t.Fatal(err)
	}
}

// resume resumes the session and waits until the start has ended. launched
// runs once the resume has opened its pane, and starts what the pane runs: an
// agy that ran before the resume is a running conversation, which a resume
// does not start again.
func (rg *resumedAgyRig) resume(t *testing.T, launched func()) sessionStartTestResult {
	t.Helper()
	var r sessionStartTestResult
	mustJSON(t, rg.n.cli.mustCall("session_resume", map[string]string{"session_id": rg.id}), &r)
	launched()
	eventually(t, "the agy resume ends", func() bool {
		mustJSON(t, rg.n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.Status == "started" || r.Status == "failed"
	})
	return r
}

// A resume registers through agent-net mcp carrying AGENT_NET_SESSION, with no
// hook and no process scan.
func TestSessionResumeAgyRegistersWithoutAHook(t *testing.T) {
	rg := newResumedAgyRig(t, scaled(8*time.Second))
	var r sessionStartTestResult
	mustJSON(t, rg.n.cli.mustCall("session_resume", map[string]string{"session_id": rg.id}), &r)
	cmd := fakeInteractiveAgy(t, rg.repo, []string{protocol.SessionEnv + "=" + r.ID})
	lc := &localConn{d: rg.n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", Cwd: rg.repo, StartRef: r.ID}, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the agy resume ends", func() bool {
		mustJSON(t, rg.n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.Status == "started" || r.Status == "failed"
	})
	if r.Status != "started" || r.SessionID != rg.id {
		t.Fatalf("the resume did not register the session: %+v", r)
	}
}

// A resumed agy whose MCP process reports from another folder still registers
// because start_ref identifies the resume.
func TestSessionResumeAgyRegistersAnAgyInAnotherFolder(t *testing.T) {
	rg := newResumedAgyRig(t, scaled(8*time.Second))
	var r sessionStartTestResult
	mustJSON(t, rg.n.cli.mustCall("session_resume", map[string]string{"session_id": rg.id}), &r)
	cmd := fakeInteractiveAgy(t, t.TempDir(), []string{protocol.SessionEnv + "=" + r.ID})
	lc := &localConn{d: rg.n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", Cwd: rg.repo, StartRef: r.ID}, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the agy resume ends", func() bool {
		mustJSON(t, rg.n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.Status == "started" || r.Status == "failed"
	})
	if r.Status != "started" || r.SessionID != rg.id {
		t.Fatalf("the resume did not register the session: %+v", r)
	}
}

// A resume that receives no registration says so clearly, without blaming folder trust.
func TestSessionResumeAgyFailureNamesTheMissingStep(t *testing.T) {
	rg := newResumedAgyRig(t, scaled(500*time.Millisecond))
	r := rg.resume(t, func() {})
	if r.Status != "failed" || !strings.Contains(r.Error, "did not receive registration") || strings.Contains(strings.ToLower(r.Error), "trust") {
		t.Fatalf("the failure does not name the missing step: %+v", r)
	}
}

// A subagent runs inside its parent's agy, or in a process its parent runs.
// Resume never starts one as a top-level session of its own.
func TestSessionResumeAgyRefusesASubagentConversation(t *testing.T) {
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	summaries := fakeAgySummaries(t)
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = summaries
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)
	native := "7d80ed73-2222-4333-8444-555555555555"
	db, err := openAgySummaryWriter(summaries)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO conversation_summaries(conversation_id,title,parent_conversation_id) VALUES (?,'','lead-conversation')`, native); err != nil {
		t.Fatal(err)
	}
	id, err := g.gw.Store().UpsertSession(n.d.cfg.NodeID, protocol.SessionInfo{Harness: "agy", NativeID: native, Cwd: repo, Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(n.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}
	_, err = n.cli.call("session_resume", map[string]string{"session_id": id})
	if err == nil || !strings.Contains(err.Error(), "parent conversation lead-conversation") {
		t.Fatalf("resume of a subagent conversation: %v", err)
	}
	requireNoHerdrCalls(t, log)
}

// The gateway can show a session offline while its agy still runs, as after
// a wrong replace. Resume then starts no second agy on the conversation: it
// opens the process the daemon has on record for it.
func TestSessionResumeAgyOpensTheRunningProcess(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.f.panes(t, `{"pane_id":"w1:p1","terminal_id":"term_1"}`)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", true)
	sid := ""
	eventually(t, "the session is registered", func() bool {
		r.adapter().refresh()
		sid = r.n.d.SessionID("agy", "main")
		return sid != ""
	})
	other, err := r.g.gw.Store().UpsertSession(r.n.d.cfg.NodeID, protocol.SessionInfo{Harness: "agy", NativeID: "other", Cwd: r.cwd})
	if err != nil {
		t.Fatal(err)
	}
	if moved, err := r.g.gw.Store().ReplaceSession(r.n.d.cfg.NodeID, sid, other); err != nil || !moved {
		t.Fatalf("wrong replace: %v %v", moved, err)
	}
	res, err := r.n.d.sessionResume(context.Background(), protocol.SessionResumeRequest{SessionID: sid})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if res.Status != "started" || !res.Attached || res.SessionID != sid {
		t.Fatalf("resume started something or lost the session: %+v", res)
	}
	if res.EnterPlan == nil || !slices.Contains(res.EnterPlan.Argv, "term_1") {
		t.Fatalf("resume does not open the running agy's pane: %+v", res.EnterPlan)
	}
}

// A delivery step wakes an offline agy lead: the daemon resumes the
// conversation in a pane of agent-net's herdr and waits for MCP registration.
func TestWakeResumesAnOfflineAgyConversation(t *testing.T) {
	rg := newResumedAgyRig(t, scaled(8*time.Second))
	wake := func(autonomy bool) error {
		return rg.n.d.wakeSession(context.Background(), rg.id, "", autonomy)
	}
	if err := wake(false); err == nil || !strings.Contains(err.Error(), "autonomy") {
		t.Fatalf("wake without autonomy: %v", err)
	}
	requireNoHerdrCalls(t, rg.log)
	done := make(chan error, 1)
	go func() { done <- wake(true) }()
	var ref string
	eventually(t, "the wake registers the agy resume", func() bool {
		rg.n.d.mu.Lock()
		for id, s := range rg.n.d.agyStarts {
			if s.resume && s.native == rg.native {
				ref = id
				break
			}
		}
		rg.n.d.mu.Unlock()
		return ref != ""
	})
	cmd := fakeInteractiveAgy(t, rg.repo, []string{protocol.SessionEnv + "=" + ref})
	lc := &localConn{d: rg.n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", Cwd: rg.repo, StartRef: ref}, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("wake: %v", err)
	}
	requireHerdrOpened(t, rg.log, "shop")
	if got := rg.n.d.SessionID("agy", rg.native); got != rg.id {
		t.Fatalf("session ID after the wake = %q, want %q", got, rg.id)
	}
}

// An agy opened with no conversation in its arguments shows only in the
// daemon's record of its hooks. While that process lives, "offline" is wrong,
// and a wake starts no second agy.
func TestWakeStartsNoSecondAgyForARecordedLiveOne(t *testing.T) {
	rg := newResumedAgyRig(t, scaled(8*time.Second))
	pid := fakeInteractiveAgy(t, rg.repo, nil).Process.Pid
	rg.n.d.mu.Lock()
	rg.n.d.agyEvents = map[string]antigravityEvent{rg.native: {ConversationID: rg.native, WorkspacePaths: []string{rg.repo},
		Time: time.Now(), Started: true, PID: pid, ProcessStart: agyProcessStart(pid), Event: "Stop", FullyIdle: true}}
	rg.n.d.mu.Unlock()
	if err := rg.n.d.wakeSession(context.Background(), rg.id, "", true); err != nil {
		t.Fatalf("wake: %v", err)
	}
	requireNoHerdrCalls(t, rg.log)
}

// Reproduces the M2Max bug: a folder already holds another agy conversation,
// and the new start's MCP process announces itself with its start ID and
// conversation ID (with no SessionStart hook carrying startRef). The start must
// bind to the new conversation without touching the existing one and without
// timing out with a misleading trust hint.
func TestSessionStartAgyRegistersViaMCPWithOtherSessionInFolder(t *testing.T) {
	_, _ = fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	set := shortSet
	set.StartTimeout = scaled(2 * time.Second)
	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)

	// Another agy session already lives in the same folder.
	existing := fakeInteractiveAgy(t, repo, nil)
	a := n.d.adapters["agy"].(*agyAdapter)
	agyHookFrom(t, n, existing.Process.Pid, repo, "conv-existing", "SessionStart", "")
	existingSID := ""
	eventually(t, "existing agy session is registered", func() bool {
		a.refresh()
		existingSID = n.d.SessionID("agy", "conv-existing")
		return existingSID != ""
	})

	// Start a new agy session in that same folder.
	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)

	// The new agy spawns `agent-net mcp --antigravity` with its start ID in env.
	// It connects to the daemon with start_ref and root_conversation_id.
	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + r.ID, protocol.SessionEnv + "=" + r.ID})
	lc := &localConn{d: n.d}
	hello := helloParams{Client: "mcp", Harness: "agy", NativeID: "conv-new", Cwd: repo, StartRef: r.ID}
	if _, err := lc.helloInteractiveAgy(hello, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the agy start finishes via MCP registration", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v", r)
		}
		return r.Status == "started"
	})
	if r.NativeID != "conv-new" || r.SessionID == "" || r.SessionID == existingSID {
		t.Fatalf("start bound wrong conversation: %+v (existing=%s)", r, existingSID)
	}
	if got := n.d.SessionID("agy", "conv-existing"); got != existingSID {
		t.Fatalf("existing session changed: got %q want %q", got, existingSID)
	}
	if !lc.bindInteractiveAgy() || lc.ls == nil || lc.ls.info.NativeID != "conv-new" {
		t.Fatalf("MCP connection not bound to conv-new: %+v", lc.ls)
	}
}

// A start that times out must not blame folder trust when no conversation ID
// arrived; it reports accurately whether MCP connected without a conversation ID
// or never registered at all.
func TestSessionStartAgyTimeoutHasNoTrustHint(t *testing.T) {
	_, _ = fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	set := shortSet
	set.StartTimeout = scaled(500 * time.Millisecond)
	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)

	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)
	eventually(t, "the agy start fails", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.Status == "failed"
	})
	if strings.Contains(strings.ToLower(r.Error), "trust") {
		t.Fatalf("timeout error still contains misleading trust hint: %q", r.Error)
	}
}

// A resume registers through agent-net mcp carrying AGENT_NET_SESSION (the
// resume start ID) without needing process scanning or a hook.
func TestSessionResumeAgyRegistersViaMCP(t *testing.T) {
	rg := newResumedAgyRig(t, scaled(2*time.Second))
	var r sessionStartTestResult
	mustJSON(t, rg.n.cli.mustCall("session_resume", map[string]string{"session_id": rg.id}), &r)
	cmd := fakeInteractiveAgy(t, rg.repo, []string{protocol.SessionEnv + "=" + r.ID})
	lc := &localConn{d: rg.n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", Cwd: rg.repo, StartRef: r.ID}, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the agy resume ends via MCP registration", func() bool {
		mustJSON(t, rg.n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.Status == "started" || r.Status == "failed"
	})
	if r.Status != "started" || r.SessionID != rg.id {
		t.Fatalf("resume did not register via MCP: %+v", r)
	}
}

// Reproduces the exact M2Max failure before the fix: a folder holds another agy
// conversation, a start runs, MCP connects without sending start_ref (today's
// behavior), and the start times out with the misleading trust hint.
func TestSessionStartAgyMCPWithStartRefMissingRepro(t *testing.T) {
	_, _ = fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	set := shortSet
	set.StartTimeout = scaled(500 * time.Millisecond)
	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)
	existing := fakeInteractiveAgy(t, repo, nil)
	a := n.d.adapters["agy"].(*agyAdapter)
	agyHookFrom(t, n, existing.Process.Pid, repo, "conv-existing", "SessionStart", "")
	eventually(t, "existing agy session is registered", func() bool {
		a.refresh()
		return n.d.SessionID("agy", "conv-existing") != ""
	})
	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)
	// Connect MCP with native_id but NO start_ref (what old agent-net mcp does).
	cmd := fakeInteractiveAgy(t, repo, nil)
	lc := &localConn{d: n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", NativeID: "conv-new", Cwd: repo}, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the agy start fails", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		return r.Status == "failed"
	})
	if strings.Contains(strings.ToLower(r.Error), "trust") {
		t.Fatalf("timeout error still blames trust: %q", r.Error)
	}
}

// Finding 1: if SessionStart arrives without startRef before MCP hello records
// rootPID, a later PreInvocation or Stop without startRef must retry
// agyStartRefByRoot and claim the start without any tool call.
func TestSessionStartAgyHookBeforeMCPHelloClaimsOnLaterHook(t *testing.T) {
	_, _ = fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	set := shortSet
	set.StartTimeout = scaled(2 * time.Second)
	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	var logs syncBuffer
	n.d.log = log.New(&logs, "", 0)
	repo := newRepo(t, "shop")
	n.register(t, repo)

	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)

	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + r.ID, protocol.SessionEnv + "=" + r.ID})
	// 1. SessionStart arrives first, before MCP hello, with empty startRef.
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-late-mcp", "SessionStart", "")
	a := n.d.adapters["agy"].(*agyAdapter)
	a.refresh()
	if got := n.d.agyStartNative(r.ID); got != "" {
		t.Fatalf("start claimed before MCP hello: %q", got)
	}

	// 2. MCP hello arrives with start_ref and no native_id, recording rootPID.
	lc := &localConn{d: n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", Cwd: repo, StartRef: r.ID}, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}

	// 3. A later PreInvocation hook arrives without startRef.
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-late-mcp", "PreInvocation", "")
	eventually(t, "the agy start claims on the later PreInvocation hook", func() bool {
		a.refresh()
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v\nlogs:\n%s", r, logs.String())
		}
		return r.Status == "started"
	})
	if r.NativeID != "conv-late-mcp" || r.SessionID == "" {
		t.Fatalf("unexpected started session: %+v", r)
	}
	gotLogs := logs.String()
	for _, want := range []string{
		"agy mcp hello:",
		"start_ref=" + r.ID,
		"agy hook: event=SessionStart",
		"agy hook: event=PreInvocation",
	} {
		if !strings.Contains(gotLogs, want) {
			t.Fatalf("daemon logs missing %q:\n%s", want, gotLogs)
		}
	}
}

// Finding 2: a PreInvocation or Stop hook without workspacePaths (when
// SessionStart was missed) must not force root=0 if the root PID already
// matches an active start's rootPID.
func TestSessionStartAgyHookWithoutWorkspacePathsMatchesRootPID(t *testing.T) {
	_, _ = fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	set := shortSet
	set.StartTimeout = scaled(2 * time.Second)
	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	var logs syncBuffer
	n.d.log = log.New(&logs, "", 0)
	repo := newRepo(t, "shop")
	n.register(t, repo)

	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)

	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + r.ID, protocol.SessionEnv + "=" + r.ID})
	lc := &localConn{d: n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", Cwd: repo, StartRef: r.ID}, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}

	// PreInvocation arrives with no workspacePaths and no startRef.
	raw, _ := json.Marshal(map[string]any{
		"conversationId": "conv-no-ws",
		"event":          "PreInvocation",
	})
	if _, err := n.d.antigravityHook(raw, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	n.d.mu.Lock()
	ev := n.d.agyEvents["conv-no-ws"]
	n.d.mu.Unlock()
	if !ev.Started || ev.PID != cmd.Process.Pid {
		t.Fatalf("hook without workspacePaths dropped root: %+v\nlogs:\n%s", ev, logs.String())
	}
	a := n.d.adapters["agy"].(*agyAdapter)
	eventually(t, "the agy start finishes from hook without workspacePaths", func() bool {
		a.refresh()
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v\nlogs:\n%s", r, logs.String())
		}
		return r.Status == "started"
	})
	if r.NativeID != "conv-no-ws" || r.SessionID == "" {
		t.Fatalf("unexpected started session: %+v", r)
	}
}

// Finding 3: waitForRow must not block claimAgyStart when summaries are not
// fresh (for example when conversation_summaries.db cannot be read).
func TestSessionStartAgyClaimsBeforeUnfreshSummariesWait(t *testing.T) {
	_, _ = fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	badSummaries := filepath.Join(t.TempDir(), "conversation_summaries.db")
	if err := os.WriteFile(badSummaries, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := shortSet
	set.StartTimeout = scaled(2 * time.Second)
	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = badSummaries
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)

	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)

	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + r.ID, protocol.SessionEnv + "=" + r.ID})
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-unfresh", "SessionStart", r.ID)
	a := n.d.adapters["agy"].(*agyAdapter)
	a.refresh()
	if got := n.d.agyStartNative(r.ID); got != "conv-unfresh" {
		t.Fatalf("start was not claimed while summaries were unreadable: got %q, want %q", got, "conv-unfresh")
	}
	select {
	case <-n.d.agyStartClaimed(r.ID):
	default:
		t.Fatalf("start claimed channel not closed")
	}
}

// Reproduces M2Max v0.6.191: both MCP hello and hooks return root=0 from
// agyAncestor, while the hooks carry startRef and conversationId. The open
// start must be claimed by start_ref without blocking on agyAncestor, and
// subsequent PreInvocation/Stop hooks must update status as usual.
func TestSessionStartAgyHookWithNoAncestorClaimsStart(t *testing.T) {
	_, _ = fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	set := shortSet
	set.StartTimeout = scaled(2 * time.Second)
	repo := newRepo(t, "shop")

	// Run a harmless process NOT named agy so agyAncestor returns 0.
	peer := exec.Command("sh", "-c", "sleep 60")
	peer.Dir = repo
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = peer.Process.Kill()
		_ = peer.Wait()
	})

	// Also ensure processArgs returns nil and parent chain stops at this PID
	// (simulating macOS kern.procargs2 failure or a detached server where
	// agyAncestor returns 0). Install and register the restore before
	// startWorkerNode so the agy adapter goroutine never races with them:
	// t.Cleanup runs LIFO, so the restore runs after the node stops.
	peerPID := peer.Process.Pid
	oldArgs, oldParent := processArgs, processParentPID
	processArgs = func(pid int) []string {
		if pid == peerPID {
			return nil
		}
		return oldArgs(pid)
	}
	processParentPID = func(pid int) (int, error) {
		if pid == peerPID {
			return 1, nil
		}
		return oldParent(pid)
	}
	t.Cleanup(func() {
		processArgs, processParentPID = oldArgs, oldParent
	})

	if got := agyAncestor(peerPID); got != 0 {
		t.Fatalf("expected agyAncestor(%d) == 0, got %d", peerPID, got)
	}

	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	var logs syncBuffer
	n.d.log = log.New(&logs, "", 0)
	n.register(t, repo)

	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)

	// 1. MCP hello arrives with start_ref, no native_id, root=0.
	lc := &localConn{d: n.d}
	if _, err := lc.helloInteractiveAgy(helloParams{Client: "mcp", Harness: "agy", Cwd: repo, StartRef: r.ID}, peer.Process.Pid); err != nil {
		t.Fatal(err)
	}

	// 2. SessionStart hook arrives with startRef and conversationId, root=0.
	agyHookFrom(t, n, peer.Process.Pid, repo, "conv-no-ancestor", "SessionStart", r.ID)
	a := n.d.adapters["agy"].(*agyAdapter)
	eventually(t, "start claims and registers without agy ancestor", func() bool {
		a.refresh()
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v\nlogs:\n%s", r, logs.String())
		}
		return r.Status == "started"
	})
	if r.NativeID != "conv-no-ancestor" || r.SessionID == "" {
		t.Fatalf("unexpected started session: %+v", r)
	}

	// 3. PreInvocation and Stop hooks update status and keep the session live.
	agyHookFrom(t, n, peer.Process.Pid, repo, "conv-no-ancestor", "PreInvocation", r.ID)
	a.refresh()
	n.d.mu.Lock()
	ls := n.d.sessions[key("agy", "conv-no-ancestor")]
	status := ""
	if ls != nil {
		status = ls.info.Status
	}
	n.d.mu.Unlock()
	if status != "busy" {
		t.Fatalf("after PreInvocation status = %q, want busy\nlogs:\n%s", status, logs.String())
	}

	agyHookFrom(t, n, peer.Process.Pid, repo, "conv-no-ancestor", "Stop", r.ID)
	a.refresh()
	n.d.mu.Lock()
	ls = n.d.sessions[key("agy", "conv-no-ancestor")]
	status = ""
	if ls != nil {
		status = ls.info.Status
	}
	n.d.mu.Unlock()
	if status != "idle" {
		t.Fatalf("after Stop status = %q, want idle\nlogs:\n%s", status, logs.String())
	}

	// 4. A hook with an unknown start_ref and no agy ancestor is still skipped.
	agyHookFrom(t, n, peer.Process.Pid, repo, "conv-bogus", "SessionStart", "start_nonexistent")
	n.d.mu.Lock()
	bogus := n.d.agyEvents["conv-bogus"]
	n.d.mu.Unlock()
	if bogus.Started {
		t.Fatalf("bogus start_ref should have been skipped: %+v", bogus)
	}
}

func TestAgyWorkerHookIsSilent(t *testing.T) {
	var logs syncBuffer
	r := startAgyInHerdrCfg(t, true, func(c *Config) {
		c.Logger = log.New(&logs, "", 0)
	})
	r.n.d.wmu.Lock()
	r.n.d.workers["w_test"] = &worker{
		id: "w_test", harness: "agy", nativeID: "worker-conv",
		pid: r.cmd.Process.Pid, pgid: r.cmd.Process.Pid,
	}
	r.n.d.wmu.Unlock()

	raw, _ := json.Marshal(map[string]any{
		"conversationId": "worker-conv",
		"event":          "PreInvocation",
		"workspacePaths": []string{r.cwd},
	})
	if _, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	r.n.d.wmu.Lock()
	worker := r.n.d.workers["w_test"]
	worker.pid, worker.pgid = 0, 0
	r.n.d.wmu.Unlock()
	if _, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); strings.Contains(got, "agy hook:") {
		t.Fatalf("worker hook logged a routine skip:\n%s", got)
	}
}

func TestAgyHookSilentForRunningSessionWithoutActiveStart(t *testing.T) {
	_, _ = fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	set := shortSet
	set.StartTimeout = scaled(2 * time.Second)
	n := startWorkerNode(t, g, set, func(c *Config) {
		c.HarnessPaths = bins
		c.AgySummaries = fakeAgySummaries(t)
	})
	var logs syncBuffer
	n.d.log = log.New(&logs, "", 0)
	repo := newRepo(t, "shop")
	n.register(t, repo)

	var r protocol.StartedSession
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)
	cmd := fakeInteractiveAgy(t, repo, []string{AgyStartEnv + "=" + r.ID, protocol.SessionEnv + "=" + r.ID})
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-quiet", "SessionStart", r.ID)
	a := n.d.adapters["agy"].(*agyAdapter)
	eventually(t, "the agy start finishes", func() bool {
		a.refresh()
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v\nlogs:\n%s", r, logs.String())
		}
		return r.Status == "started"
	})
	// Wait until the start record is cleaned up so hooks see no open start.
	eventually(t, "the agy start record is forgotten", func() bool {
		found, _, _ := n.d.agyStartState(r.ID)
		return !found
	})
	before := len(logs.String())

	// Normal hooks from the running session with the forgotten start_ref or no start_ref.
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-quiet", "PreInvocation", r.ID)
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-quiet", "Stop", r.ID)
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-quiet", "PreInvocation", "")
	agyHookFrom(t, n, cmd.Process.Pid, repo, "conv-quiet", "Stop", "")

	after := logs.String()[before:]
	if strings.Contains(after, "agy hook:") {
		t.Fatalf("running session hooks without active start logged lines:\n%s", after)
	}
	// Earlier SessionStart against the open start was logged.
	if !strings.Contains(logs.String()[:before], "agy hook: event=SessionStart") {
		t.Fatalf("expected SessionStart log line before start completed:\n%s", logs.String()[:before])
	}
}
