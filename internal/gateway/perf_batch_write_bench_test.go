package gateway

import (
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// batchWriteFixture is a store with about 100k messages and a few sessions,
// made here and never read from a real file. It uses only statements and
// methods that exist both before and after audit P6, so the same file
// benchmarks the old and the new store.go.
type batchWriteFixture struct {
	s         *Store
	sender    string
	recipient string
	node      string
	seq       atomic.Int64
}

const batchBenchMessages = 100000

func newBatchWriteFixture(b *testing.B) *batchWriteFixture {
	b.Helper()
	s, err := OpenStore(filepath.Join(b.TempDir(), "gw.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	s.tempFolders = []string{}
	n1, _, _ := s.CreateNode("h1", "linux")
	n2, _, _ := s.CreateNode("h2", "linux")
	f := &batchWriteFixture{s: s, node: n2}
	if f.sender, err = s.UpsertSession(n1, protocol.SessionInfo{Harness: "claude", NativeID: "na", Name: "alice"}); err != nil {
		b.Fatal(err)
	}
	if f.recipient, err = s.UpsertSession(n2, protocol.SessionInfo{Harness: "claude", NativeID: "nb", Name: "bob"}); err != nil {
		b.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < 3000; i++ {
		if _, err := tx.Exec(`INSERT INTO sessions (id,node_id,harness,native_id,cwd,status,online,last_seen,last_active)
			VALUES (?,?,?,?,?,?,?,?,?)`, fmt.Sprintf("s_hist%08d", i), n1, "claude", fmt.Sprintf("old-%d", i), "/w", "exited", 0, i, i); err != nil {
			b.Fatal(err)
		}
	}
	far := s.now().Add(24 * time.Hour).UnixNano()
	for i := 0; i < batchBenchMessages; i++ {
		state := "acked"
		if i%50 == 0 {
			state = "delivered"
		}
		if _, err := tx.Exec(`INSERT INTO messages (id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`, fmt.Sprintf("m_old_%d", i), fmt.Sprintf("c_%d", i), f.sender,
			fmt.Sprintf("s_hist%08d", i%3000), "request", "x", 1, fmt.Sprintf("k_%d", i), i, far, state); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return f
}

// carrier writes one batch carrier and three originals for the recipient, the
// shape a released busy hold has. The rows are written with SQL so the setup
// is the same for both versions and stays outside the timed part.
func (f *batchWriteFixture) carrier(b *testing.B, carrierState, originalState string, expiresAt int64) string {
	b.Helper()
	n := f.seq.Add(1)
	id := fmt.Sprintf("m_carrier_%d", n)
	tx, err := f.s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	ins := `INSERT INTO messages (id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state,batch_id,batch_json)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`
	if _, err := tx.Exec(ins, id, "c_"+id, f.sender, f.recipient, "request", "batch", 1, "k_"+id, n, expiresAt, carrierState, "",
		`[{"id":"`+id+`_0"}]`); err != nil {
		b.Fatal(err)
	}
	for j := 0; j < 3; j++ {
		oid := fmt.Sprintf("%s_%d", id, j)
		if _, err := tx.Exec(ins, oid, "c_"+oid, f.sender, f.recipient, "request", "o", 1, "k_"+oid, n, expiresAt, originalState, id, ""); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return id
}

// timed runs op once per iteration with the clock stopped around setup.
func timed(b *testing.B, setup func() string, op func(id string)) {
	b.Helper()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		id := setup()
		b.StartTimer()
		op(id)
	}
}

// BenchmarkBatchWritePaths times the statements audit P6 changed, on the rows
// the old SQL scanned: batch carriers and their originals in a 100k message
// table. The "plain" cases keep a message with no batch in view.
func BenchmarkBatchWritePaths(b *testing.B) {
	f := newBatchWriteFixture(b)
	far := f.s.now().Add(24 * time.Hour).UnixNano()
	must := func(err error) {
		b.Helper()
		if err != nil {
			b.Fatal(err)
		}
	}
	b.Run("report_batch", func(b *testing.B) {
		timed(b, func() string { return f.carrier(b, "dispatched", "dispatched", far) }, func(id string) {
			_, _, err := f.s.ApplyDeliveryReport(id, protocol.StateDelivered, "bench")
			must(err)
		})
	})
	b.Run("report_plain", func(b *testing.B) {
		timed(b, func() string {
			id := f.carrier(b, "dispatched", "stored", far)
			return id + "_0"
		}, func(id string) {
			_, _, err := f.s.ApplyDeliveryReport(id, protocol.StateDelivered, "bench")
			must(err)
		})
	})
	b.Run("reply_to_batch", func(b *testing.B) {
		// The sender limit is 20 a minute, so each reply happens a minute later.
		real, tick := f.s.now, f.s.now()
		f.s.now = func() time.Time { tick = tick.Add(time.Minute); return tick }
		defer func() { f.s.now = real }()
		timed(b, func() string { return f.carrier(b, "delivered", "delivered", far) }, func(id string) {
			_, _, err := f.s.StoreMessage(protocol.MsgSend{Sender: f.recipient, Recipient: f.sender, Type: protocol.TypeReply,
				Body: "ok", ParentID: id, IdempotencyKey: "r_" + id})
			must(err)
		})
	})
	b.Run("hold_batch", func(b *testing.B) {
		timed(b, func() string { return f.carrier(b, "dispatched", "dispatched", far) }, func(id string) {
			must(f.s.HoldDelivery(id, "held"))
		})
	})
	b.Run("release_batch", func(b *testing.B) {
		timed(b, func() string { return f.carrier(b, "held_by_session", "held_by_session", far) }, func(id string) {
			must(f.s.ReleaseDelivery(id, "released"))
		})
	})
	b.Run("expire_held_batch", func(b *testing.B) {
		past := f.s.now().Add(-time.Minute).UnixNano()
		timed(b, func() string { return f.carrier(b, "held_by_session", "held_by_session", past) }, func(string) {
			if n, err := f.s.Expire(); err != nil || n == 0 {
				b.Fatalf("expire: %d %v", n, err)
			}
		})
	})
	b.Run("session_upsert", func(b *testing.B) {
		in := protocol.SessionInfo{Harness: "claude", NativeID: "nb", Name: "bob", Status: "busy"}
		for i := 0; i < b.N; i++ {
			if _, err := f.s.UpsertSession(f.node, in); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("session_upsert_new", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			in := protocol.SessionInfo{Harness: "claude", NativeID: fmt.Sprintf("new-%d-%d", time.Now().UnixNano(), i), Name: "task", Status: "idle"}
			if _, err := f.s.UpsertSession(f.node, in); err != nil {
				b.Fatal(err)
			}
		}
	})
}
