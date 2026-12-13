package daemon

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// What herdr 0.8.0's own CLI prints when the running server speaks another
// protocol (src/cli/protocol_guard.rs).
const (
	olderHerdrServer = `{"id":"cli:pane:list","error":{"code":"protocol_mismatch","message":"client protocol 19 is newer than server protocol 14; restart the Herdr server before using this command."}}`
	newerHerdrServer = `{"id":"cli:pane:list","error":{"code":"protocol_mismatch","message":"client protocol 19 is older than server protocol 22; upgrade the Herdr client before using this command"}}`
)

const remoteCodexThread = "11111111-2222-7333-8444-555555555555"

// remoteCodexEnter is a thread of the shared Codex app server on another
// machine, without a title and renamed by the owner, seen from a machine with
// herdr. The other machine's agent-net herdr server is running, and its CLI
// prints mismatch until a live handoff.
type remoteCodexEnter struct {
	local, remote        *node
	id                   string
	localBin, localLog   string
	remoteBin, remoteLog string
	server               *fakeHerdrServer
}

func startRemoteCodexEnter(t *testing.T, mismatch string) remoteCodexEnter {
	t.Helper()
	sidebarTestEnv(t, ownerHerdrConfig)
	var e remoteCodexEnter
	e.remoteBin, e.remoteLog = fakeOpenHerdr(t)
	e.localBin, e.localLog = fakeOpenHerdr(t)
	e.server = startFakeHerdrServer(t, e.remoteLog)
	if err := os.WriteFile(fakeHerdrOlderFile(e.remoteLog), []byte(mismatch+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := startFakeShared(t)
	f.set(fakeThread{ID: remoteCodexThread, Cwd: t.TempDir(), Status: "idle"})
	bins := fakeBin(t, "codex")
	bins["herdr"] = e.remoteBin
	g := startGateway(t, t.TempDir(), "")
	e.remote = startNode(t, g, nodeOpts{cmdline: "pi", cfg: func(c *Config) {
		c.HarnessPaths, c.CodexHome, c.CodexInterval = bins, f.home, 20*time.Millisecond
	}})
	e.local = startNode(t, g, nodeOpts{cfg: func(c *Config) { c.HarnessPaths = map[string]string{"herdr": e.localBin} }})
	eventually(t, "the thread on the remote machine", func() bool {
		for _, s := range e.remote.d.Sessions() {
			if s.NativeID == remoteCodexThread {
				e.id = s.SessionID
			}
		}
		return e.id != ""
	})
	waitSessionOnGateway(t, e.local, e.id)
	cliClient(t, e.local).mustCall(protocol.OpSessionRename, protocol.SessionRenameRequest{SessionID: e.id, Name: "3d assets"})
	eventually(t, "the new name", func() bool {
		a, err := e.remote.d.agentView(context.Background(), e.id)
		return err == nil && a.Profile.Name == "3d assets"
	})
	return e
}

func (e remoteCodexEnter) enter(t *testing.T) protocol.EnterPlan {
	t.Helper()
	p := enterOfHerdr(t, e.local, e.id, fakeHerdrSocket(e.localLog))
	raw, _ := json.Marshal(p)
	t.Logf("plan on the asking machine: %s", raw)
	return p
}

// The other machine upgraded herdr and agent-net's server there still runs the
// old one. Its panes move to a server of the new herdr, and the owner lands in
// the thread's pane.
func TestEnterRemoteCodexThreadMovesAnOlderHerdrServer(t *testing.T) {
	e := startRemoteCodexEnter(t, olderHerdrServer)
	p := e.enter(t)
	if want := []string{e.localBin, "--remote", remoteTarget(e.remote.cfg.Hostname), "--session", "agent-net"}; !reflect.DeepEqual(p.Argv, want) || !strings.Contains(p.Note, "pane w1:p1") {
		t.Fatalf("plan %+v, want argv %v", p, want)
	}
	requireHerdrOpened(t, e.remoteLog, "3d assets", "resume --remote unix:// --dangerously-bypass-approvals-and-sandbox "+remoteCodexThread)
	if !slices.Contains(e.server.requests(), "server.live_handoff") {
		t.Fatalf("herdr requests %v", e.server.requests())
	}
	requireNoHerdrCalls(t, e.localLog)
}

// When the other machine cannot host the thread, the note starts with the
// session and herdr's reason: the status line cuts the rest.
func TestEnterRemoteCodexThreadSaysWhyHerdrFailed(t *testing.T) {
	for name, tc := range map[string]struct {
		mismatch string
		attached bool
		why      string
	}{
		"newer server":    {newerHerdrServer, false, "client protocol 19 is older than server protocol 22"},
		"open herdr view": {olderHerdrServer, true, "close its herdr windows, then press Enter"},
	} {
		t.Run(name, func(t *testing.T) {
			e := startRemoteCodexEnter(t, tc.mismatch)
			e.server.set(func(f *fakeHerdrServer) { f.attached = tc.attached })
			p := e.enter(t)
			want := "3d assets on " + e.remote.cfg.Hostname + ": herdr failed: " + tc.why
			if len(p.Argv) != 0 || !strings.HasPrefix(p.Note, want) || strings.Contains(p.Note, "ctrl+]") {
				t.Fatalf("plan %+v, want a note starting %q", p, want)
			}
			// A handoff would end the open window, or move a newer server back.
			if slices.Contains(e.server.requests(), "server.live_handoff") {
				t.Fatalf("herdr requests %v", e.server.requests())
			}
		})
	}
}
