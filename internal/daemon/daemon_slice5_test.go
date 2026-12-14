package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

func TestSlice5OptBody(t *testing.T) {
	var none *protocol.WorkerFloors
	if got := optBody(none); got != nil {
		t.Fatalf("nil pointer must give an untyped nil, got %#v", got)
	}
	some := &protocol.WorkerFloors{}
	if got := optBody(some); got != any(some) {
		t.Fatalf("non-nil pointer must pass through, got %#v", got)
	}
}

type slice5Hit struct{ method, path, ctype, actor, body string }

// slice5Gateway answers every route with reply and records what the daemon sent.
func slice5Gateway(t *testing.T, reply func(path string) string) (*Daemon, func() []slice5Hit) {
	t.Helper()
	var mu sync.Mutex
	var hits []slice5Hit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits = append(hits, slice5Hit{r.Method, r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get(protocol.OwnerActorHeader), string(b)})
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("fail") != "" || strings.HasSuffix(r.URL.Path, "/fail") {
			http.Error(w, "  owner only  ", http.StatusForbidden)
			return
		}
		io.WriteString(w, reply(r.URL.Path))
	}))
	t.Cleanup(srv.Close)
	d := &Daemon{cfg: Config{GatewayURL: srv.URL + "/", Token: "tok"}, client: srv.Client()}
	return d, func() []slice5Hit { mu.Lock(); defer mu.Unlock(); return append([]slice5Hit(nil), hits...) }
}

func TestSlice5GatewayJSONMethodsHeadersAndLimits(t *testing.T) {
	ctx := context.Background()
	list := func(path string) string {
		if strings.HasSuffix(path, "scores") || strings.HasSuffix(path, "scores-weekly") {
			return "[]"
		}
		return "{}"
	}
	d, hits := slice5Gateway(t, list)
	score := 1.0
	calls := []func() error{
		func() error { _, err := d.scores(ctx, nil); return err },
		func() error {
			_, err := d.scores(ctx, &protocol.ScoreSetRequest{Model: "m", Score: &score})
			return err
		},
		func() error { _, err := d.difficulty(ctx, nil); return err },
		func() error { _, err := d.difficulty(ctx, map[string]float64{}); return err },
		func() error { _, err := d.workerRotation(ctx); return err },
		func() error { _, err := d.pickerAnalysis(ctx); return err },
		func() error { _, err := d.scoresWeekly(ctx); return err },
		func() error { _, err := d.workerProviders(ctx, nil); return err },
		func() error { _, err := d.workerProviders(ctx, &protocol.WorkerProviders{}); return err },
		func() error { _, err := d.protectedProviders(ctx, &protocol.ProtectedProviders{}); return err },
		func() error { _, err := d.workerFloors(ctx, &protocol.WorkerFloors{}); return err },
		func() error { _, err := d.timeZoneSettings(ctx, &protocol.TimeZoneSettings{}); return err },
	}
	for i, call := range calls {
		if err := call(); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	// method, path, whether the write headers are set, and whether Content-Type is set.
	want := []struct {
		method, path string
		write, ctype bool
	}{
		{"GET", "/v1/scores", false, false},
		{"PUT", "/v1/scores", true, true},
		{"GET", "/v1/difficulty", false, false},
		{"PUT", "/v1/difficulty", true, false},
		{"GET", "/v1/worker-rotation", false, false},
		{"GET", "/v1/picker", false, false},
		{"GET", "/v1/scores-weekly", false, false},
		{"GET", "/v1/worker-providers", false, false},
		{"PUT", "/v1/worker-providers", true, false},
		{"PUT", "/v1/protected-providers", true, false},
		{"PUT", "/v1/worker-floors", true, false},
		{"PUT", "/v1/timezone-settings", true, false},
	}
	got := hits()
	if len(got) != len(want) {
		t.Fatalf("hits = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		h := got[i]
		if h.method != w.method || h.path != w.path || (h.actor != "") != w.write || (h.ctype == "application/json") != w.ctype || (h.method == "PUT") != (h.body != "") {
			t.Errorf("hit %d = %+v, want %+v", i, h, w)
		}
	}
	if got[3].body != "{}" {
		t.Errorf("empty difficulty map must send {}, got %q", got[3].body)
	}

	// A refusal keeps the gateway's one line.
	_, err := gatewayJSON[protocol.WorkerFloors](ctx, d, "/v1/fail", nil, false, 8192)
	if err == nil || !strings.Contains(err.Error(), "gateway answered 403 Forbidden: owner only") {
		t.Errorf("refusal = %v", err)
	}

	// An empty provider list stays an empty list, not null.
	pp, err := d.protectedProviders(ctx, nil)
	if err != nil || pp.Providers == nil {
		t.Errorf("protected providers = %+v, %v", pp, err)
	}

	// Each method reads only its own byte limit: 5000 bytes of padding fits
	// the 8192 floors limit and breaks the 4096 providers limit.
	pad, _ := slice5Gateway(t, func(string) string { return strings.Repeat(" ", 5000) + "{}" })
	if _, err := pad.workerFloors(ctx, nil); err != nil {
		t.Errorf("floors within limit: %v", err)
	}
	if _, err := pad.workerProviders(ctx, nil); err == nil {
		t.Errorf("providers must stop at 4096 bytes")
	}

	// Without a node token there is no call at all.
	if _, err := (&Daemon{}).timeZoneSettings(ctx, nil); err != errNotConnected {
		t.Errorf("not connected = %v", err)
	}
}

func TestSlice5SettingsLevelValidation(t *testing.T) {
	// A shared key and a level the owner may write, but that the key lacks.
	var key, level, scope string
	recipe := settings.Standard()
	for _, def := range recipe.Definitions {
		if def.OwnerOnly() || def.Kind == "rule" {
			continue
		}
		for _, l := range []string{"repo", "network"} {
			if !slices.Contains(def.Levels, l) {
				key, level, scope = def.Key, l, "r"
				if l == "network" {
					scope = "network"
				}
			}
		}
		if key != "" {
			break
		}
	}
	if key == "" {
		t.Fatal("no setting lacks a repo or network level in the standard recipe")
	}
	_, err := validateSettingsWrite(protocol.SettingsWrite{Changes: []protocol.SettingsChange{{Key: key, Level: level, Scope: scope}}})
	if err == nil || err.Error() != "invalid setting address" {
		t.Fatalf("level outside the definition: %v", err)
	}

	d := &Daemon{}
	raw, _ := json.Marshal(map[string]any{
		"revision": 1,
		"values":   []settings.Value{{Key: key, Level: level, Scope: scope, Value: json.RawMessage("true")}},
	})
	snap, err := d.cleanSettingsSnapshot(raw)
	if err != nil || len(snap.Values) != 0 {
		t.Fatalf("value at a level the definition lacks must be dropped: %+v %v", snap.Values, err)
	}
}

func TestSlice5MachineWorkerOverridesStartGap(t *testing.T) {
	for _, c := range []struct {
		gap  time.Duration
		want string
	}{{0, ""}, {-time.Second, `"0s"`}, {3 * time.Second, `"3s"`}} {
		d := &Daemon{cfg: Config{Workers: WorkerSettings{StartGap: c.gap}}}
		got := string(d.machineWorkerOverrides()["workers.start_gap"])
		if got != c.want {
			t.Errorf("gap %v: got %q, want %q", c.gap, got, c.want)
		}
	}
}

func TestSlice5UpdateNodeJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node.json")
	if err := os.WriteFile(path, []byte(`{"node_id":"n","extra":{"a":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := updateNodeJSON(dir, func(f map[string]json.RawMessage) { f["no_auto_upgrade"] = json.RawMessage("true") })
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var f map[string]json.RawMessage
	if err := json.Unmarshal(raw, &f); err != nil || string(f["no_auto_upgrade"]) != "true" || f["extra"] == nil || string(f["node_id"]) != `"n"` {
		t.Fatalf("fields = %s %v", raw, err)
	}

	if err := os.WriteFile(path, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = updateNodeJSON(dir, func(map[string]json.RawMessage) { t.Error("mutate must not run") })
	if err == nil || err.Error() != "node.json is not an object" {
		t.Fatalf("null file: %v", err)
	}
	if err := updateNodeJSON(filepath.Join(dir, "missing"), func(map[string]json.RawMessage) {}); err == nil {
		t.Fatal("missing file must fail")
	}
}
