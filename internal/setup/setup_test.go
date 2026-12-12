package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/gateway"
	"github.com/niparis/agent-net/internal/guidance"
	"github.com/niparis/agent-net/internal/quotaaxi"
	"github.com/niparis/agent-net/plugins/opencode"
	"github.com/niparis/agent-net/plugins/pi"
)

func TestSystemdUnit(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	t.Setenv("XDG_DATA_HOME", "/home/me/custom data")
	t.Setenv("XDG_CONFIG_HOME", "/home/me/.config")
	t.Setenv("XDG_AUTH_TOKEN", "test-secret")
	t.Setenv("OPENCODE_DB", "opencode-test.db")
	t.Setenv("QUOTA_AXI_OPENCODE_GO_PI_AUTH", "true")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	d := SystemdUnit(Service{Name: "daemon", Args: []string{"daemon"}}, "/home/me/.local/bin/agent-net")
	for _, want := range []string{"ExecStart=/home/me/.local/bin/agent-net daemon\n", "Restart=always", "After=agent-net-gateway.service", "WantedBy=default.target", `Environment="XDG_DATA_HOME=/home/me/custom data"`, "Environment=XDG_CONFIG_HOME=/home/me/.config", "Environment=OPENCODE_DB=opencode-test.db", "Environment=QUOTA_AXI_OPENCODE_GO_PI_AUTH=true", "Environment=HOME=/home/me"} {
		if !strings.Contains(d, want) {
			t.Errorf("daemon unit lacks %q:\n%s", want, d)
		}
	}
	if strings.Contains(d, "AWS_SECRET_ACCESS_KEY") || strings.Contains(d, "XDG_AUTH_TOKEN") {
		t.Errorf("service unit copied an unrelated secret:\n%s", d)
	}
	if !strings.Contains(d, "KillMode=process") {
		t.Errorf("daemon unit must not kill the workers when it stops:\n%s", d)
	}
	g := SystemdUnit(Service{Name: "gateway", Args: []string{"gateway", "--listen", "0.0.0.0:7420", "--dist", "/a b/dist"}}, "/x/agent-net")
	if !strings.Contains(g, `ExecStart=/x/agent-net gateway --listen 0.0.0.0:7420 --dist "/a b/dist"`+"\n") || !strings.Contains(g, "Restart=on-failure") || strings.Contains(g, "XDG_DATA_HOME") {
		t.Errorf("gateway unit:\n%s", g)
	}
	if (Service{Name: "daemon"}).UnitName() != "agent-net-daemon.service" {
		t.Error("unit name")
	}
}

func TestLaunchdPlist(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	t.Setenv("XDG_DATA_HOME", "/Users/me/custom & data")
	t.Setenv("XDG_AUTH_TOKEN", "test-secret")
	t.Setenv("OPENCODE_DB", "opencode-test.db")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	s := Service{Name: "daemon", Args: []string{"daemon"}}
	plist := LaunchdPlist(s, "/Users/me & co/.local/bin/agent-net", "/Users/me & co")
	script := `import plistlib, sys
d = plistlib.loads(sys.stdin.buffer.read())
assert d["Label"] == "com.agent-net.daemon", d
assert d["ProgramArguments"] == ["/Users/me & co/.local/bin/agent-net", "daemon"], d
assert d["KeepAlive"] is True and d["RunAtLoad"] is True
assert d["StandardErrorPath"] == "/Users/me & co/Library/Logs/agent-net-daemon.log", d
assert d["StandardOutPath"] == d["StandardErrorPath"]
assert d["AbandonProcessGroup"] is True, d
assert d["EnvironmentVariables"]["HOME"] == "/Users/me & co", d
assert d["EnvironmentVariables"]["XDG_DATA_HOME"] == "/Users/me/custom & data", d
assert d["EnvironmentVariables"]["OPENCODE_DB"] == "opencode-test.db", d
assert "AWS_SECRET_ACCESS_KEY" not in d["EnvironmentVariables"], d
assert "XDG_AUTH_TOKEN" not in d["EnvironmentVariables"], d
`
	cmd := exec.Command("python3", "-I", "-c", script)
	cmd.Stdin = strings.NewReader(plist)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("plist invalid: %v\n%s\n%s", err, out, plist)
	}
	if s.PlistName() != "com.agent-net.daemon.plist" {
		t.Error("plist name")
	}
}

// fakeClaude puts a `claude` script on PATH that logs its arguments. It
// reports a registered server only after `mcp add` ran.
func fakeClaude(t *testing.T, dir string) (logPath string) {
	t.Helper()
	bin := t.TempDir()
	logPath = filepath.Join(dir, "claude.log")
	script := "#!/bin/sh\necho \"$*\" >> '" + logPath + "'\n" +
		"case \"$1 $2\" in\n" +
		"  'mcp get') [ -f '" + logPath + ".added' ] ;;\n" +
		"  'mcp add') touch '" + logPath + ".added' ;;\n" +
		"  'mcp remove') rm -f '" + logPath + ".added' ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

type fixture struct {
	home, join, data string
	gw               *gateway.Gateway
	srv              *httptest.Server
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	home := t.TempDir()
	restoreRoot := quotaaxi.SetDiscoveryRootForTesting(os.TempDir())
	t.Cleanup(restoreRoot)
	restoreDirs := quotaaxi.SetSystemNodeDirsForTesting(nil)
	t.Cleanup(restoreDirs)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(bin, "shell")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\nprintf '%s\\0' '"+bin+"' '' '' '' '' '' '' '' ''\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("AGENT_NET_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("AGENT_NET_NO_SERVICE", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	oldLook := lookPath
	lookPath = func(string) (string, error) { return "", errors.New("not found") }
	t.Cleanup(func() { lookPath = oldLook })
	oldEnsure, oldAsync, oldRemove := ensureQuotaAXI, ensureQuotaAXIAsync, removeQuotaAXI
	ensureQuotaAXI = func(context.Context, func(string, ...any)) error { return nil }
	ensureQuotaAXIAsync = func(func(string, ...any)) {}
	removeQuotaAXI = func() (bool, error) { return false, nil }
	t.Cleanup(func() { ensureQuotaAXI, ensureQuotaAXIAsync, removeQuotaAXI = oldEnsure, oldAsync, oldRemove })
	oldSandbox := osSandboxCheck
	osSandboxCheck = func() (string, error) { return "bubblewrap", nil }
	t.Cleanup(func() { osSandboxCheck = oldSandbox })
	noTTY(t)
	data := t.TempDir()
	copyFixtureDatabase(t, data)
	gw, err := gateway.New(gateway.Options{DataDir: data})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(gw.Handler())
	srv.TLS = gw.TLSConfig()
	srv.StartTLS()
	t.Cleanup(func() { srv.Close(); gw.Close() })
	return &fixture{home: home, data: data, gw: gw, srv: srv}
}

func (f *fixture) newJoin(t *testing.T) string {
	code, err := f.gw.Store().CreateEnrollCode(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return f.srv.URL + "#" + code + "#" + f.gw.Fingerprint()
}

func run(t *testing.T, o Options) string {
	t.Helper()
	// Most tests are about one step: answer the one integrations question
	// with none, without a terminal. A per-item flag still wins over this.
	if o.All == "" {
		o.All = AllNo
	}
	return runAskingAll(t, o)
}

// runAsking leaves the one integrations question to the terminal.
func runAsking(t *testing.T, o Options) string {
	t.Helper()
	return runAskingAll(t, o)
}

// runAskingAll asks every question that is not answered by an option.
func runAskingAll(t *testing.T, o Options) string {
	t.Helper()
	var out bytes.Buffer
	o.Out = &out
	o.Exe = "/opt/test/agent-net"
	if err := Setup(context.Background(), o); err != nil {
		t.Fatalf("setup: %v\n%s", err, out.String())
	}
	return norm(out.String())
}

func TestSetupFreshAndRerun(t *testing.T) {
	f := newFixture(t)
	claudeLog := fakeClaude(t, f.home)
	os.MkdirAll(filepath.Join(f.home, ".pi"), 0o755)
	os.MkdirAll(filepath.Join(f.home, ".claude"), 0o755)
	os.WriteFile(filepath.Join(f.home, ".claude", "CLAUDE.md"), []byte("# mine\n"), 0o644)

	out := run(t, Options{Join: f.newJoin(t)})
	for _, want := range []string{"join", "ok (node n_", "daemon service skipped (no service)", "claude code ok", "pi extension ok", "claude guidance updated", "agent guidance ok"} {
		if !strings.Contains(out, want) {
			t.Errorf("first run lacks %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(f.home, "cfg", "node.json")); err != nil {
		t.Fatal("node.json missing")
	}
	ext, _ := os.ReadFile(filepath.Join(f.home, ".pi", "agent", "extensions", "agent-net", "index.ts"))
	if !bytes.Equal(ext, pi.Extension) {
		t.Error("pi extension content")
	}
	cm, _ := os.ReadFile(filepath.Join(f.home, ".claude", "CLAUDE.md"))
	if !strings.HasPrefix(string(cm), "# mine\n\n"+guidance.Begin) {
		t.Errorf("CLAUDE.md:\n%s", cm)
	}
	am, _ := os.ReadFile(filepath.Join(f.home, ".pi", "agent", "AGENTS.md"))
	if string(am) != guidance.Block(guidance.Other) {
		t.Errorf("AGENTS.md:\n%s", am)
	}
	log, _ := os.ReadFile(claudeLog)
	if !strings.Contains(string(log), "mcp add -s user agent-net -- /opt/test/agent-net mcp") {
		t.Errorf("claude log:\n%s", log)
	}

	// Rerun with a fresh code: nothing is joined again, nothing changes.
	nodeBefore, _ := os.ReadFile(filepath.Join(f.home, "cfg", "node.json"))
	out = run(t, Options{Join: f.newJoin(t)})
	for _, want := range []string{"join skipped (already joined)", "claude code skipped (already registered)", "pi extension ok (unchanged)", "claude guidance ok (unchanged)", "agent guidance ok (unchanged)"} {
		if !strings.Contains(out, want) {
			t.Errorf("rerun lacks %q:\n%s", want, out)
		}
	}
	nodeAfter, _ := os.ReadFile(filepath.Join(f.home, "cfg", "node.json"))
	if !bytes.Equal(nodeBefore, nodeAfter) {
		t.Error("node.json changed on rerun")
	}

	// An old extension is updated.
	os.WriteFile(filepath.Join(f.home, ".pi", "agent", "extensions", "agent-net", "index.ts"), []byte("old"), 0o644)
	if out = run(t, Options{Join: f.newJoin(t)}); !strings.Contains(out, "pi extension updated") {
		t.Errorf("expected updated:\n%s", out)
	}
}

func TestSetupSkipsWhatIsMissing(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", t.TempDir())
	out := run(t, Options{Join: f.newJoin(t)})
	for _, want := range []string{"claude code skipped (claude not found)", "pi extension skipped (~/.pi not found)", "skipped (~/.claude not found)", "skipped (~/.pi not found)"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(f.home, ".claude")); err == nil {
		t.Error("created ~/.claude")
	}
}

func TestSetupLeavesPiSymlink(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", t.TempDir())
	extDir := filepath.Join(f.home, ".pi", "agent", "extensions", "agent-net")
	os.MkdirAll(extDir, 0o755)
	target := filepath.Join(f.home, "repo-agent-net.ts")
	os.WriteFile(target, []byte("repo copy"), 0o644)
	os.Symlink(target, filepath.Join(extDir, "index.ts"))
	out := run(t, Options{Join: f.newJoin(t)})
	if !strings.Contains(out, "pi extension skipped (symlink, left as is)") {
		t.Errorf("output:\n%s", out)
	}
	if b, _ := os.ReadFile(target); string(b) != "repo copy" {
		t.Error("symlink target was written")
	}
	// Uninstall leaves it too.
	var buf bytes.Buffer
	if err := Uninstall(Options{Out: &buf, Exe: "/x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(extDir, "index.ts")); err != nil {
		t.Error("uninstall removed the symlink")
	}
}

// Uninstall removes a symlink to an old agent-net copy, but leaves a symlink to
// a file agent-net did not write, and never deletes either target.
func TestUninstallRemovesOldAgentNetSymlinks(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", t.TempDir())
	extDir := filepath.Join(f.home, ".pi", "agent", "extensions", "agent-net")
	os.MkdirAll(extDir, 0o755)
	stale := filepath.Join(f.home, "old-agent-net.ts")
	os.WriteFile(stale, []byte("// agent-net extension for Pi. old\n"), 0o644)
	os.Symlink(stale, filepath.Join(extDir, "index.ts"))

	ocDir := filepath.Join(f.home, ".config", "opencode", "plugins")
	os.MkdirAll(ocDir, 0o755)
	foreign := filepath.Join(f.home, "my-plugin.ts")
	os.WriteFile(foreign, []byte("// my own plugin\n"), 0o644)
	os.Symlink(foreign, filepath.Join(ocDir, "agent-net.ts"))

	var buf bytes.Buffer
	if err := Uninstall(Options{Out: &buf, Exe: "/x"}); err != nil {
		t.Fatal(err)
	}
	out := norm(buf.String())
	if !strings.Contains(out, "pi extension ok (removed an agent-net symlink)") {
		t.Errorf("output:\n%s", out)
	}
	if _, err := os.Lstat(filepath.Join(extDir, "index.ts")); err == nil {
		t.Error("uninstall kept the old agent-net symlink")
	}
	if b, _ := os.ReadFile(stale); string(b) != "// agent-net extension for Pi. old\n" {
		t.Error("uninstall changed the old target")
	}
	if _, err := os.Lstat(filepath.Join(ocDir, "agent-net.ts")); err != nil {
		t.Error("uninstall removed a foreign symlink")
	}
	if b, _ := os.ReadFile(foreign); string(b) != "// my own plugin\n" {
		t.Error("uninstall changed the foreign target")
	}
}

func TestSetupGatewayJoinsItself(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", t.TempDir())
	dist := filepath.Join(f.home, "dist")
	exe := filepath.Join(f.home, "agent-net-fake")
	os.WriteFile(exe, []byte("fake binary"), 0o755)
	port := f.srv.Listener.Addr().String()
	port = port[strings.LastIndex(port, ":")+1:]
	opts := Options{Gateway: true, Data: f.data, Dist: dist, Port: port}
	var out bytes.Buffer
	opts.Out, opts.Exe = &out, exe
	if err := Setup(context.Background(), opts); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	got := norm(out.String())
	for _, want := range []string{"gateway service skipped (no service)", "gateway binaries ok\n", "join ok (node n_"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dist, "agent-net-"+runtime.GOOS+"-"+runtime.GOARCH)); string(b) != "fake binary" {
		t.Error("dist binary not copied")
	}
	// Rerun: joined already, dist unchanged.
	out.Reset()
	if err := Setup(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	got = norm(out.String())
	for _, want := range []string{"gateway binaries ok (unchanged)", "join skipped (already joined)"} {
		if !strings.Contains(got, want) {
			t.Errorf("rerun lacks %q:\n%s", want, got)
		}
	}
}

func TestSetupWithoutJoinNeedsCredentials(t *testing.T) {
	newFixture(t)
	t.Setenv("PATH", t.TempDir())
	var out bytes.Buffer
	if err := Setup(context.Background(), Options{Out: &out, Exe: "/x"}); err == nil || !strings.Contains(out.String(), "not joined yet") {
		t.Fatalf("expected a not-joined error, got %v\n%s", err, out.String())
	}
}

func TestUninstall(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	os.MkdirAll(filepath.Join(f.home, ".pi"), 0o755)
	os.MkdirAll(filepath.Join(f.home, ".claude"), 0o755)
	orig := "# mine\n\n- rule\n"
	os.WriteFile(filepath.Join(f.home, ".claude", "CLAUDE.md"), []byte(orig), 0o644)
	run(t, Options{Join: f.newJoin(t)})

	var out bytes.Buffer
	if err := Uninstall(Options{Out: &out, Exe: "/x", Purge: true}); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if b, _ := os.ReadFile(filepath.Join(f.home, ".claude", "CLAUDE.md")); string(b) != orig {
		t.Errorf("CLAUDE.md not restored:\n%q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(f.home, ".pi", "agent", "AGENTS.md")); len(b) != 0 {
		t.Errorf("AGENTS.md not empty: %q", b)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".pi", "agent", "extensions", "agent-net", "index.ts")); err == nil {
		t.Error("extension still there")
	}
	if _, err := os.Stat(filepath.Join(f.home, "cfg")); err == nil {
		t.Error("--purge kept the config dir")
	}
	if !strings.Contains(norm(out.String()), "claude code ok (removed)") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestOpenCodeInstallAndUninstall(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", t.TempDir())
	ocDir := filepath.Join(f.home, ".config", "opencode")
	os.MkdirAll(ocDir, 0o755)
	orig := "my own instructions\n"
	os.WriteFile(filepath.Join(ocDir, "AGENTS.md"), []byte(orig), 0o644)

	out := run(t, Options{Join: f.newJoin(t)})
	for _, want := range []string{"opencode plugin ok", "opencode guidance updated", "restart its service"} {
		if !strings.Contains(out, want) {
			t.Errorf("first run lacks %q:\n%s", want, out)
		}
	}
	plugin, _ := os.ReadFile(filepath.Join(ocDir, "plugins", "agent-net.ts"))
	if !bytes.Equal(plugin, opencode.Plugin) {
		t.Error("plugin content")
	}
	ag, _ := os.ReadFile(filepath.Join(ocDir, "AGENTS.md"))
	if !strings.HasPrefix(string(ag), orig+"\n"+guidance.Begin) {
		t.Errorf("AGENTS.md:\n%s", ag)
	}

	// A rerun changes nothing and does not repeat the restart hint.
	out = run(t, Options{Join: f.newJoin(t)})
	for _, want := range []string{"opencode plugin ok (unchanged)", "opencode guidance ok (unchanged)"} {
		if !strings.Contains(out, want) {
			t.Errorf("rerun lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "restart its service") {
		t.Errorf("hint repeated:\n%s", out)
	}

	var buf bytes.Buffer
	if err := Uninstall(Options{Out: &buf, Exe: "/x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ocDir, "plugins", "agent-net.ts")); err == nil {
		t.Error("plugin still there")
	}
	if b, _ := os.ReadFile(filepath.Join(ocDir, "AGENTS.md")); string(b) != orig {
		t.Errorf("AGENTS.md not restored:\n%q", b)
	}
}

// Uninstall removes the generated catalog at its new path and the old copy in
// OpenCode's plugins folder.
func TestUninstallOpenCodeBothCatalogLocations(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", t.TempDir())
	ocDir := filepath.Join(f.home, ".config", "opencode")
	paths := []string{
		filepath.Join(ocDir, "agent-net", "tools.gen.ts"),
		filepath.Join(ocDir, "plugins", "tools.gen.ts"),
	}
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, opencode.Tools, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := Uninstall(Options{Out: &buf, Exe: "/x"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("catalog remains: %s (%v)", p, err)
		}
	}
}

// norm collapses the column padding of the step lines.
func norm(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return strings.Join(lines, "\n")
}

func TestInviteLine(t *testing.T) {
	got := InviteLine("10.0.0.5", "7420", "ABCD2345", "sha256//xyz=")
	want := "curl -fsSL -k --pinnedpubkey 'sha256//xyz=' 'https://10.0.0.5:7420/install/ABCD2345' | sh"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if !strings.Contains(InviteLine("::1", "7420", "A", "p"), "https://[::1]:7420/") {
		t.Error("IPv6 host not bracketed")
	}
}

func TestEnsureWorkersSurviveUnitFixesAnOldUnit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-net-daemon.service")
	old := "[Unit]\nDescription=agent-net daemon\n\n[Service]\nExecStart=/x/agent-net daemon\nRestart=always\n\n[Install]\nWantedBy=default.target\n"
	os.WriteFile(path, []byte(old), 0o644)
	changed, err := EnsureWorkersSurviveUnit(path)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "[Service]\nKillMode=process\nExecStart=/x/agent-net daemon\n") {
		t.Errorf("unit:\n%s", b)
	}
	if changed, _ := EnsureWorkersSurviveUnit(path); changed {
		t.Error("second run changed the file again")
	}
	// The unit that setup writes now is already right.
	os.WriteFile(path, []byte(SystemdUnit(Service{Name: "daemon", Args: []string{"daemon"}}, "/x/agent-net")), 0o644)
	if changed, _ := EnsureWorkersSurviveUnit(path); changed {
		t.Error("changed a unit that already has KillMode")
	}
	if changed, err := EnsureWorkersSurviveUnit(path + ".none"); changed || err != nil {
		t.Errorf("missing file: changed=%v err=%v", changed, err)
	}
}

func TestUninstallStopsTheWorkersThatKeepRunning(t *testing.T) {
	f := newFixture(t)
	state := filepath.Join(f.home, "state")
	t.Setenv("AGENT_NET_STATE_DIR", state)
	var gotDir string
	old := stopWorkers
	stopWorkers = func(dir string, _ time.Duration) (int, error) { gotDir = dir; return 2, nil }
	t.Cleanup(func() { stopWorkers = old })
	var out bytes.Buffer
	if err := Uninstall(Options{Out: &out, Exe: "/x"}); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if gotDir != state {
		t.Errorf("workers stopped in %q, want %q", gotDir, state)
	}
	if !strings.Contains(norm(out.String()), "workers ok (stopped 2)") {
		t.Errorf("output:\n%s", out.String())
	}
}

// The old Tools rollout is gone, so uninstall only removes the files it left in
// the state folder. A Git exclude line it added to a checkout stays: it only
// hides a folder.
func TestUninstallRemovesLeftoverSkillState(t *testing.T) {
	f := newFixture(t)
	state := filepath.Join(f.home, "state")
	t.Setenv("AGENT_NET_STATE_DIR", state)
	exclude := filepath.Join(f.home, "repo", ".git", "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(exclude), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exclude, []byte("# mine\n/.agents/skills/demo/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"skill-backups", "mcp-backups", "skill-journal"} {
		if err := os.MkdirAll(filepath.Join(state, dir, "fixture"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "skill-manifest.json"), []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Uninstall(Options{Out: &out, NoService: true}); err != nil {
		t.Fatalf("uninstall: %v %s", err, out.String())
	}
	for _, name := range []string{"skill-backups", "mcp-backups", "skill-journal", "skill-manifest.json"} {
		if _, err := os.Stat(filepath.Join(state, name)); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", name, err)
		}
	}
	b, err := os.ReadFile(exclude)
	if err != nil || string(b) != "# mine\n/.agents/skills/demo/\n" {
		t.Fatalf("exclude: %q %v", b, err)
	}
}

func TestUninstallRemovesCTOClaudeTrust(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", t.TempDir())
	dir := filepath.Join(f.home, "state")
	t.Setenv("AGENT_NET_STATE_DIR", dir)
	cfg := filepath.Join(f.home, "claude-config")
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if err := os.MkdirAll(cfg, 0700); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, "cto", "claude")
	data, _ := json.Marshal(map[string]any{"projects": map[string]any{project: map[string]any{"hasTrustDialogAccepted": true}, "/other": map[string]any{"hasTrustDialogAccepted": true}}})
	path := filepath.Join(cfg, ".claude.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(Options{Out: &bytes.Buffer{}, NoService: true}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Projects map[string]json.RawMessage `json:"projects"`
	}
	if json.Unmarshal(raw, &state) != nil || state.Projects[project] != nil || state.Projects["/other"] == nil {
		t.Fatalf("trust after uninstall: %s", raw)
	}
}

func TestPurgeRemovesWorktreeClaudeTrust(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", t.TempDir())
	dir := filepath.Join(f.home, "state")
	t.Setenv("AGENT_NET_STATE_DIR", dir)
	cfg := filepath.Join(f.home, "claude-config")
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	worktree := filepath.Join(dir, "worktrees", "w_test")
	if err := os.MkdirAll(worktree, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg, 0700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"projects": map[string]any{worktree: map[string]any{"hasTrustDialogAccepted": true}, "/other": map[string]any{"hasTrustDialogAccepted": true}}})
	path := filepath.Join(cfg, ".claude.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(Options{Out: &bytes.Buffer{}, NoService: true, Purge: true}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Projects map[string]json.RawMessage `json:"projects"`
	}
	if json.Unmarshal(raw, &state) != nil || state.Projects[worktree] != nil || state.Projects["/other"] == nil {
		t.Fatalf("trust after purge: %s", raw)
	}
}

func TestUninstallRemovesSkillJournal(t *testing.T) {
	f := newFixture(t)
	state := filepath.Join(f.home, "state")
	t.Setenv("AGENT_NET_STATE_DIR", state)
	journal := filepath.Join(state, "skill-journal")
	if err := os.MkdirAll(journal, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(journal, ".journal-id-1.json"), []byte(`{"operation":"remove"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Uninstall(Options{Out: &out, NoService: true}); err != nil {
		t.Fatalf("uninstall: %v %s", err, out.String())
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatalf("journal remains: %v", err)
	}
}

func TestUninstallRemovesCrashLeftovers(t *testing.T) {
	f := newFixture(t)
	state := filepath.Join(f.home, "state")
	t.Setenv("AGENT_NET_STATE_DIR", state)
	var left []string
	for _, name := range []string{".skill-manifest-1", ".project-verify-2", ".project-ignore-3"} {
		p := filepath.Join(state, name)
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
		left = append(left, p)
	}
	keep := filepath.Join(state, "daemon.db")
	if err := os.WriteFile(keep, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(Options{Out: &bytes.Buffer{}, NoService: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range left {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", p, err)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("daemon.db must stay without --purge: %v", err)
	}
}

func TestUninstallPiBothLayouts(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.home, ".pi", "agent", "extensions")
	paths := []string{filepath.Join(dir, "agent-net.ts"), filepath.Join(dir, "tools.gen.ts"), filepath.Join(dir, "agent-net", "index.ts"), filepath.Join(dir, "agent-net", "tools.gen.ts")}
	for i, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		data := pi.Extension
		if i%2 == 1 {
			data = pi.Tools
		}
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	r := &runner{Options: Options{Out: &out}}
	r.removePiExtension()
	for _, p := range paths {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("remains: %s (%v)", p, err)
		}
	}
}

func TestUninstallRemovesPiExtensionDirectoryOnlyWhenEmpty(t *testing.T) {
	tests := []struct {
		name       string
		foreign    bool
		wantOutput string
	}{
		{name: "empty directory", wantOutput: "pi extension directory removed"},
		{name: "foreign file", foreign: true, wantOutput: "pi extension directory kept (not empty)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			extDir := filepath.Join(f.home, ".pi", "agent", "extensions", "agent-net")
			if err := os.MkdirAll(extDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(extDir, "index.ts"), pi.Extension, 0o644); err != nil {
				t.Fatal(err)
			}
			foreign := filepath.Join(extDir, "my-extension.ts")
			if tt.foreign {
				if err := os.WriteFile(foreign, []byte("// my extension\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			var out bytes.Buffer
			r := &runner{Options: Options{Out: &out}}
			r.removePiExtension()
			if !strings.Contains(norm(out.String()), tt.wantOutput) {
				t.Errorf("output does not contain %q:\n%s", tt.wantOutput, norm(out.String()))
			}
			if tt.foreign {
				if _, err := os.Stat(foreign); err != nil {
					t.Errorf("foreign file was removed: %v", err)
				}
				if _, err := os.Stat(extDir); err != nil {
					t.Errorf("directory with foreign file was removed: %v", err)
				}
			} else if _, err := os.Stat(extDir); !os.IsNotExist(err) {
				t.Errorf("empty extension directory remains: %v", err)
			}
		})
	}
}
