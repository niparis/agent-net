package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

// statementsRun lists the SQL texts the store ran while f did.
func statementsRun(s *Store, f func()) []string {
	var mu sync.Mutex
	var out []string
	s.connector.SetObserver(func(st sqlitecache.Statement) {
		mu.Lock()
		defer mu.Unlock()
		out = append(out, strings.TrimSpace(st.Query))
	})
	defer s.connector.SetObserver(nil)
	f()
	return out
}

func countContaining(queries []string, part string) int {
	n := 0
	for _, q := range queries {
		if strings.Contains(q, part) {
			n++
		}
	}
	return n
}

// finishesWithWriterHeld runs f while the one writer connection is taken, as a
// long write would take it.
func finishesWithWriterHeld(t *testing.T, s *Store, f func() error) {
	t.Helper()
	if s.db.r.Load() == nil {
		t.Skip("the read pool is off")
	}
	w, err := s.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the read waited for the writer connection")
	}
}

// waitForJoiners waits until n callers wait for a read that another one loads.
func waitForJoiners(t *testing.T, s *Store, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := 0
		s.rc.mu.Lock()
		for _, f := range s.rc.flights {
			got += f.waiting
		}
		s.rc.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d callers joined the running load, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSettingsSnapshotDoesNotWaitForTheWriter(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	s.rc = readCache{}
	finishesWithWriterHeld(t, s, func() error {
		_, err := s.SettingsSnapshot()
		return err
	})
}

func TestConcurrentReadsOfOneKeyLoadOnce(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	const callers = 8
	var loads atomic.Int32
	entered, release := make(chan struct{}, callers), make(chan struct{})
	load := func() (any, error) {
		loads.Add(1)
		entered <- struct{}{}
		<-release
		return "v", nil
	}
	results := make(chan any, callers)
	read := func() {
		v, _ := s.readThrough("flight", []string{"gateway_state"}, false, load)
		results <- v
	}
	go read()
	<-entered
	for range callers - 1 {
		go read()
	}
	waitForJoiners(t, s, callers-1)
	close(release)
	for range callers {
		if v := <-results; v != "v" {
			t.Fatalf("a caller read %v", v)
		}
	}
	if n := loads.Load(); n != 1 {
		t.Fatalf("%d loads for %d callers, want 1", n, callers)
	}
}

// A caller that arrives after a write must see it, so it may not take the
// result of a load that started before that write.
func TestReadAfterAWriteDoesNotJoinAnEarlierLoad(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	setOwnerSetting(t, s.db, "k", "v1")
	keys := []string{"gateway_state"}
	entered, release := make(chan struct{}), make(chan struct{})
	first := make(chan any, 1)
	go func() {
		v, _ := s.readThrough("lin", keys, false, func() (any, error) {
			var value string
			err := s.db.QueryRow(`SELECT value FROM gateway_state WHERE key='k'`).Scan(&value)
			close(entered)
			<-release
			return value, err
		})
		first <- v
	}()
	<-entered
	setOwnerSetting(t, s.db, "k", "v2")
	if got, err := readCachedSetting(s, "lin", keys, "k"); err != nil || got != "v2" {
		t.Fatalf("read %q (%v) after the write, want v2", got, err)
	}
	close(release)
	if v := <-first; v != "v1" {
		t.Fatalf("the earlier load gave %v, want v1", v)
	}
	if got, err := readCachedSetting(s, "lin", keys, "k"); err != nil || got != "v2" {
		t.Fatalf("read %q (%v) after the earlier load ended, want v2", got, err)
	}
}

func TestPanickingLoadLeavesNoCallerWaiting(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	keys := []string{"gateway_state"}
	entered, release := make(chan struct{}), make(chan struct{})
	recovered, second := make(chan any, 1), make(chan any, 1)
	go func() {
		defer func() { recovered <- recover() }()
		s.readThrough("boom", keys, false, func() (any, error) {
			close(entered)
			<-release
			panic("boom")
		})
	}()
	<-entered
	go func() {
		v, _ := s.readThrough("boom", keys, false, func() (any, error) { return "loaded", nil })
		second <- v
	}()
	waitForJoiners(t, s, 1)
	close(release)
	if r := <-recovered; r != "boom" {
		t.Fatalf("the panic reached its caller as %v", r)
	}
	select {
	case v := <-second:
		if v != "loaded" {
			t.Fatalf("the waiting caller read %v", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a caller still waits for the load that panicked")
	}
	s.rc.mu.Lock()
	defer s.rc.mu.Unlock()
	if len(s.rc.flights) != 0 {
		t.Fatalf("%d loads still listed as running", len(s.rc.flights))
	}
}

func TestAgentsFiltersOnlineAndOwnerInSQL(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	if _, err := s.db.Exec(`UPDATE sessions SET online=0 WHERE id=?`, b); err != nil {
		t.Fatal(err)
	}
	var got []protocol.AgentView
	var err error
	queries := statementsRun(s, func() { got, err = s.agentsBase(protocol.QueryAgents{OnlineOnly: true}) })
	if err != nil || len(got) != 1 || got[0].SessionID != a {
		t.Fatalf("online agents = %+v %v, want only %s", got, err, a)
	}
	for _, part := range []string{"s.online=1 OR s.harness='bot'", "s.harness<>'owner'"} {
		if countContaining(queries, part) != 1 {
			t.Errorf("the agents query does not filter with %q", part)
		}
	}
}

// A bot's liveness is computed from its last request, not from the online
// column that a gateway restart clears.
func TestOnlineAgentsListABotAfterARestart(t *testing.T) {
	t.Parallel()
	g, app, _, _ := botFixture(t)
	sid, err := g.store.touchBot(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.store.SetAllOffline(); err != nil {
		t.Fatal(err)
	}
	got, err := g.store.Agents(protocol.QueryAgents{OnlineOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range got {
		if a.SessionID == sid {
			return
		}
	}
	t.Fatalf("the bot %s is not listed: %+v", sid, got)
}

func TestLiteAgentsReadSharesTheCachedRead(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	twoSessions(t, s)
	if _, err := s.Agents(protocol.QueryAgents{}); err != nil {
		t.Fatal(err)
	}
	queries := statementsRun(s, func() { s.Agents(protocol.QueryAgents{Lite: true}) })
	if len(queries) != 0 {
		t.Fatalf("the lite read ran %d statements again", len(queries))
	}
}

// One SQL text means the writer and the pool keep one prepared statement.
func TestStepNotWaitingSQLDoesNotChangeWithTheClock(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	texts := map[string]bool{}
	for range 3 {
		c.advance(time.Hour)
		for _, q := range statementsRun(s, func() {
			if _, err := s.stepTaskDeliverable(nodeTaskTarget{id: "none"}); err != nil {
				t.Fatal(err)
			}
		}) {
			texts[q] = true
		}
	}
	if len(texts) != 1 {
		t.Fatalf("%d SQL texts for 3 times, want 1", len(texts))
	}
}

func TestQuietStallCheckDoesNotWaitForTheWriter(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	if _, _, err := send(s, a, b, "quiet-stall", ""); err != nil {
		t.Fatal(err)
	}
	c.advance(21 * time.Minute)
	if err := s.checkSessionStalls(); err != nil {
		t.Fatal(err)
	}
	marked, _, _ := s.Agent(b)
	if marked.StalledSince == 0 {
		t.Fatal("the stall was not marked")
	}
	// The mark stands and no other session is due, so there is nothing to write.
	c.advance(time.Minute)
	finishesWithWriterHeld(t, s, s.checkSessionStalls)
	if after, _, _ := s.Agent(b); after.StalledSince != marked.StalledSince {
		t.Fatalf("the mark changed: %d, was %d", after.StalledSince, marked.StalledSince)
	}
}

func TestPromptOwnerUseReadsOnceAndWritesOnce(t *testing.T) {
	t.Parallel()
	g, err := New(Options{DataDir: seededDataDir(t), Retention: DefaultRetention()})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	node, _, err := g.store.CreateNode("box", "linux")
	if err != nil {
		t.Fatal(err)
	}
	id, err := g.store.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "typed"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"session_id": id, "prompt": true, "text": "hello"})
	queries := statementsRun(g.store, func() {
		_, err = g.handle(context.Background(), &nodeConn{id: node}, "session.owner_use", raw)
	})
	if err != nil {
		t.Fatal(err)
	}
	selects, updates := 0, 0
	for _, q := range queries {
		// Every frame first checks that its machine was not removed.
		if strings.Contains(q, "FROM nodes") {
			continue
		}
		switch {
		case strings.HasPrefix(q, "SELECT"), strings.HasPrefix(q, "WITH"):
			selects++
		case strings.HasPrefix(q, "UPDATE"):
			updates++
		}
	}
	if selects != 1 || updates != 1 {
		t.Errorf("%d SELECT and %d UPDATE, want one of each:\n%s", selects, updates, strings.Join(queries, "\n"))
	}
	var uses, used, typed int64
	if err := g.store.db.QueryRow(`SELECT owner_uses,owner_used_at,owner_typed_at FROM sessions WHERE id=?`, id).Scan(&uses, &used, &typed); err != nil || uses != 1 || used == 0 || typed == 0 {
		t.Fatalf("uses=%d used=%d typed=%d %v", uses, used, typed, err)
	}
}

func TestProjectsReadsDisplayNamesOnce(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("h1", "linux")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"one", "two", "three"} {
		if _, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: p, Cwd: "/code/" + p,
			Repo: protocol.RepoInfo{Root: "/code/" + p, Project: p}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetProjectDisplayName("two", "Number Two"); err != nil {
		t.Fatal(err)
	}
	var got []protocol.ProjectView
	queries := statementsRun(s, func() { got, err = s.Projects("") })
	if err != nil || len(got) != 3 {
		t.Fatalf("projects = %+v %v", got, err)
	}
	for _, p := range got {
		want := ""
		if p.Name == "two" {
			want = "Number Two"
		}
		if p.DisplayName != want {
			t.Errorf("%s: display name %q, want %q", p.Name, p.DisplayName, want)
		}
	}
	if n := countContaining(queries, "display_name"); n != 1 {
		t.Errorf("%d reads of the display names for 3 projects, want 1", n)
	}
}
