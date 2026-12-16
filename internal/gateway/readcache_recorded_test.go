package gateway

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	storedb "github.com/niparis/agent-net/internal/db"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

// A kept read is kept under what its statements read, as a ReadRecorder in its
// context collects it (see readRecorded). A statement that runs without that
// context is a stale read, so these tests run each kept read and hold the
// recorder against what the connector saw, and against the hand-kept table
// sets the reads had before.

// recordedCase is one kept read run with the caller's context.
type recordedCase struct {
	name   string
	tables []string
	run    func(ctx context.Context, s *Store) error
}

func recordedCases() []recordedCase {
	agents := func(f protocol.QueryAgents) func(context.Context, *Store) error {
		return func(ctx context.Context, s *Store) error {
			_, err := s.agentsCtx(ctx, f)
			return err
		}
	}
	return []recordedCase{
		{"settings", settingsTables, func(ctx context.Context, s *Store) error {
			_, err := s.settingsSnapshotCtx(ctx)
			return err
		}},
		{"graph", graphTables, func(ctx context.Context, s *Store) error {
			_, err := s.graphCtx(ctx)
			return err
		}},
		{"agents", agentsTables, agents(protocol.QueryAgents{})},
		{"agents online", agentsTables, agents(protocol.QueryAgents{OnlineOnly: true, IncludeOwners: true, Project: "cogforge", Text: "a"})},
		{"change list", changeListTables, func(ctx context.Context, s *Store) error {
			_, err := s.listChangesCtx(ctx, protocol.ChangeListRequest{Limit: 100})
			return err
		}},
	}
}

// checkRecorded runs each kept read cold and compares its recorder with what
// the connector saw and with the read's hand-kept tables.
func checkRecorded(t *testing.T, s *Store) {
	t.Helper()
	for _, c := range recordedCases() {
		s.rc = readCache{}
		rec := sqlitecache.NewReadRecorder()
		var dropped []string
		reads, cols := map[string]bool{}, map[string]bool{}
		s.connector.SetObserver(func(st sqlitecache.Statement) {
			if !st.Recorded {
				dropped = append(dropped, st.Query)
			}
			for _, r := range st.Reads {
				reads[r] = true
			}
			for _, col := range st.ReadColumns {
				cols[col] = true
			}
		})
		err := c.run(sqlitecache.WithReadRecorder(context.Background(), rec), s)
		s.connector.SetObserver(nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(reads) == 0 {
			t.Fatalf("%s: no statement was seen", c.name)
		}
		if len(dropped) != 0 {
			t.Errorf("%s: %d statements ran without the context, first: %.200s", c.name, len(dropped), dropped[0])
		}
		if rec.Unknown() {
			t.Errorf("%s: a statement's tables are not known, so it is never kept", c.name)
		}
		for r := range reads {
			if !slices.Contains(rec.Reads(), r) {
				t.Errorf("%s: the recorder missed table %s", c.name, r)
			}
		}
		for col := range cols {
			if !slices.Contains(rec.ReadColumns(), col) {
				t.Errorf("%s: the recorder missed column %s", c.name, col)
			}
		}
		recTables, recCols := map[string]bool{}, map[string]bool{}
		for _, r := range rec.Reads() {
			recTables[r] = true
		}
		for _, col := range rec.ReadColumns() {
			recCols[col] = true
		}
		// The JSON table functions read a bound value, not a stored table.
		delete(recTables, "json_each")
		for col := range recCols {
			if strings.HasPrefix(col, "json_each.") {
				delete(recCols, col)
			}
		}
		if missing := undeclared(c.tables, recTables, recCols); len(missing) != 0 {
			t.Errorf("%s recorded %v, which its hand-kept tables do not name", c.name, missing)
		}
	}
}

func TestRecordedReadsMatchWhatRunsAndTheHandKeptTables(t *testing.T) {
	t.Parallel()
	rich := func(t *testing.T) *Store {
		s := richReadStore(t)
		fillListChangesBench(t, s, 2)
		return s
	}
	t.Run("rich store", func(t *testing.T) { checkRecorded(t, rich(t)) })
	t.Run("graph refs on", func(t *testing.T) {
		s := rich(t)
		s.graphRefsOn.Store(true)
		checkRecorded(t, s)
	})
	t.Run("the live database", func(t *testing.T) {
		path := os.Getenv("AGENT_NET_BENCH_DB")
		if path == "" {
			t.Skip("AGENT_NET_BENCH_DB is not set")
		}
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		checkRecorded(t, s)
	})
}

// The change list reads the graph and the settings through their own kept
// reads. When those are hits no statement of theirs runs, and the list still
// depends on what they read.
func TestAKeptReadDependsOnWhatANestedHitRead(t *testing.T) {
	t.Parallel()
	s := richReadStore(t)
	fillListChangesBench(t, s, 2)
	if _, err := s.Graph(); err != nil {
		t.Fatal(err)
	}
	list := func() {
		if _, err := s.ListChanges(protocol.ChangeListRequest{Limit: 100}); err != nil {
			t.Fatal(err)
		}
	}
	list()
	if n := statements(s, list); n != 0 {
		t.Fatalf("the second list ran %d statements: it is not kept", n)
	}
	// Only the graph reads the stored loops.
	writeTo(t, s, "agent_loops", 1)
	if n := statements(s, list); n == 0 {
		t.Fatal("the list was kept after a write to a table only its nested graph read")
	}
}

// A caller that waits for a running load depends on what that load read.
func TestAWaiterDependsOnWhatTheLoadItJoinedRead(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	release := make(chan struct{})
	started := make(chan struct{})
	load := func(ctx context.Context) (any, error) {
		rows, err := storedb.ForRead(ctx, s.db).Query(`SELECT key FROM gateway_state`)
		if err != nil {
			return nil, err
		}
		rows.Close()
		close(started)
		<-release
		return 1, nil
	}
	call := func(rec *sqlitecache.ReadRecorder) chan error {
		done := make(chan error, 1)
		go func() {
			_, err := s.readRecorded(sqlitecache.WithReadRecorder(context.Background(), rec), "joined", false, load)
			done <- err
		}()
		return done
	}
	first := sqlitecache.NewReadRecorder()
	second := sqlitecache.NewReadRecorder()
	a := call(first)
	<-started
	b := call(second)
	waitForJoiners(t, s, 1)
	close(release)
	for _, done := range []chan error{a, b} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, rec := range []*sqlitecache.ReadRecorder{first, second} {
		if got := rec.Reads(); !slices.Equal(got, []string{"gateway_state"}) {
			t.Errorf("reads = %v, want gateway_state", got)
		}
	}
}

// keptLoads counts the loads of a recorded read that runs query and then
// during.
func keptLoads(t *testing.T, s *Store, key, query string) (read func(during func()), loads *int) {
	t.Helper()
	loads = new(int)
	return func(during func()) {
		t.Helper()
		if _, err := s.readRecorded(context.Background(), key, false, func(ctx context.Context) (any, error) {
			*loads++
			rows, err := storedb.ForRead(ctx, s.db).Query(query)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
			}
			rows.Close()
			if during != nil {
				during()
			}
			return *loads, nil
		}); err != nil {
			t.Fatal(err)
		}
	}, loads
}

// The keys of a load are known only when it ends, so any write during it, to
// any table, keeps its value from being kept.
func TestARecordedReadIsNotKeptWhenAWriteRanDuringIt(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	read, loads := keptLoads(t, s, "racy", `SELECT value FROM gateway_state`)
	read(func() { writeTo(t, s, "agent_loops", 1) })
	read(nil)
	read(nil)
	if *loads != 2 {
		t.Fatalf("%d loads, want 2: not kept, then kept", *loads)
	}
	// Kept under what it read: another table leaves it, its own does not.
	writeTo(t, s, "agent_loops", 2)
	read(nil)
	writeTo(t, s, "gateway_state", 3)
	read(nil)
	if *loads != 3 {
		t.Fatalf("%d loads, want 3: only the write to gateway_state loads again", *loads)
	}
}

// A statement the connector cannot describe may have read anything.
func TestARecordedReadWithAnUnknownStatementIsNotKept(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	read, loads := keptLoads(t, s, "script", `SELECT key FROM gateway_state; SELECT 1`)
	read(nil)
	read(nil)
	if *loads != 2 {
		t.Fatalf("%d loads, want 2", *loads)
	}
}
