package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// benchWriterDBBytes is the size of the generated database. The live gateway
// database is about 338 MB.
const benchWriterDBBytes int64 = 300 << 20

// benchSession is one session of the fixture, with the node that runs it.
type benchSession struct {
	node string
	info protocol.SessionInfo
}

// benchHold times each use of the writer connection, from the acquire hook to
// the release hook of the connector. The writer has one connection, so the
// uses never overlap.
type benchHold struct {
	mu    sync.Mutex
	start time.Time
	spans []time.Duration
}

func (h *benchHold) acquire() {
	now := time.Now()
	h.mu.Lock()
	h.start = now
	h.mu.Unlock()
}

func (h *benchHold) release() {
	now := time.Now()
	h.mu.Lock()
	h.spans = append(h.spans, now.Sub(h.start))
	h.mu.Unlock()
}

// benchPercentile returns the p-th percentile of ds (0 when ds is empty).
func benchPercentile(ds []time.Duration, p int) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	c := append([]time.Duration(nil), ds...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	return c[min(len(c)-1, len(c)*p/100)]
}

// benchFillMessages adds delivered messages with 1000-byte bodies, in batches
// of 10000 rows (one transaction each), until the database file reaches size
// bytes. It returns the IDs of the messages. The file size counts pages, so a
// row that fills a page does not make the file look smaller than it is.
func benchFillMessages(b *testing.B, s *Store, size int64) []string {
	b.Helper()
	body := strings.Repeat("b", 1000)
	var ids []string
	for {
		tx, err := s.db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		stmt, err := tx.Prepare(`INSERT INTO messages (id, conversation_id, sender, recipient, type, body, hop, idem_key, created_at, expires_at, state) VALUES (?,?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			tx.Rollback()
			b.Fatal(err)
		}
		for range 10000 {
			i := len(ids)
			id := fmt.Sprintf("m_%07d", i)
			_, err := stmt.Exec(id, fmt.Sprintf("c_%06d", i/10), fmt.Sprintf("host%02d", i%40), "agent", "message", body,
				0, fmt.Sprintf("k%07d", i), int64(1_700_000_000+i), int64(1_900_000_000), "delivered")
			if err != nil {
				stmt.Close()
				tx.Rollback()
				b.Fatal(err)
			}
			ids = append(ids, id)
		}
		stmt.Close()
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
		var pages, pageSize int64
		if err := s.db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
			b.Fatal(err)
		}
		if err := s.db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
			b.Fatal(err)
		}
		if pages*pageSize >= size {
			break
		}
	}
	// The rows are in the file, not in the write-ahead log, so the size is real.
	if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		b.Fatal(err)
	}
	fi, err := os.Stat(s.path)
	if err != nil {
		b.Fatal(err)
	}
	b.Logf("generated %d messages; database file %.0f MB", len(ids), float64(fi.Size())/(1<<20))
	return ids
}

// BenchmarkWriterHoldAndWait measures the writer connection under a mixed load
// on a generated database of about 300 MB. It never opens the live gateway
// database. Run it with:
//
//	go test ./internal/gateway -run XXX -bench WriterHoldAndWait -benchtime 1x
//
// The load: four readers, each reading a random message or the agents, and two
// writers, one that upserts sessions and one that updates random messages,
// each with a short pause. The hold is the time from the writer's acquire
// hook to its release hook. The wait is the time that writes spent in the
// pool, for the writer connection (DBStats.WaitDuration). Each write also
// reports the wall time its caller saw.
//
// AGENT_NET_BENCH_SECONDS sets how long the load runs (default 10).
func BenchmarkWriterHoldAndWait(b *testing.B) {
	benchWriterHoldAndWait(b, false)
}

// BenchmarkWriterHoldAndWaitDispatch includes the handler that requests step
// dispatch, so its writer and reader costs are part of the measured load.
func BenchmarkWriterHoldAndWaitDispatch(b *testing.B) {
	benchWriterHoldAndWait(b, true)
}

func benchWriterHoldAndWait(b *testing.B, dispatch bool) {
	f := newBenchFixtureChanges(b, 300)
	s := f.g.store
	b.Cleanup(func() {
		if coordinator := f.g.deliveryCoord.Load(); coordinator != nil {
			coordinator.Close()
		}
	})
	ids := benchFillMessages(b, s, benchWriterDBBytes)
	var sessions []benchSession
	for _, node := range f.nodes {
		for _, si := range f.sessions[node] {
			sessions = append(sessions, benchSession{node: node, info: si})
		}
	}

	var hold benchHold
	s.connector.SetWriterHooks(hold.acquire, hold.release)
	defer s.connector.SetWriterHooks(nil, nil)

	var mu sync.Mutex
	var readLat, upsertLat, updateLat []time.Duration
	merge := func(dst *[]time.Duration, src []time.Duration) {
		mu.Lock()
		*dst = append(*dst, src...)
		mu.Unlock()
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup

	const readers = 4
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(i), 1))
			var mine []time.Duration
			for n := 0; ; n++ {
				select {
				case <-stop:
					merge(&readLat, mine)
					return
				default:
				}
				start := time.Now()
				var err error
				if n%2 == 0 {
					var state string
					err = s.db.QueryRow(`SELECT state FROM messages WHERE id=?`, ids[rng.IntN(len(ids))]).Scan(&state)
				} else {
					_, err = s.Agents(protocol.QueryAgents{OnlineOnly: true})
				}
				if err != nil {
					b.Errorf("read: %v", err)
					return
				}
				mine = append(mine, time.Since(start))
				time.Sleep(time.Millisecond)
			}
		}(i)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		var mine []time.Duration
		for n := 0; ; n++ {
			select {
			case <-stop:
				merge(&upsertLat, mine)
				return
			default:
			}
			ss := sessions[n%len(sessions)]
			status := n % 2
			if dispatch {
				status = (n + n/len(sessions)) % 2
			}
			ss.info.Status = []string{"idle", "busy"}[status]
			start := time.Now()
			var err error
			if dispatch {
				var raw []byte
				raw, err = json.Marshal(protocol.SessionUpsert{Session: ss.info})
				if err == nil {
					_, err = f.g.handle(context.Background(), &nodeConn{id: ss.node}, "session.upsert", raw)
				}
			} else {
				_, err = s.UpsertSession(ss.node, ss.info)
			}
			if err != nil {
				b.Errorf("session upsert: %v", err)
				return
			}
			mine = append(mine, time.Since(start))
			time.Sleep(5 * time.Millisecond)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewPCG(99, 1))
		var mine []time.Duration
		for {
			select {
			case <-stop:
				merge(&updateLat, mine)
				return
			default:
			}
			start := time.Now()
			if _, err := s.db.Exec(`UPDATE messages SET progress = progress + 1 WHERE id = ?`, ids[rng.IntN(len(ids))]); err != nil {
				b.Errorf("message update: %v", err)
				return
			}
			mine = append(mine, time.Since(start))
			time.Sleep(5 * time.Millisecond)
		}
	}()

	waitBefore := s.db.Writer().Stats()
	b.ResetTimer()
	start := time.Now()
	timer := time.NewTimer(time.Duration(benchEnvInt("AGENT_NET_BENCH_SECONDS", 10)) * time.Second)
	<-timer.C
	close(stop)
	wg.Wait()
	elapsed := time.Since(start)
	b.StopTimer()
	waitAfter := s.db.Writer().Stats()
	var dispatches int64
	if coordinator := f.g.deliveryCoord.Load(); coordinator != nil {
		dispatches = coordinator.SwapDispatchRuns()
	}
	b.ReportMetric(float64(dispatches)/elapsed.Seconds(), "dispatches/s")
	b.Logf("step dispatch passes: %d (%.2f/s)", dispatches, float64(dispatches)/elapsed.Seconds())

	// The uses do not overlap, and every goroutine has stopped, so the spans
	// are complete.
	spans := hold.spans
	var holdTotal time.Duration
	for _, d := range spans {
		holdTotal += d
	}
	wait := waitAfter.WaitDuration - waitBefore.WaitDuration
	waits := waitAfter.WaitCount - waitBefore.WaitCount
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	us := func(d time.Duration) float64 { return float64(d.Microseconds()) }

	b.ReportMetric(us(benchPercentile(spans, 50)), "hold-p50-us")
	b.ReportMetric(us(benchPercentile(spans, 95)), "hold-p95-us")
	b.ReportMetric(ms(benchPercentile(spans, 100)), "hold-max-ms")
	b.ReportMetric(100*float64(holdTotal)/float64(elapsed), "hold-busy-pct")
	b.ReportMetric(float64(len(spans)), "holds")
	b.ReportMetric(ms(wait), "writer-wait-ms")
	b.ReportMetric(float64(waits), "writer-waits")
	b.ReportMetric(ms(benchPercentile(upsertLat, 95)), "upsert-p95-ms")
	b.ReportMetric(ms(benchPercentile(updateLat, 95)), "update-p95-ms")
	b.ReportMetric(ms(benchPercentile(readLat, 50)), "read-p50-ms")
	b.ReportMetric(ms(benchPercentile(readLat, 95)), "read-p95-ms")

	b.Logf("writer hold: %d uses, p50 %.0f us, p95 %.0f us, max %.2f ms, busy %.1f%% of %s",
		len(spans), us(benchPercentile(spans, 50)), us(benchPercentile(spans, 95)), ms(benchPercentile(spans, 100)),
		100*float64(holdTotal)/float64(elapsed), elapsed.Round(time.Millisecond))
	b.Logf("writer wait: %d waits, %.1f ms in total", waits, ms(wait))
	b.Logf("upsert wall time p95 %.2f ms (%d upserts); update wall time p95 %.2f ms (%d updates)",
		ms(benchPercentile(upsertLat, 95)), len(upsertLat), ms(benchPercentile(updateLat, 95)), len(updateLat))
	b.Logf("read wall time p50 %.2f ms, p95 %.2f ms (%d reads)", ms(benchPercentile(readLat, 50)), ms(benchPercentile(readLat, 95)), len(readLat))
}
