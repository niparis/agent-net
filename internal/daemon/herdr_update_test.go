package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/harnesses"
	"github.com/niparis/agent-net/internal/protocol"
)

// putHerdr puts a fake herdr of version at bin, the way the installer replaces
// the binary. It hands every other command to the fake at next. agent-net's
// server is of version server: herdr refuses a client with an older protocol,
// and patch releases share one.
func putHerdr(bin, version, server, socket, next string) error {
	script := `#!/bin/sh
case "$1 $2" in
  "--version ") echo "herdr ` + version + `"; exit 0 ;;
  "session list") printf '{"sessions":[{"name":"agent-net","running":true,"socket_path":"%s"}]}\n' ` + shellQuote(socket) + `; exit 0 ;;
`
	protocol := func(v string) string { return v[:strings.LastIndex(v, ".")] }
	if herdrOlder(protocol(version)+".0", protocol(server)+".0") {
		script += `  "pane list") echo '{"id":"cli:pane:list","error":{"code":"protocol_mismatch","message":"client protocol 19 is older than server protocol 22; upgrade the Herdr client before using this command"}}' >&2; exit 1 ;;
`
	}
	script += `esac
exec ` + shellQuote(next) + ` "$@"
`
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(bin+".new", []byte(script), 0o755); err != nil {
		return err
	}
	return os.Rename(bin+".new", bin)
}

func mustPutHerdr(t *testing.T, bin, version, server, socket, next string) {
	t.Helper()
	if err := putHerdr(bin, version, server, socket, next); err != nil {
		t.Fatal(err)
	}
}

// fakeHerdrInstaller stands in for herdr.dev/install.sh: it runs install, and
// counts how often it was asked to.
type fakeHerdrInstaller struct {
	runs    atomic.Int32
	install func() error
}

func (f *fakeHerdrInstaller) run(context.Context) error {
	f.runs.Add(1)
	return f.install()
}

// herdrPair is the owner's case: a machine that holds a session in a pane of
// agent-net's herdr server, and the machine that enters it.
type herdrPair struct {
	host, asker                 *node
	id, askerBrew, askerLocal   string
	hostInstaller, askInstaller *fakeHerdrInstaller
}

// newHerdrPair runs agent-net's server on the host at serverVersion. The
// host's herdr is hostVersion. The asker has one from a package manager at
// askerVersion, and its installer adds version latest to ~/.local/bin.
func newHerdrPair(t *testing.T, serverVersion, hostVersion, askerVersion, latest string) *herdrPair {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	p := &herdrPair{}

	// The host: agent-net's server, with a session in one of its panes.
	_, log := fakeOpenHerdr(t)
	server := startFakeHerdrServer(t, log)
	server.version = serverVersion
	socket := fakeOwnHerdrSocket(log)
	pane := newFakeHerdr(t)
	pane.sock = socket
	pane.panes(t, herdrAgentPane("w1:pB", "term_b"))
	hostBin := filepath.Join(t.TempDir(), "herdr")
	hostNext := pane.bin
	mustPutHerdr(t, hostBin, hostVersion, serverVersion, socket, hostNext)
	pane.bin = hostBin
	// The pane still names the herdr its server started with, long replaced.
	staleBin := filepath.Join(t.TempDir(), "herdr")
	mustPutHerdr(t, staleBin, "0.1.0", serverVersion, socket, hostNext)
	// The test process stands for the session in the pane. Its herdr variables
	// are given here because a sandbox hides another process's environment.
	pid := os.Getpid()
	pane.holds(t, "w1:pB", pid)
	orig := swapProcessEnviron(func(prev func(int) []string) func(int) []string {
		return func(of int) []string {
			env := prev(of)
			if of == pid {
				env = append(env, "HERDR_ENV=1", "HERDR_PANE_ID=w1:pB", "HERDR_SOCKET_PATH="+socket, "HERDR_BIN_PATH="+staleBin)
			}
			return env
		}
	})
	t.Cleanup(func() { setProcessEnviron(orig) })
	p.hostInstaller = &fakeHerdrInstaller{install: func() error { return putHerdr(hostBin, latest, serverVersion, socket, hostNext) }}
	ea := &enterAdapter{fakeAdapter: &fakeAdapter{harness: "pi"}}
	p.host = startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.Adapters = []Adapter{ea}
		c.HarnessPaths = nil
		c.HarnessSearch = &harnesses.Options{Home: t.TempDir(), PATH: filepath.Dir(hostBin), Dirs: []string{}, LoginShellPATH: func(context.Context) string { return "" }}
		c.InstallHerdr = p.hostInstaller.run
	}})
	ea.setSessions(protocol.SessionInfo{Harness: "pi", NativeID: "i1", PID: pid, Cwd: "/nope", Name: "inter", Status: "idle", Mode: protocol.ModeForeground})
	eventually(t, "remote session id", func() bool {
		if s := p.host.d.Sessions(); len(s) == 1 {
			p.id = s[0].SessionID
		}
		return p.id != ""
	})

	// The asker.
	next, _ := fakeOpenHerdr(t)
	home, brew := t.TempDir(), t.TempDir()
	p.askerBrew, p.askerLocal = filepath.Join(brew, "herdr"), filepath.Join(home, ".local", "bin", "herdr")
	mustPutHerdr(t, p.askerBrew, askerVersion, askerVersion, "/nonexistent", next)
	p.askInstaller = &fakeHerdrInstaller{install: func() error {
		return putHerdr(p.askerLocal, latest, latest, "/nonexistent", next)
	}}
	p.asker = startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.HarnessSearch = &harnesses.Options{Home: home, PATH: brew, Dirs: []string{}, LoginShellPATH: func(context.Context) string { return "" }}
		c.InstallHerdr = p.askInstaller.run
	}})
	waitSessionOnGateway(t, p.asker, p.id)
	return p
}

func (p *herdrPair) enter(t *testing.T) protocol.EnterPlan {
	t.Helper()
	return enterOf(t, p.asker, p.id, "")
}

// requireRemoteAttach checks that plan opens the host's agent-net server with
// herdr's remote client at bin, and never with ssh.
func (p *herdrPair) requireRemoteAttach(t *testing.T, plan protocol.EnterPlan, bin string) {
	t.Helper()
	want := []string{bin, "--remote", remoteTarget(p.host.d.cfg.Hostname), "--session", "agent-net"}
	if !reflect.DeepEqual(plan.Argv, want) {
		t.Fatalf("argv %v, want %v (plan %+v)", plan.Argv, want, plan)
	}
}

// The owner's case: the host's herdr was put back to the asker's old version
// while its server stayed new. Both get the newest herdr and Enter works. The
// asker then runs the installer's copy, not the package manager's older one.
func TestEnterRemoteUpdatesOldHerdrOnBothMachines(t *testing.T) {
	p := newHerdrPair(t, "0.9.5", "0.8.0", "0.8.0", "0.9.5")
	p.requireRemoteAttach(t, p.enter(t), p.askerLocal)
	if host, asker := p.hostInstaller.runs.Load(), p.askInstaller.runs.Load(); host != 1 || asker != 1 {
		t.Fatalf("installer runs: host %d, asker %d, want 1 and 1", host, asker)
	}
}

// An asker with the newer herdr makes the host update before it answers, so
// herdr --remote finds the same version there.
func TestEnterRemoteUpdatesAnOlderHerdrOnTheOtherMachine(t *testing.T) {
	p := newHerdrPair(t, "0.9.4", "0.9.4", "0.9.5", "0.9.5")
	p.requireRemoteAttach(t, p.enter(t), p.askerBrew)
	if host, asker := p.hostInstaller.runs.Load(), p.askInstaller.runs.Load(); host != 1 || asker != 0 {
		t.Fatalf("installer runs: host %d, asker %d, want 1 and 0", host, asker)
	}
}

func TestEnterWithCurrentHerdrInstallsNothing(t *testing.T) {
	p := newHerdrPair(t, "0.9.5", "0.9.5", "0.9.5", "0.9.6")
	p.requireRemoteAttach(t, p.enter(t), p.askerBrew)
	if host, asker := p.hostInstaller.runs.Load(), p.askInstaller.runs.Load(); host != 0 || asker != 0 {
		t.Fatalf("installer runs: host %d, asker %d, want none", host, asker)
	}
}

// herdr --remote would put the asker's older herdr over the newer one, so an
// asker that cannot update opens nothing.
func TestEnterRemoteNeverOpensANewerHerdrWithAnOlderClient(t *testing.T) {
	p := newHerdrPair(t, "0.9.5", "0.9.5", "0.8.0", "0.9.5")
	p.askInstaller.install = func() error { return os.ErrPermission }
	plan := p.enter(t)
	if len(plan.Argv) != 0 || !strings.Contains(plan.Note, "0.8.0") || !strings.Contains(plan.Note, "0.9.5") {
		t.Fatalf("plan %+v", plan)
	}
}

// A daemon that finds agent-net's server newer than its herdr updates at
// start, before anyone presses Enter.
func TestStartUpdatesHerdrOlderThanItsServer(t *testing.T) {
	next, log := fakeOpenHerdr(t)
	server := startFakeHerdrServer(t, log)
	server.version = "0.9.5"
	bin := filepath.Join(t.TempDir(), "herdr")
	socket := fakeOwnHerdrSocket(log)
	mustPutHerdr(t, bin, "0.8.0", "0.9.5", socket, next)
	installer := &fakeHerdrInstaller{install: func() error { return putHerdr(bin, "0.9.5", "0.9.5", socket, next) }}
	g := startGateway(t, t.TempDir(), "")
	startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.HarnessSearch = &harnesses.Options{Home: t.TempDir(), PATH: filepath.Dir(bin), Dirs: []string{}, LoginShellPATH: func(context.Context) string { return "" }}
		c.InstallHerdr = installer.run
	}})
	eventually(t, "the installer run", func() bool { return installer.runs.Load() == 1 })
}

// An install can leave agent-net's own server the older side. The daemon asks
// for the server then, which moves it into the new herdr.
func TestUpdateAsksForAnAgentNetServerLeftOlder(t *testing.T) {
	next, log := fakeOpenHerdr(t)
	server := startFakeHerdrServer(t, log)
	server.version = "0.8.0"
	bin := filepath.Join(t.TempDir(), "herdr")
	socket := fakeOwnHerdrSocket(log)
	mustPutHerdr(t, bin, "0.8.0", "0.8.0", socket, next)
	d := watchedDaemon(t, Config{HarnessPaths: nil, HarnessSearch: &harnesses.Options{Home: t.TempDir(), PATH: filepath.Dir(bin), Dirs: []string{}, LoginShellPATH: func(context.Context) string { return "" }},
		InstallHerdr: func(context.Context) error { return putHerdr(bin, "0.9.5", "0.8.0", socket, next) }})
	if !d.herdrCatchUp(context.Background(), "0.9.5") {
		t.Fatal("herdr was not updated")
	}
	for _, c := range herdrCalls(t, log) {
		if c[0] == socket && c[1] == "pane list" {
			return
		}
	}
	t.Fatalf("agent-net's server was not asked for: %v", herdrCalls(t, log))
}

func TestMachineHealthShowsTheHerdrVersion(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "herdr")
	mustPutHerdr(t, bin, "0.9.5", "0.9.5", "/nonexistent", "/usr/bin/false")
	d := &Daemon{cfg: Config{HarnessPaths: map[string]string{"herdr": bin}, HarnessSearch: testHarnessSearch(t), StateDir: t.TempDir()}}
	if h := d.machineHealth(); h.HerdrVersion != "0.9.5" || h.Helpers["herdr"] != bin {
		t.Fatalf("health %q %q", h.HerdrVersion, h.Helpers["herdr"])
	}
}

// The notice stays while the daemon waits, and the installer is not run again.
func TestEnterAfterAFailedInstallDoesNotRunItAgain(t *testing.T) {
	for _, tc := range []struct {
		name, latest, have string
		install            func() error
	}{
		{"the install fails", "0.9.5", "0.8.0", func() error { return errors.New("offline") }},
		{"the latest release is still older", "0.9.4", "0.9.4", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newHerdrPair(t, "0.9.5", "0.9.5", "0.8.0", tc.latest)
			if tc.install != nil {
				p.askInstaller.install = tc.install
			}
			for range 2 {
				plan := p.enter(t)
				if len(plan.Argv) != 0 || !strings.Contains(plan.Note, tc.have+" would replace 0.9.5") {
					t.Fatalf("plan %+v", plan)
				}
			}
			if got := p.askInstaller.runs.Load(); got != 1 {
				t.Fatalf("installer runs %d, want 1", got)
			}
		})
	}
}

func TestHerdrRetryWaitDoublesUpToSixHours(t *testing.T) {
	var r herdrRetry
	now := time.Now()
	for i, want := range []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 80 * time.Minute, 160 * time.Minute, 320 * time.Minute, 6 * time.Hour, 6 * time.Hour} {
		r.failed(now)
		if r.wait != want || !r.after.Equal(now.Add(want)) {
			t.Fatalf("failure %d: wait %s until %s, want %s", i+1, r.wait, r.after.Sub(now), want)
		}
	}
}

func TestASuccessfulHerdrInstallResetsTheRetryWait(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "herdr")
	mustPutHerdr(t, bin, "0.8.0", "0.8.0", "/nonexistent", "/usr/bin/false")
	d := watchedDaemon(t, Config{HarnessSearch: &harnesses.Options{Home: t.TempDir(), PATH: filepath.Dir(bin), Dirs: []string{}, LoginShellPATH: func(context.Context) string { return "" }},
		InstallHerdr: func(context.Context) error {
			return putHerdr(bin, "0.9.5", "0.9.5", "/nonexistent", "/usr/bin/false")
		}})
	d.herdrRetry = herdrRetry{wait: time.Hour, after: time.Now().Add(-time.Second)}
	<-d.installHerdr("0.8.0", "0.9.5")
	if d.herdrRetry != (herdrRetry{}) {
		t.Fatalf("retry after a successful install: %+v", d.herdrRetry)
	}
}

// The helpers refuse a herdr that is not in a temporary folder, and fail the
// test that resolved it.
func TestATestCannotResolveAHerdrOutsideItsTempDir(t *testing.T) {
	var refused []string
	d := &Daemon{cfg: Config{HarnessPaths: map[string]string{"herdr": "/bin/sh"}, HarnessSearch: testHarnessSearch(t),
		testOutsideHerdr: func(bin string) { refused = append(refused, bin) }}}
	for _, bin := range []string{d.herdrBinary(""), d.herdrBinary("/bin/sh")} {
		if bin != "" {
			t.Fatalf("resolved %s", bin)
		}
	}
	if len(refused) == 0 || refused[0] != "/bin/sh" {
		t.Fatalf("refused %v", refused)
	}
	if _, err := d.herdrRun("/bin/sh", "", "--version"); err == nil {
		t.Fatal("ran a herdr outside the temp folders")
	}
}

// The search runs the login shell and `herdr --version`, so it holds no lock
// (decision 0224). A choice made while herdr changed is not kept.
func TestHerdrLookupHoldsNoLockWhileItSearches(t *testing.T) {
	bin := fakeHarnessScript(t, t.TempDir(), "herdr")
	var searches atomic.Int32
	searching, release := make(chan struct{}), make(chan struct{})
	d := &Daemon{cfg: Config{testOutsideHerdr: failOutsideHerdr(t), HarnessSearch: &harnesses.Options{Home: t.TempDir(), PATH: filepath.Dir(bin), Dirs: []string{},
		LoginShellPATH: func(context.Context) string {
			if searches.Add(1) == 1 {
				close(searching)
				<-release
			}
			return ""
		}}}}
	found := make(chan string)
	go func() { found <- d.herdrBinary("") }()
	<-searching
	if !d.binaryMu.TryLock() {
		close(release)
		<-found
		t.Fatal("binaryMu is held while herdr is searched for")
	}
	d.binaryMu.Unlock()
	d.forgetBinary("herdr")
	close(release)
	if got := <-found; got != bin {
		t.Fatalf("binary %q, want %q", got, bin)
	}
	if got := d.herdrBinary(""); got != bin || searches.Load() != 2 {
		t.Fatalf("binary %q after %d searches, want a second search", got, searches.Load())
	}
}

func TestNoHerdrInstallStartsOnceTheDaemonStops(t *testing.T) {
	var runs atomic.Int32
	d := &Daemon{cfg: Config{HarnessSearch: testHarnessSearch(t), testOutsideHerdr: failOutsideHerdr(t),
		InstallHerdr: func(context.Context) error { runs.Add(1); return nil }}}
	d.bgMu.Lock()
	d.bgClosed = true
	d.bgMu.Unlock()
	done := d.installHerdr("0.8.0", "0.9.5")
	d.bg.Wait()
	if done != nil || runs.Load() != 0 || d.herdrInstalling != nil {
		t.Fatalf("installer runs %d, waiting %v, in progress %v", runs.Load(), done != nil, d.herdrInstalling != nil)
	}
}
