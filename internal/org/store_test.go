package org

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	_ "modernc.org/sqlite"
)

// newTestStore makes a standalone store over a temp SQLite file with the
// gateway's baseline schema. It never reads or writes the real setup.
func newTestStore(t *testing.T, deps StoreDeps) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "org.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile("../gateway/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	}
	if deps.GraphRefsOn == nil {
		deps.GraphRefsOn = new(atomic.Bool)
	}
	return NewStore(db, deps)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// insertProject makes name a graph component: a project row with a local root.
func insertProject(t *testing.T, s *Store, name string) {
	t.Helper()
	_, err := s.db.Exec(`INSERT INTO projects(node_id,path,name,added_at,checked_at) VALUES('n1',?,?,0,0)`, "/code/"+name, name)
	must(t, err)
}

func insertAgent(t *testing.T, s *Store, id, role string) {
	t.Helper()
	_, err := s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES(?,?,?,0,0)`, id, id, role)
	must(t, err)
}

func TestCharterInheritanceAndRefusesUnion(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	insertProject(t, s, "alpha")
	must(t, s.SetCharter("alpha", "purpose", "Sells things.", "owner"))
	must(t, s.SetCharter("alpha", "refuses", "b; c", "owner"))
	insertAgent(t, s, "worker1", "worker")
	must(t, s.SetAgentCharter("worker1", "refuses", "c; d", "owner"))

	c, err := s.EffectiveCharter("alpha", "worker1")
	must(t, err)
	if c.Refuses != "b; c; d" {
		t.Errorf("refuses = %q, want the levels united without repeats", c.Refuses)
	}
	if c.Purpose != "Sells things." {
		t.Errorf("purpose = %q, want the repo value", c.Purpose)
	}
}

func TestGraphLifecycleDeactivationReferences(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	must(t, s.EnableGraphRefs())
	must(t, s.GraphLifecycle("repo.create", protocol.GraphLifecycleRequest{Name: "alpha"}, "owner", false))
	must(t, s.GraphLifecycle("repo.create", protocol.GraphLifecycleRequest{Name: "beta"}, "owner", false))
	must(t, s.SetEdge(protocol.Edge{From: "alpha", To: "beta", Kind: "depends"}, "owner"))

	err := s.GraphLifecycle("repo.archive", protocol.GraphLifecycleRequest{Ref: &protocol.GraphRef{Kind: "repo", ID: "alpha"}}, "owner", false)
	if err == nil || !strings.Contains(err.Error(), "still referenced") {
		t.Fatalf("archive of a referenced repo = %v, want a refusal that names the reference", err)
	}
	must(t, s.RemoveEdge(protocol.Edge{From: "alpha", To: "beta", Kind: "depends"}, "owner"))
	must(t, s.GraphLifecycle("repo.archive", protocol.GraphLifecycleRequest{Ref: &protocol.GraphRef{Kind: "repo", ID: "alpha"}}, "owner", false))

	var archived bool
	must(t, s.db.QueryRow(`SELECT archived<>0 FROM repos WHERE id='alpha'`).Scan(&archived))
	if !archived {
		t.Error("archive left the repo active")
	}
}

func TestSetCharterAndEdgePostCommitSideEffects(t *testing.T) {
	var settings, refresh, wrote int
	s := newTestStore(t, StoreDeps{
		SettingsNotify:       func() { settings++ },
		RefreshDeliveryTasks: func() { refresh++ },
		CharterWrote: func(err error) error {
			if err == nil {
				wrote++
			}
			return err
		},
	})
	insertProject(t, s, "alpha")
	insertProject(t, s, "beta")

	// A charter is text: it changes no setting and no delivery task.
	must(t, s.SetCharter("alpha", "purpose", "Sells things.", "owner"))
	if settings != 0 || refresh != 0 || wrote != 1 {
		t.Fatalf("after a charter: settings=%d refresh=%d wrote=%d, want 0/0/1", settings, refresh, wrote)
	}
	must(t, s.SetEdge(protocol.Edge{From: "alpha", To: "beta", Kind: "accepts"}, "owner"))
	if settings != 1 || refresh != 1 {
		t.Fatalf("after a delivery edge: settings=%d refresh=%d, want 1/1", settings, refresh)
	}
	must(t, s.SetEdge(protocol.Edge{From: "beta", To: "alpha", Kind: "accepts"}, "owner", true))
	if settings != 1 || refresh != 1 {
		t.Fatalf("a validated edge notified: settings=%d refresh=%d, want 1/1", settings, refresh)
	}
}

func TestGraphRefsAtomicGateAndTypedNeighborhood(t *testing.T) {
	refs := new(atomic.Bool)
	s := newTestStore(t, StoreDeps{GraphRefsOn: refs})
	if _, err := s.GraphForRef(nil); err == nil {
		t.Fatal("GraphForRef before the typed cutover did not refuse")
	} else {
		var rej Rejection
		if !errors.As(err, &rej) {
			t.Fatalf("refusal has type %T, want Rejection", err)
		}
	}
	must(t, s.EnableGraphRefs())
	if !refs.Load() {
		t.Fatal("enable did not set the shared atomic")
	}
	must(t, s.GraphLifecycle("repo.create", protocol.GraphLifecycleRequest{Name: "alpha"}, "owner", false))
	must(t, s.GraphLifecycle("repo.create", protocol.GraphLifecycleRequest{Name: "beta"}, "owner", false))
	must(t, s.SetEdge(protocol.Edge{From: "alpha", To: "beta", Kind: "depends",
		FromRef: &protocol.GraphRef{Kind: "repo", ID: "alpha"}, ToRef: &protocol.GraphRef{Kind: "repo", ID: "beta"}}, "owner"))

	g, err := s.GraphForRef(&protocol.GraphRef{Kind: "repo", ID: "alpha"})
	must(t, err)
	if len(g.Nodes) != 2 {
		t.Fatalf("neighbourhood has %d nodes, want alpha and beta", len(g.Nodes))
	}
	if len(g.Edges) != 1 || g.Edges[0].Kind != "depends" {
		t.Fatalf("neighbourhood edges = %+v, want the one depends edge", g.Edges)
	}
}

func TestApplyAgentChartersAndScopesBatch(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	_, err := s.db.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at) VALUES('alpha','Alpha',0,0)`)
	must(t, err)
	_, err = s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,lead_session) VALUES('a1','A1','worker',0,0,'s-lead')`)
	must(t, err)
	_, err = s.db.Exec(`INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by) VALUES
		('repo','alpha','purpose','ship it',0,'owner'),('repo','alpha','refuses','billing',0,'owner')`)
	must(t, err)
	_, err = s.db.Exec(`INSERT INTO node_scopes(node,kind,over_ref,note,set_by,set_at) VALUES
		('a1','write','alpha','','owner',0),('a1','admin','all','on owner words','owner',0)`)
	must(t, err)

	rows := []protocol.AgentView{{AgentID: "a1", Repo: protocol.RepoInfo{Project: "alpha"}}}
	must(t, s.ApplyAgentCharters(rows, true))
	if rows[0].Charter.Purpose != "ship it" || rows[0].Charter.Refuses != "billing" {
		t.Fatalf("charter = %+v, want the repo values batched in", rows[0].Charter)
	}
	must(t, s.ApplyAgentScopes(rows))
	if rows[0].AgentLeadSession != "s-lead" || len(rows[0].Scopes) != 2 {
		t.Fatalf("scopes = %+v lead=%q, want two scopes and the pinned lead", rows[0].Scopes, rows[0].AgentLeadSession)
	}
}

func TestGraphReadThroughCopyIsolation(t *testing.T) {
	cache := map[string]any{}
	loads := 0
	s := newTestStore(t, StoreDeps{
		ReadThrough: func(key string, tables []string, timed bool, load func() (any, error)) (any, error) {
			if v, ok := cache[key]; ok {
				return v, nil
			}
			v, err := load()
			if err != nil {
				return nil, err
			}
			loads++
			cache[key] = v
			return v, nil
		},
	})
	insertProject(t, s, "alpha")

	first, err := s.Graph()
	must(t, err)
	second, err := s.Graph()
	must(t, err)
	if loads != 1 {
		t.Fatalf("read the graph %d times, want one read kept", loads)
	}
	if len(first.Nodes) != 1 || first.Nodes[0].Name != "alpha" {
		t.Fatalf("graph nodes = %+v, want alpha", first.Nodes)
	}
	first.Nodes[0].Name = "changed"
	if second.Nodes[0].Name != "alpha" {
		t.Fatalf("second graph node = %q, want a copy that the first caller cannot change", second.Nodes[0].Name)
	}
	third, err := s.Graph()
	must(t, err)
	if third.Nodes[0].Name != "alpha" {
		t.Fatalf("kept graph node = %q after a caller changed its copy", third.Nodes[0].Name)
	}
}

func TestEffectiveCharterIgnoresStoredGlobalValues(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	_, err := s.db.Exec(`INSERT INTO charter_values VALUES('global','','rules','old global rule',0,'owner')`)
	must(t, err)
	c, err := s.EffectiveCharter("", "")
	must(t, err)
	if c.Rules != "" {
		t.Fatalf("rules = %q, want no global rule", c.Rules)
	}
	var count int
	must(t, s.db.QueryRow(`SELECT count(*) FROM charter_values WHERE level='global'`).Scan(&count))
	if count != 1 {
		t.Fatalf("stored global rows = %d, want 1", count)
	}
}

func TestGlobalCharterWritesAreRejected(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	for _, validate := range []bool{true, false} {
		if err := s.SetLevelCharter(protocol.CharterSetRequest{Level: "global", Attr: "rules", Value: "old"}, "owner", validate); err == nil {
			t.Fatalf("global write accepted with validate=%v", validate)
		}
	}
}

func assertGraphHistoryUnchanged(t *testing.T, s *Store) func() {
	t.Helper()
	var before int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM graph_history`).Scan(&before))
	return func() {
		t.Helper()
		var after int
		must(t, s.db.QueryRow(`SELECT COUNT(*) FROM graph_history`).Scan(&after))
		if after != before {
			t.Fatalf("graph history grew from %d to %d rows", before, after)
		}
	}
}

func TestGraphEditsDoNotWriteHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	insertProject(t, s, "alpha")
	defer assertGraphHistoryUnchanged(t, s)()
	must(t, s.SetCharter("alpha", "purpose", "Build things", "owner"))
}

func TestNodeEditsDoNotWriteHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	defer assertGraphHistoryUnchanged(t, s)()
	must(t, s.AddNode("alpha", "owner"))
	must(t, s.RemoveNode("alpha", "owner"))
}

func TestEdgeEditsDoNotWriteHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	insertProject(t, s, "alpha")
	insertProject(t, s, "beta")
	defer assertGraphHistoryUnchanged(t, s)()
	edge := protocol.Edge{From: "alpha", To: "beta", Kind: "depends"}
	must(t, s.SetEdge(edge, "owner"))
	must(t, s.RemoveEdge(edge, "owner"))
}

func TestGraphRejectsUnknownActor(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	insertProject(t, s, "alpha")
	insertProject(t, s, "beta")
	if err := s.SetCharter("alpha", "purpose", "bad", "forged"); err == nil {
		t.Error("charter accepted unknown actor")
	}
	if err := s.AddNode("gamma", "forged"); err == nil {
		t.Error("architect accepted unknown actor")
	}
	if err := s.SetEdge(protocol.Edge{From: "alpha", To: "beta", Kind: "depends"}, "forged"); err == nil {
		t.Error("edge accepted unknown actor")
	}
}

func TestAgentCharterEditsDoNotWriteHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	insertAgent(t, s, "alpha", "worker")
	defer assertGraphHistoryUnchanged(t, s)()
	must(t, s.SetAgentCharter("alpha", "purpose", "Build things", "owner"))
}

func TestLifecycleEditsDoNotWriteHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	s.graphRefsOn.Store(true)
	defer assertGraphHistoryUnchanged(t, s)()
	must(t, s.GraphLifecycle("repo.create", protocol.GraphLifecycleRequest{Name: "alpha"}, "owner", false))
	must(t, s.GraphLifecycle("repo.archive", protocol.GraphLifecycleRequest{Ref: &protocol.GraphRef{Kind: "repo", ID: "alpha"}}, "owner", false))
}

func TestScopeEditsDoNotWriteHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	s.graphRefsOn.Store(true)
	insertAgent(t, s, "alpha", "worker")
	defer assertGraphHistoryUnchanged(t, s)()
	q := protocol.ScopeSetRequest{Node: "alpha", Kind: "admin", Over: "all"}
	_, err := s.SetScope(q, "owner", false)
	must(t, err)
	_, err = s.RemoveScope(q, "owner", false)
	must(t, err)
}

func TestLevelCharterEditsDoNotWriteHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	insertProject(t, s, "alpha")
	defer assertGraphHistoryUnchanged(t, s)()
	must(t, s.SetLevelCharter(protocol.CharterSetRequest{Level: "repo", Node: "alpha", Attr: "rules", Value: "Build things"}, "owner", false))
}

func TestGraphViewDoesNotReadHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	insertProject(t, s, "alpha")
	_, err := s.db.Exec(`DROP TABLE graph_history`)
	must(t, err)
	_, err = s.GraphView("")
	must(t, err)
}

func TestLeadEditsDoNotWriteHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	addFolderGoneColumn(t, s)
	s.graphRefsOn.Store(true)
	insertAgent(t, s, "alpha", "worker")
	addRepo(t, s, "beta", "alpha", "")
	addSession(t, s, "session", "codex", "alpha", "beta", "", true, 1)
	defer assertGraphHistoryUnchanged(t, s)()
	must(t, s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "beta"}, Lead: &protocol.GraphRef{Kind: "agent", ID: "alpha"}}, "owner", false))
}

func TestEnableGraphRefsDoesNotTouchHistory(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	_, err := s.db.Exec(`DROP TABLE graph_history`)
	must(t, err)
	must(t, s.EnableGraphRefs())
}

func TestGraphViewHasNoHistoryField(t *testing.T) {
	s := newTestStore(t, StoreDeps{})
	view, err := s.GraphView("")
	must(t, err)
	raw, err := json.Marshal(view)
	must(t, err)
	if strings.Contains(string(raw), `"changes"`) {
		t.Fatalf("graph view includes history: %s", raw)
	}
}
