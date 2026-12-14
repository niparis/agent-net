package gateway

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

func clearListChangesCache(s *Store) {
	s.rc.mu.Lock()
	defer s.rc.mu.Unlock()
	for key := range s.rc.m {
		if strings.HasPrefix(key, "change.list|") {
			delete(s.rc.m, key)
		}
	}
}

// fillListChangesBench makes changes active changes in s, each with three
// revisions, one evidence row per revision and two step tasks, the shape a
// busier gateway holds. It writes to s's temp file, never to the real one.
func fillListChangesBench(b testing.TB, s *Store, changes int) {
	b.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	at := s.now().Unix()
	for i := 0; i < changes; i++ {
		id := fmt.Sprintf("ch_bench%08d", i)
		project := fmt.Sprintf("proj%02d", i%4)
		head := fmt.Sprintf("%040x", i+1)
		branch := fmt.Sprintf("bench/b%d", i)
		if _, err := tx.Exec(`INSERT INTO delivery_changes
			(id,project,branch,target_branch,base_commit,head_commit,origin,caller,title,state,revision,created_at,updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, project, branch, "main", head, head, "{}", "s_bench_caller", "A benchmark change", "open", 3, at, at); err != nil {
			b.Fatal(err)
		}
		for rev := 1; rev <= 3; rev++ {
			commit := fmt.Sprintf("%040x", i*10+rev)
			if _, err := tx.Exec(`INSERT INTO delivery_revisions (change_id,number,branch,commit_hash,at,diff_stat)
				VALUES (?,?,?,?,?,?)`, id, rev, branch, commit, at, "5 files changed, 120 insertions(+)"); err != nil {
				b.Fatal(err)
			}
			// One review per revision, as a change that came back twice holds.
			if _, err := tx.Exec(`INSERT INTO delivery_evidence
				(change_id,revision,step,after_merge,result,commit_hash,fields,by_session,at)
				VALUES (?,?,?,?,?,?,?,?,?)`, id, rev, "review", 0, "pass", commit, "{}", "s_bench_reviewer", at); err != nil {
				b.Fatal(err)
			}
		}
		// A waiting review and the merge after it: the per-step task reads.
		for _, ref := range []struct {
			step  string
			owner string
		}{{"review", "/caller"}, {"merge", "/merger"}} {
			if _, err := tx.Exec(`INSERT INTO delivery_step_tasks
				(change_id,revision,step,for_step,after_merge,owner_node,created_at)
				VALUES (?,?,?,'',0,?,?)`, id, 3, ref.step, ref.owner, at); err != nil {
				b.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkListChanges is change.list on a gateway with 50 and 100 active
// changes, each with revisions, evidence and step tasks. It is the before and
// after for batching the per-change reads, so it reports the SQL statements one
// call runs (sql/op) as well as ns/op and allocs/op.
func BenchmarkListChanges(b *testing.B) {
	for _, changes := range []int{50, 100} {
		b.Run(fmt.Sprintf("%d-changes", changes), func(b *testing.B) {
			s, _ := newTestStore(b)
			fillListChangesBench(b, s, changes)
			q := protocol.ChangeListRequest{State: protocol.ChangeListActive, Limit: changes}

			// Warm the settings and read caches first, so the count is what a
			// steady call runs, then count the statements one call runs.
			if _, err := s.ListChanges(q); err != nil {
				b.Fatal(err)
			}
			clearListChangesCache(s)
			var mu sync.Mutex
			statements := 0
			s.connector.SetObserver(func(sqlitecache.Statement) {
				mu.Lock()
				statements++
				mu.Unlock()
			})
			if _, err := s.ListChanges(q); err != nil {
				s.connector.SetObserver(nil)
				b.Fatal(err)
			}
			s.connector.SetObserver(nil)

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				clearListChangesCache(s)
				page, err := s.ListChanges(q)
				if err != nil {
					b.Fatal(err)
				}
				if len(page.Changes) != changes {
					b.Fatalf("listed %d changes, want %d", len(page.Changes), changes)
				}
			}
			// Reported after the loop: the first b.Loop clears earlier metrics.
			b.ReportMetric(float64(statements), "sql/op")
		})
	}
}
