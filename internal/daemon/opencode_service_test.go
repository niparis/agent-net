package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/niparis/agent-net/internal/protocol"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenCodeStaleServiceRestartsOnce(t *testing.T) {
	for _, reason := range []string{"installed binary differs", "plugin changed"} {
		t.Run(reason, func(t *testing.T) {
			d := &Daemon{}
			restarts := 0
			ops := openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
				return openCodeServiceState{identity: "old", name: "OpenCode service pid 401", stale: reason}, nil
			}, restart: func(context.Context) error { restarts++; return nil }}
			for i := 0; i < 2; i++ {
				if err := d.maintainOpenCodeService(context.Background(), ops); i == 0 && err != nil {
					t.Fatal(err)
				}
			}
			if restarts != 1 {
				t.Fatalf("restarts=%d", restarts)
			}
		})
	}
}

func TestOpenCodeStaleBusyServiceWaitsForIdle(t *testing.T) {
	d := &Daemon{}
	var holds = []string{"session ses_a"}
	restarts := 0
	ops := openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
		return openCodeServiceState{identity: "old", name: "OpenCode service pid 401", stale: "plugin changed", holds: holds}, nil
	}, restart: func(context.Context) error { restarts++; return nil }}
	err := d.maintainOpenCodeService(context.Background(), ops)
	if err == nil || !strings.Contains(err.Error(), "OpenCode service pid 401") || !strings.Contains(err.Error(), "plugin changed") || !strings.Contains(err.Error(), "session ses_a") {
		t.Fatalf("busy error: %v", err)
	}
	if restarts != 0 {
		t.Fatal("restarted busy service")
	}
	holds = nil
	if err := d.maintainOpenCodeService(context.Background(), ops); err != nil {
		t.Fatal(err)
	}
	if restarts != 1 {
		t.Fatalf("restarts=%d", restarts)
	}
}

func TestOpenCodeFreshServiceLeftAlone(t *testing.T) {
	d := &Daemon{}
	ops := openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
		return openCodeServiceState{identity: "fresh", name: "OpenCode service pid 401"}, nil
	}, restart: func(context.Context) error { t.Fatal("restarted fresh service"); return nil }}
	if err := d.maintainOpenCodeService(context.Background(), ops); err != nil {
		t.Fatal(err)
	}
}

// A worker start that lands during the periodic service refresh waits for it
// instead of failing with "refresh is in progress". The refresh is maintenance
// of the owner's shared service; the worker runs its own private server.
func TestOpenCodeWorkerStartWaitsForServiceRefresh(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	waited := make(chan struct{})
	var inOnce, waitOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	ops := &openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
		inOnce.Do(func() { close(entered) })
		<-release
		return openCodeServiceState{identity: "svc", name: "OpenCode service pid 401"}, nil
	}, restart: func(context.Context) error { t.Error("restarted a fresh service"); return nil }}
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testOpenCodeServiceOps = ops
		c.testOpenCodeRefreshWait = func() { waitOnce.Do(func() { close(waited) }) }
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	t.Cleanup(unblock)

	select {
	case <-entered:
	case <-time.After(scaled(2 * time.Second)):
		t.Fatal("the periodic service refresh did not start")
	}
	type outcome struct {
		res protocol.WorkerStartResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := w.start(protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
			Task: "FAKE:wait-handback", Isolation: protocol.IsolationNone})
		done <- outcome{res, err}
	}()
	select {
	case <-waited:
	case o := <-done:
		t.Fatalf("worker start answered during the service refresh instead of waiting: err=%v res=%+v", o.err, o.res)
	case <-time.After(scaled(2 * time.Second)):
		t.Fatal("worker start did not reach the service refresh")
	}
	unblock()
	select {
	case o := <-done:
		if o.err != nil {
			t.Fatalf("worker_start during the service refresh: %v", o.err)
		}
		if o.res.SessionID == "" {
			t.Fatalf("no session in %+v", o.res)
		}
	case <-time.After(scaled(10 * time.Second)):
		t.Fatal("worker start did not finish after the refresh")
	}
}

func TestOpenCodeWorkerNamesStaleBusyService(t *testing.T) {
	d := &Daemon{}
	d.openCodeServiceTestOps = &openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
		return openCodeServiceState{identity: "old", name: "OpenCode service pid 401", stale: "plugin changed", holds: []string{"session ses_a"}}, nil
	}, restart: func(context.Context) error { t.Fatal("restarted busy service"); return nil }}
	err := (opencodeLauncher{}).start(context.Background(), d, &worker{})
	if err == nil || !strings.Contains(err.Error(), "OpenCode service pid 401") || !strings.Contains(err.Error(), "plugin changed") {
		t.Fatalf("start error: %v", err)
	}
	t.Logf("action: start worker; visible error: %v", err)
}

// serviceFixture describes the fake shared OpenCode service one test inspects.
type serviceFixture struct {
	version   string // what the service reports at /api/info
	pluginNew bool   // the plugin file is newer than the service process
	exeGone   bool   // the service's executable no longer exists
	silent    bool   // the service answers no read
	active    string // body of /api/session/active; empty means no turn runs
}

func newServiceInspectionFixture(t *testing.T, version string, pluginNew bool) *Daemon {
	t.Helper()
	return newServiceFixture(t, serviceFixture{version: version, pluginNew: pluginNew})
}

func newServiceFixture(t *testing.T, f serviceFixture) *Daemon {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	state := filepath.Join(root, "state")
	config := filepath.Join(root, "config")
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", config)
	bin := filepath.Join(root, "opencode")
	if err := os.WriteFile(bin, []byte("fake binary"), 0700); err != nil {
		t.Fatal(err)
	}
	plugin := filepath.Join(config, "opencode", "plugins", "agent-net.ts")
	if err := os.MkdirAll(filepath.Dir(plugin), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plugin, []byte("fake plugin"), 0600); err != nil {
		t.Fatal(err)
	}
	started := time.Unix(1800000000, 0)
	modified := started.Add(-time.Hour)
	if f.pluginNew {
		modified = started.Add(time.Hour)
	}
	if err := os.Chtimes(plugin, modified, modified); err != nil {
		t.Fatal(err)
	}
	active := f.active
	if active == "" {
		active = `{"data":{}}`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.silent {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		switch {
		case r.URL.Path == "/openapi.json":
			fmt.Fprint(w, fullOpenAPISpec(f.version))
		case r.URL.Path == "/api/info":
			fmt.Fprintf(w, `{"version":%q}`, f.version)
		case r.URL.Path == "/api/session/active":
			fmt.Fprint(w, active)
		case strings.HasPrefix(r.URL.Path, "/api/session/"):
			fmt.Fprintf(w, `{"data":{"id":%q}}`, strings.TrimPrefix(r.URL.Path, "/api/session/"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	writeOwnerOpenCodeService(t, state, server.URL)
	running := bin
	if f.exeGone {
		running = filepath.Join(root, "gone", "opencode")
	}
	oldTable, oldArgs := processTable, processArgs
	processTable = func() (map[int]procView, error) {
		return map[int]procView{401: {PID: 401, UID: os.Getuid(), EUID: os.Getuid(), Token: "run", Started: started, Command: running + " serve --service"}}, nil
	}
	processArgs = func(int) []string { return []string{running, "serve", "--service"} }
	oldEnv := setProcessEnviron(func(int) []string { return []string{"HOME=" + root, "XDG_STATE_HOME=" + state} })
	t.Cleanup(func() { processTable, processArgs = oldTable, oldArgs; setProcessEnviron(oldEnv) })
	return &Daemon{cfg: Config{HomeDir: root, HarnessPaths: map[string]string{"opencode": bin}}, installed: []protocol.HarnessInfo{{Name: "opencode", Version: "2.5.1"}}}
}

// attachOpenCodeClient adds a terminal client that talks to the fixture's
// service, as `opencode --server <url>` does.
func attachOpenCodeClient(t *testing.T, d *Daemon, pid int, host string) {
	t.Helper()
	service, err := d.ownerOpenCodeService()
	if err != nil {
		t.Fatal(err)
	}
	clientBase := strings.Replace(service.URL, "127.0.0.1", host, 1)
	oldTable, oldArgs := processTable, processArgs
	processTable = func() (map[int]procView, error) {
		table, err := oldTable()
		table[pid] = procView{PID: pid, UID: os.Getuid(), EUID: os.Getuid(), Command: "opencode --server " + clientBase}
		return table, err
	}
	processArgs = func(p int) []string {
		if p == pid {
			return []string{"opencode", "--server", clientBase}
		}
		return oldArgs(p)
	}
	t.Cleanup(func() { processTable, processArgs = oldTable, oldArgs })
}

func TestOpenCodeServiceDetectsInstalledVersionChange(t *testing.T) {
	d := newServiceInspectionFixture(t, "2.4.1", false)
	state, err := d.inspectOpenCodeService(context.Background())
	if err != nil || state.stale != "installed binary version differs" || state.busy() {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestOpenCodeServiceDetectsPluginRewrite(t *testing.T) {
	d := newServiceInspectionFixture(t, "2.5.1", true)
	state, err := d.inspectOpenCodeService(context.Background())
	if err != nil || state.stale != "plugin changed after the service started" || state.busy() {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestOpenCodeServiceProtectsLiveOwnerSession(t *testing.T) {
	d := newServiceInspectionFixture(t, "2.5.1", true)
	d.sessions = map[string]*localSession{"owner": {info: protocol.SessionInfo{Harness: "opencode", Status: "idle"}}}
	state, err := d.inspectOpenCodeService(context.Background())
	if err != nil || state.stale == "" || !state.busy() {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestOpenCodeServiceProtectsAttachedClient(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "[::1]"} {
		t.Run(host, func(t *testing.T) {
			d := newServiceInspectionFixture(t, "2.5.1", true)
			attachOpenCodeClient(t, d, 402, host)
			state, err := d.inspectOpenCodeService(context.Background())
			if err != nil || state.stale == "" || !state.busy() {
				t.Fatalf("state=%+v err=%v", state, err)
			}
		})
	}
}

func TestOpenCodeServiceProtectsRunningWorker(t *testing.T) {
	d := newServiceInspectionFixture(t, "2.5.1", true)
	d.workers = map[string]*worker{"w_test": {harness: "opencode", pid: 402}}
	state, err := d.inspectOpenCodeService(context.Background())
	if err != nil || state.stale == "" || !state.busy() {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

// A stale service that an owner session holds must not stop the presence
// reconcile of that very session: the session is how the service stays busy.
func TestOpenCodeReconcileRunsWhileServiceStaleAndBusy(t *testing.T) {
	d := newServiceFixture(t, serviceFixture{version: "2.5.1", pluginNew: true})
	ls := &localSession{info: protocol.SessionInfo{Harness: "opencode", NativeID: "ses_owner", Status: "busy"}}
	d.sessions = map[string]*localSession{key("opencode", "ses_owner"): ls}
	d.reconcileSharedOpenCode(context.Background())
	d.mu.Lock()
	status := ls.info.Status
	d.mu.Unlock()
	if status != "idle" {
		t.Fatalf("owner session status = %q after a reconcile pass with a stale, busy service; want idle", status)
	}
}

func TestOpenCodeStaleServiceLogNamesTheBusyCheck(t *testing.T) {
	for _, tc := range []struct {
		name     string
		active   string
		setup    func(*testing.T, *Daemon)
		wantBusy string
	}{
		{"session", "", func(_ *testing.T, d *Daemon) {
			d.sessions = map[string]*localSession{"owner": {info: protocol.SessionInfo{Harness: "opencode", NativeID: "ses_owner", Status: "idle"}}}
		}, `busy="session ses_owner"`},
		{"worker", "", func(_ *testing.T, d *Daemon) {
			d.workers = map[string]*worker{"w_test": {id: "w_test", harness: "opencode", pid: 402}}
		}, `busy="worker w_test"`},
		{"client", "", func(t *testing.T, d *Daemon) { attachOpenCodeClient(t, d, 402, "127.0.0.1") }, `busy="client pid 402"`},
		{"turn", `{"data":{"ses_turn":{"type":"running"}}}`, func(*testing.T, *Daemon) {}, `busy="running turn ses_turn"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newServiceFixture(t, serviceFixture{version: "2.5.1", pluginNew: true, active: tc.active})
			logs := &logBuf{}
			d.log = log.New(logs, "", 0)
			tc.setup(t, d)
			ops := openCodeServiceOps{inspect: d.inspectOpenCodeService, restart: func(context.Context) error { t.Fatal("restarted a service that is in use"); return nil }}
			for i := 0; i < 3; i++ {
				if err := d.maintainOpenCodeService(context.Background(), ops); err == nil {
					t.Fatal("a stale, busy service reported no error")
				}
			}
			got := logs.String()
			if n := strings.Count(got, "opencode.service.stale"); n != 1 {
				t.Fatalf("%d stale lines, want 1:\n%s", n, got)
			}
			for _, want := range []string{`reason="plugin changed after the service started"`, `service="OpenCode service pid 401`, tc.wantBusy} {
				if !strings.Contains(got, want) {
					t.Fatalf("stale line lacks %s:\n%s", want, got)
				}
			}
			t.Logf("log: %s", strings.TrimSpace(got))
		})
	}
}

func TestOpenCodeStaleServiceLogsAgainWhenReasonOrIdentityChanges(t *testing.T) {
	d := &Daemon{}
	logs := &logBuf{}
	d.log = log.New(logs, "", 0)
	state := openCodeServiceState{identity: "a", name: "OpenCode service pid 401", stale: "plugin changed", holds: []string{"session ses_a"}}
	ops := openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) { return state, nil },
		restart: func(context.Context) error { t.Fatal("restarted busy service"); return nil }}
	pass := func(wantLines int) {
		t.Helper()
		_ = d.maintainOpenCodeService(context.Background(), ops)
		_ = d.maintainOpenCodeService(context.Background(), ops)
		if n := strings.Count(logs.String(), "opencode.service.stale"); n != wantLines {
			t.Fatalf("%d stale lines, want %d:\n%s", n, wantLines, logs.String())
		}
	}
	pass(1)
	state.stale = "installed binary version differs"
	pass(2)
	state.identity = "b"
	pass(3)
}

func TestOpenCodeStaleBusyServiceIsLeftOutOfReportedHarnesses(t *testing.T) {
	var published [][]string
	d := &Daemon{installed: []protocol.HarnessInfo{{Name: "claude", Path: "/x/claude"}, {Name: "opencode", Path: "/x/opencode", Version: "2.5.1"}},
		cfg: Config{testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ == "node.harnesses" {
				var names []string
				for _, h := range params.(protocol.NodeHarnesses).Harnesses {
					names = append(names, h.Name)
				}
				published = append(published, names)
			}
			return nil, true, nil
		}}}
	holds := []string{"session ses_owner"}
	restarts := 0
	ops := openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
		return openCodeServiceState{identity: "old", name: "OpenCode service pid 401", stale: "plugin changed", holds: holds}, nil
	}, restart: func(context.Context) error { restarts++; return nil }}
	names := func(list []protocol.HarnessInfo) string {
		var out []string
		for _, h := range list {
			out = append(out, h.Name)
		}
		return strings.Join(out, ",")
	}

	if err := d.maintainOpenCodeService(context.Background(), ops); err == nil {
		t.Fatal("a stale, busy service reported no error")
	}
	if reported, _ := d.reportedInventory(); names(reported) != "claude" {
		t.Fatalf("reported harnesses with a stale, busy service = %q, want claude only", names(reported))
	}
	if kept, _ := d.inventory(); names(kept) != "claude,opencode" {
		t.Fatalf("the daemon's own inventory lost opencode: %q", names(kept))
	}
	if len(published) != 1 || strings.Join(published[0], ",") != "claude" {
		t.Fatalf("published %v, want one report without opencode", published)
	}
	// The same state, seen again, tells the gateway nothing new.
	_ = d.maintainOpenCodeService(context.Background(), ops)
	if len(published) != 1 {
		t.Fatalf("published %v after an unchanged pass, want one report", published)
	}

	holds = nil
	if err := d.maintainOpenCodeService(context.Background(), ops); err != nil {
		t.Fatal(err)
	}
	if restarts != 1 {
		t.Fatalf("restarts=%d", restarts)
	}
	if reported, _ := d.reportedInventory(); names(reported) != "claude,opencode" {
		t.Fatalf("reported harnesses after the restart = %q, want opencode back", names(reported))
	}
	if len(published) != 2 || strings.Join(published[1], ",") != "claude,opencode" {
		t.Fatalf("published %v, want a second report with opencode back", published)
	}
}

// An old server whose executable is gone may answer nothing. With no session,
// worker or client using it, that silence alone must not keep it running.
func TestOpenCodeStaleServiceThatAnswersNothingRestartsWhenUnused(t *testing.T) {
	d := newServiceFixture(t, serviceFixture{version: "2.4.1", exeGone: true, silent: true})
	logs := &logBuf{}
	d.log = log.New(logs, "", 0)
	restarts := 0
	ops := openCodeServiceOps{inspect: d.inspectOpenCodeService, restart: func(context.Context) error { restarts++; return nil }}
	if err := d.maintainOpenCodeService(context.Background(), ops); err != nil {
		t.Fatal(err)
	}
	if restarts != 1 {
		t.Fatalf("restarts=%d, want 1", restarts)
	}
	if !strings.Contains(logs.String(), `reason="running executable is gone"`) {
		t.Fatalf("restart log lacks the reason:\n%s", logs.String())
	}
}

func TestOpenCodeStaleServiceThatAnswersNothingStaysWhileInUse(t *testing.T) {
	for name, setup := range map[string]func(*testing.T, *Daemon){
		"session": func(_ *testing.T, d *Daemon) {
			d.sessions = map[string]*localSession{"owner": {info: protocol.SessionInfo{Harness: "opencode", NativeID: "ses_owner", Status: "idle"}}}
		},
		"worker": func(_ *testing.T, d *Daemon) {
			d.workers = map[string]*worker{"w_test": {id: "w_test", harness: "opencode", pid: 402}}
		},
		"client": func(t *testing.T, d *Daemon) { attachOpenCodeClient(t, d, 402, "127.0.0.1") },
	} {
		t.Run(name, func(t *testing.T) {
			d := newServiceFixture(t, serviceFixture{version: "2.4.1", exeGone: true, silent: true})
			setup(t, d)
			ops := openCodeServiceOps{inspect: d.inspectOpenCodeService, restart: func(context.Context) error { t.Fatal("restarted a service that is in use"); return nil }}
			if err := d.maintainOpenCodeService(context.Background(), ops); err == nil || !strings.Contains(err.Error(), "still in use") {
				t.Fatalf("error = %v, want a stale, in use error", err)
			}
		})
	}
}

// The real CLI prints "opencode v2.6.7" and the service reports "2.6.7". The
// same release in two spellings must not make a fresh service look stale.
func TestOpenCodeServiceVersionSpellings(t *testing.T) {
	for _, tc := range []struct {
		installed, running string
		stale              bool
	}{
		{"opencode v2.5.1", "2.5.1", false},
		{"v2.5.1", "2.5.1", false},
		{"2.5.1", "v2.5.1", false},
		{"opencode v2.5.1", "2.5.1+build.7", false},
		{"  opencode v2.5.1 \n", "2.5.1", false},
		{"opencode v2.5.1-beta.1", "2.5.1", false},
		{"2.5.1", "2.5.1", false},
		{"opencode v2.5.1", "2.4.1", true},
		{"opencode v2.5.1", "2.5.2", true},
		{"opencode v2.5.1", "local", false},
	} {
		t.Run(tc.installed+" vs "+tc.running, func(t *testing.T) {
			d := newServiceFixture(t, serviceFixture{version: tc.running})
			d.installed[0].Version = tc.installed
			state, err := d.inspectOpenCodeService(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := state.stale != ""; got != tc.stale {
				t.Fatalf("stale=%q, want stale=%v", state.stale, tc.stale)
			}
		})
	}
}

// The picker reads the gateway's copy of the machine's harnesses, so the proof
// that a stale, busy service takes opencode out of the picker's reach is that
// the gateway stops listing it, and lists it again after the service is fresh.
// The service check runs on its own timer and owns the withhold, so the test
// feeds that check a service it can make stale and fresh. Setting the withhold
// by hand lost to the next pass, which found no service and reported opencode.
func TestWithheldOpenCodeLeavesTheGatewayInventoryAndComesBack(t *testing.T) {
	var stale atomic.Bool
	ops := &openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
		s := openCodeServiceState{identity: "svc", name: "OpenCode service pid 401"}
		if stale.Load() {
			s.stale, s.holds = "plugin changed", []string{"session ses_a"}
		}
		return s, nil
	}, restart: func(context.Context) error { t.Error("restarted a service that is in use"); return nil }}
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, func(c *Config) { c.testOpenCodeServiceOps = ops })
	listed := func() string {
		raw, err := w.cli.callWithin(scaled(2*time.Second), "nodes", nil)
		if err != nil {
			return "?"
		}
		var ni protocol.NodesInfo
		json.Unmarshal(raw, &ni)
		for _, v := range ni.Nodes {
			if v.NodeID == w.d.NodeID() {
				var names []string
				for _, h := range v.Harnesses {
					names = append(names, h.Name)
				}
				return strings.Join(names, ",")
			}
		}
		return "?"
	}
	eventually(t, "the gateway lists opencode", func() bool { return strings.Contains(listed(), "opencode") })
	stale.Store(true)
	if err := w.d.refreshOpenCodeService(context.Background()); err == nil || !strings.Contains(err.Error(), "still in use") {
		t.Fatalf("refresh of a stale, busy service: %v", err)
	}
	eventually(t, "the gateway drops opencode", func() bool {
		l := listed()
		return l != "?" && !strings.Contains(l, "opencode") && strings.Contains(l, "claude")
	})
	stale.Store(false)
	if err := w.d.refreshOpenCodeService(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the gateway lists opencode again", func() bool { return strings.Contains(listed(), "opencode") })
}

// Two reports can be in flight at once: one that took its snapshot before the
// withhold, and the withhold's own. If the old one reaches the gateway last,
// the gateway lists opencode until the next change. The last report the
// gateway hears must be the current one, whatever order the calls land in.
func TestStaleHarnessReportDoesNotOverwriteTheWithheldOne(t *testing.T) {
	var mu sync.Mutex
	var heard []string
	first, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	d := &Daemon{installed: []protocol.HarnessInfo{{Name: "claude", Path: "/x/claude"}, {Name: "opencode", Path: "/x/opencode"}}}
	d.cfg.testGatewayCall = func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
		if typ != "node.harnesses" {
			return nil, false, nil
		}
		var names []string
		for _, h := range params.(protocol.NodeHarnesses).Harnesses {
			names = append(names, h.Name)
		}
		// The first report took its snapshot before the withhold. It is held
		// here, after the snapshot, until the withhold's report has gone out.
		held := false
		once.Do(func() { held = true })
		if held {
			close(first)
			<-release
		}
		mu.Lock()
		heard = append(heard, strings.Join(names, ","))
		mu.Unlock()
		return nil, true, nil
	}
	done := make(chan struct{})
	go func() { d.publishHarnesses(context.Background()); close(done) }()
	<-first
	d.withholdOpenCode(context.Background(), true, "test")
	close(release)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(heard) < 2 || heard[len(heard)-1] != "claude" {
		t.Fatalf("the gateway heard %q, want the last report to leave opencode out", heard)
	}
}

// Each restart gives the service a new pid, so a stale reason that a restart
// does not clear is stopped by the reason and the clock, not by the pid. This
// is the loop M2Max showed: one restart every 15 seconds, for hours.
func TestOpenCodeStaleReasonThatSurvivesARestartRestartsOncePerHour(t *testing.T) {
	d := &Daemon{installed: []protocol.HarnessInfo{{Name: "claude", Path: "/x/claude"}, {Name: "opencode", Path: "/x/opencode"}}}
	logs := &logBuf{}
	d.log = log.New(logs, "", 0)
	pid, restarts := 400, 0
	reason := "installed binary version differs"
	ops := openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
		return openCodeServiceState{identity: fmt.Sprintf("pid %d", pid), name: fmt.Sprintf("OpenCode service pid %d", pid), stale: reason}, nil
	}, restart: func(context.Context) error { restarts++; pid++; return nil }}
	pass := func() error { return d.maintainOpenCodeService(context.Background(), ops) }
	reported := func() string {
		list, _ := d.reportedInventory()
		var names []string
		for _, h := range list {
			names = append(names, h.Name)
		}
		return strings.Join(names, ",")
	}

	if err := pass(); err != nil || restarts != 1 {
		t.Fatalf("first pass: err=%v restarts=%d", err, restarts)
	}
	// The replacement has a new pid and the same reason.
	for i := 0; i < 3; i++ {
		if err := pass(); err == nil || !strings.Contains(err.Error(), "not restarting it again") {
			t.Fatalf("pass %d: err=%v, want a refusal to restart again", i+2, err)
		}
	}
	if restarts != 1 {
		t.Fatalf("restarts=%d, want 1 within the hour", restarts)
	}
	if n := strings.Count(logs.String(), "opencode.service.restart_skipped"); n != 1 {
		t.Fatalf("%d skip lines, want 1:\n%s", n, logs.String())
	}
	if got := reported(); got != "claude" {
		t.Fatalf("reported %q while the service is stale and will not restart, want claude only", got)
	}

	// Another reason is a new cause, so it restarts at once.
	reason = "plugin changed after the service started"
	if err := pass(); err != nil || restarts != 2 {
		t.Fatalf("other reason: err=%v restarts=%d", err, restarts)
	}
	if got := reported(); got != "claude,opencode" {
		t.Fatalf("reported %q after a restart, want opencode back", got)
	}

	// An hour after the first restart for the first reason, it may restart again.
	reason = "installed binary version differs"
	d.openCodeServiceRestartedAt[reason] = time.Now().Add(-openCodeRestartCooldown - time.Minute)
	if err := pass(); err != nil || restarts != 3 {
		t.Fatalf("after the hour: err=%v restarts=%d", err, restarts)
	}
}
