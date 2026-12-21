package daemon

import (
	"context"
	"fmt"
	"github.com/niparis/agent-net/internal/protocol"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	busy := true
	restarts := 0
	ops := openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
		return openCodeServiceState{identity: "old", name: "OpenCode service pid 401", stale: "plugin changed", busy: busy}, nil
	}, restart: func(context.Context) error { restarts++; return nil }}
	err := d.maintainOpenCodeService(context.Background(), ops)
	if err == nil || !strings.Contains(err.Error(), "OpenCode service pid 401") || !strings.Contains(err.Error(), "plugin changed") {
		t.Fatalf("busy error: %v", err)
	}
	if restarts != 0 {
		t.Fatal("restarted busy service")
	}
	busy = false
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

func TestOpenCodeWorkerNamesStaleBusyService(t *testing.T) {
	d := &Daemon{}
	d.openCodeServiceTestOps = &openCodeServiceOps{inspect: func(context.Context) (openCodeServiceState, error) {
		return openCodeServiceState{identity: "old", name: "OpenCode service pid 401", stale: "plugin changed", busy: true}, nil
	}, restart: func(context.Context) error { t.Fatal("restarted busy service"); return nil }}
	err := (opencodeLauncher{}).start(context.Background(), d, &worker{})
	if err == nil || !strings.Contains(err.Error(), "OpenCode service pid 401") || !strings.Contains(err.Error(), "plugin changed") {
		t.Fatalf("start error: %v", err)
	}
	t.Logf("action: start worker; visible error: %v", err)
}

func newServiceInspectionFixture(t *testing.T, version string, pluginNew bool) *Daemon {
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
	if pluginNew {
		modified = started.Add(time.Hour)
	}
	if err := os.Chtimes(plugin, modified, modified); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/openapi.json":
			fmt.Fprint(w, fullOpenAPISpec(version))
		case "/api/info":
			fmt.Fprintf(w, `{"version":%q}`, version)
		case "/api/session/active":
			fmt.Fprint(w, `{"data":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	writeOwnerOpenCodeService(t, state, server.URL)
	oldTable, oldArgs := processTable, processArgs
	processTable = func() (map[int]procView, error) {
		return map[int]procView{401: {PID: 401, UID: os.Getuid(), EUID: os.Getuid(), Token: "run", Started: started, Command: bin + " serve --service"}}, nil
	}
	processArgs = func(int) []string { return []string{bin, "serve", "--service"} }
	oldEnv := setProcessEnviron(func(int) []string { return []string{"HOME=" + root, "XDG_STATE_HOME=" + state} })
	t.Cleanup(func() { processTable, processArgs = oldTable, oldArgs; setProcessEnviron(oldEnv) })
	return &Daemon{cfg: Config{HomeDir: root, HarnessPaths: map[string]string{"opencode": bin}}, installed: []protocol.HarnessInfo{{Name: "opencode", Version: "2.5.1"}}}
}

func TestOpenCodeServiceDetectsInstalledVersionChange(t *testing.T) {
	d := newServiceInspectionFixture(t, "2.4.1", false)
	state, err := d.inspectOpenCodeService(context.Background())
	if err != nil || state.stale != "installed binary version differs" || state.busy {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestOpenCodeServiceDetectsPluginRewrite(t *testing.T) {
	d := newServiceInspectionFixture(t, "2.5.1", true)
	state, err := d.inspectOpenCodeService(context.Background())
	if err != nil || state.stale != "plugin changed after the service started" || state.busy {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestOpenCodeServiceProtectsLiveOwnerSession(t *testing.T) {
	d := newServiceInspectionFixture(t, "2.5.1", true)
	d.sessions = map[string]*localSession{"owner": {info: protocol.SessionInfo{Harness: "opencode", Status: "idle"}}}
	state, err := d.inspectOpenCodeService(context.Background())
	if err != nil || state.stale == "" || !state.busy {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}

func TestOpenCodeServiceProtectsAttachedClient(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "[::1]"} {
		t.Run(host, func(t *testing.T) {
			d := newServiceInspectionFixture(t, "2.5.1", true)
			service, err := d.ownerOpenCodeService()
			if err != nil {
				t.Fatal(err)
			}
			clientBase := strings.Replace(service.URL, "127.0.0.1", host, 1)
			oldTable, oldArgs := processTable, processArgs
			processTable = func() (map[int]procView, error) {
				table, err := oldTable()
				table[402] = procView{PID: 402, UID: os.Getuid(), EUID: os.Getuid(), Command: "opencode --server " + clientBase}
				return table, err
			}
			processArgs = func(pid int) []string {
				if pid == 402 {
					return []string{"opencode", "--server", clientBase}
				}
				return oldArgs(pid)
			}
			t.Cleanup(func() { processTable, processArgs = oldTable, oldArgs })
			state, err := d.inspectOpenCodeService(context.Background())
			if err != nil || state.stale == "" || !state.busy {
				t.Fatalf("state=%+v err=%v", state, err)
			}
		})
	}
}

func TestOpenCodeServiceProtectsRunningWorker(t *testing.T) {
	d := newServiceInspectionFixture(t, "2.5.1", true)
	d.workers = map[string]*worker{"w_test": {harness: "opencode", pid: 402}}
	state, err := d.inspectOpenCodeService(context.Background())
	if err != nil || state.stale == "" || !state.busy {
		t.Fatalf("state=%+v err=%v", state, err)
	}
}
