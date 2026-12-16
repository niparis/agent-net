package gateway

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

func TestWave3MachineSettingsThroughGateway(t *testing.T) {
	s, node := targetNamesakes(t)
	g := &Gateway{store: s}
	res, err := g.handle(context.Background(), &nodeConn{}, "settings.target", []byte(`{"level":"machine","name":"fixture"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var target protocol.SettingsTargetResolution
	if err := json.Unmarshal(raw, &target); err != nil || target.Target == nil || target.Target.ID != node {
		t.Fatalf("target %s: %v", raw, err)
	}
	changes := []SettingsChange{{Key: "machines.tags", Level: "machine", Scope: node, Value: json.RawMessage(`["gpu"]`)}, {Key: "machines.reserved", Level: "machine", Scope: node, Value: json.RawMessage(`true`)}}
	payload, _ := json.Marshal(protocol.SettingsWrite{Changes: changes, By: "owner"})
	if _, err := g.handle(context.Background(), &nodeConn{}, "settings.write", payload); err != nil {
		t.Fatal(err)
	}
	snap, err := s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, v := range snap.Values {
		if v.Level == "machine" && v.Scope == node {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("machine rows: %+v", snap.Values)
	}
}

func TestWave3RepoOverrideSurvivesNetworkChange(t *testing.T) {
	s, _ := newTestStore(t)
	key := "charter.autonomy_mode"
	child := SettingsChange{Key: key, Level: "repo", Scope: "alpha", Value: json.RawMessage(`"off"`)}
	if _, err := s.WriteSettings([]SettingsChange{child}, "owner", "child"); err != nil {
		t.Fatal(err)
	}
	parent := SettingsChange{Key: key, Level: "network", Scope: "network", Value: json.RawMessage(`"wake"`)}
	if _, err := s.WriteSettings([]SettingsChange{parent}, "owner", "parent"); err != nil {
		t.Fatal(err)
	}
	snap, err := s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	value, err := snap.Resolve(key, settings.Where{Repo: "alpha"})
	if err != nil || string(value.Value) != `"off"` || value.SourceLevel != "repo" {
		t.Fatalf("override: %+v %v", value, err)
	}
}

func TestWave3RevisionContinuesFromTheStoredRevision(t *testing.T) {
	s, _ := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES('settings_revision','41',0) ON CONFLICT(key) DO UPDATE SET value=excluded.value`); err != nil {
		t.Fatal(err)
	}
	change := SettingsChange{Key: "charter.autonomy_mode", Level: "network", Scope: "network", Value: json.RawMessage(`"wake"`)}
	result, err := s.WriteSettings([]SettingsChange{change}, "owner", "test")
	if err != nil || result.Revision != 42 {
		t.Fatalf("revision: %+v %v", result, err)
	}
	snap, err := s.SettingsSnapshot()
	if err != nil || snap.Revision != 42 {
		t.Fatalf("snapshot revision: %d %v", snap.Revision, err)
	}
	change.Expect = change.Value
	change.Value = json.RawMessage(`"off"`)
	result, err = s.WriteSettings([]SettingsChange{change}, "owner", "next")
	if err != nil || result.Revision != 43 {
		t.Fatalf("second revision: %+v %v", result, err)
	}
	change.Expect = change.Value
	result, err = s.WriteSettings([]SettingsChange{change}, "owner", "unchanged")
	if err != nil || result.Revision != 43 {
		t.Fatalf("no-op revision: %+v %v", result, err)
	}
}

func TestWave3MigrationPreservesSettingsRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	old, err := openStoreWith(path, storeOpen{migrations: migrations[:len(migrations)-1]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES('legacy','repo','alpha','slot','["old"]',17)`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	var value string
	var revision int
	if err := upgraded.db.QueryRow(`SELECT value,revision FROM setting_values WHERE key='legacy' AND level='repo' AND scope='alpha' AND item='slot'`).Scan(&value, &revision); err != nil || value != `["old"]` || revision != 17 {
		t.Fatalf("legacy row: %s %d %v", value, revision, err)
	}
	if _, err := upgraded.db.Exec(`INSERT INTO setting_values(key,level,scope,value,revision) VALUES('machines.reserved','machine','node-a','true',18)`); err != nil {
		t.Fatal(err)
	}
}

func TestWave3MachineTargetByIDAndAmbiguousHostname(t *testing.T) {
	s, first := targetNamesakes(t)
	second, _, err := s.CreateNode("fixture", "linux")
	if err != nil {
		t.Fatal(err)
	}
	byID, err := s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "machine", Name: first})
	if err != nil || byID.Target == nil || byID.Target.ID != first {
		t.Fatalf("id target: %+v %v", byID, err)
	}
	byName, err := s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "machine", Name: "fixture"})
	if err != nil || byName.Target != nil || len(byName.Choices) != 2 {
		t.Fatalf("ambiguous target: %+v %v", byName, err)
	}
	if _, err := s.db.Exec(`UPDATE nodes SET removed=1 WHERE id=?`, second); err != nil {
		t.Fatal(err)
	}
	byName, err = s.ResolveSettingsTarget(protocol.SettingsTarget{Level: "machine", Name: "fixture"})
	if err != nil || byName.Target == nil || byName.Target.ID != first {
		t.Fatalf("active target: %+v %v", byName, err)
	}
}

func TestWave3MachineSettingsAreIsolated(t *testing.T) {
	s, first := targetNamesakes(t)
	second, _, err := s.CreateNode("other", "linux")
	if err != nil {
		t.Fatal(err)
	}
	changes := []SettingsChange{{Key: "machines.tags", Level: "machine", Scope: first, Value: json.RawMessage(`["gpu","linux"]`)}, {Key: "machines.reserved", Level: "machine", Scope: first, Value: json.RawMessage(`true`)}}
	if _, err := s.WriteSettings(changes, "owner", "fixture"); err != nil {
		t.Fatal(err)
	}
	snap, err := s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ node, key, want string }{{first, "machines.tags", `["gpu","linux"]`}, {first, "machines.reserved", `true`}, {second, "machines.tags", `[]`}, {second, "machines.reserved", `false`}} {
		got, err := snap.Resolve(tc.key, settings.Where{Machine: tc.node})
		if err != nil || string(got.Value) != tc.want {
			t.Errorf("%s %s = %s, %v; want %s", tc.node, tc.key, got.Value, err, tc.want)
		}
	}
	if _, err := s.WriteSettings([]SettingsChange{{Key: "machines.reserved", Level: "machine", Scope: "missing", Value: json.RawMessage(`true`)}}, "owner", "unknown"); err == nil {
		t.Fatal("unknown machine accepted")
	}
}

func wave3OfflineMerger(t *testing.T) *deliveryRig {
	t.Helper()
	r := newDeliveryRig(t)
	if err := r.s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: r.a, SessionID: r.sonnet, Configure: true}, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetSessionOffline(r.a, r.sonnet); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestWave3PrunedMergerAdvancesSettingsRevision(t *testing.T) {
	r := wave3OfflineMerger(t)
	r.g.opts.Retention = DefaultRetention()
	if _, err := r.s.db.Exec(`UPDATE sessions SET last_seen=0 WHERE id=?`, r.sonnet); err != nil {
		t.Fatal(err)
	}
	before, err := r.s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.g.prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, err := r.s.SettingsSnapshot()
	if err != nil || after.Revision <= before.Revision {
		t.Fatalf("routing revision %d -> %d: %v", before.Revision, after.Revision, err)
	}
}

func TestWave3CleanWorktreeMergerAdvancesSettingsRevision(t *testing.T) {
	r := wave3OfflineMerger(t)
	if _, err := r.s.db.Exec(`UPDATE sessions SET cwd='/tmp/proof-worktrees/merger', last_active=0, owner_used_at=0 WHERE id=?`, r.sonnet); err != nil {
		t.Fatal(err)
	}
	before, err := r.s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.CleanWorktreeSessions(r.a, "/tmp/proof-worktrees"); err != nil {
		t.Fatal(err)
	}
	after, err := r.s.SettingsSnapshot()
	if err != nil || after.Revision <= before.Revision {
		t.Fatalf("routing revision %d -> %d: %v", before.Revision, after.Revision, err)
	}
}

func TestWave3RetiredHistoryAndUndoFrames(t *testing.T) {
	s, _ := newTestStore(t)
	g := &Gateway{store: s}
	for _, method := range []string{"settings.history", "settings.undo"} {
		_, err := g.handle(context.Background(), &nodeConn{}, method, []byte(`{"revision":1,"by":"owner"}`))
		if err == nil || !strings.Contains(err.Error(), "unknown frame type") {
			t.Errorf("%s: %v", method, err)
		}
	}
}
