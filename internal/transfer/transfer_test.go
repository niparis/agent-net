package transfer

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	_ "modernc.org/sqlite"
)

const transferSchema = `
CREATE TABLE nodes (id TEXT PRIMARY KEY, removed INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT 'enrolled');
CREATE TABLE transfers (
 id TEXT PRIMARY KEY, sender TEXT NOT NULL, receiver TEXT NOT NULL, name TEXT NOT NULL DEFAULT '',
 size INTEGER NOT NULL, sha256 TEXT NOT NULL, part_size INTEGER NOT NULL, parts INTEGER NOT NULL,
 created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, finished_at INTEGER NOT NULL DEFAULT 0,
 parts_received TEXT NOT NULL DEFAULT '[]');`

type rig struct {
	svc  *Service
	db   *sql.DB
	dir  string
	now  time.Time
	logs *logSink
}

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) add(event string, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, event+fmt.Sprint(kv...))
}

func (l *logSink) has(event string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.lines {
		if strings.HasPrefix(s, event) {
			return true
		}
	}
	return false
}

// newRig builds a service over a temp SQLite file and temp data folder with
// three enrolled machines: sender, receiver and other.
func newRig(t *testing.T) *rig {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(transferSchema); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sender", "receiver", "other"} {
		if _, err := db.Exec(`INSERT INTO nodes (id) VALUES (?)`, id); err != nil {
			t.Fatal(err)
		}
	}
	r := &rig{db: db, dir: dir, now: time.Unix(1_700_000_000, 0), logs: &logSink{}}
	r.svc = New(Deps{DB: db, DataDir: dir, Now: func() time.Time { return r.now }, Log: r.logs.add})
	return r
}

func (r *rig) call(t *testing.T, node, typ string, v any) (json.RawMessage, error) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.svc.Handle(node, typ, raw)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return b, nil
}

func transferData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*37 + 11)
	}
	return b
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func partOf(data []byte, i int) []byte {
	lo := i * protocol.TransferPartSize
	hi := lo + protocol.TransferPartSize
	if hi > len(data) {
		hi = len(data)
	}
	return data[lo:hi]
}

func (r *rig) begin(t *testing.T, receiver, name string, data []byte) protocol.TransferState {
	t.Helper()
	st, err := r.tryBegin(t, receiver, name, int64(len(data)), hexSum(data))
	if err != nil {
		t.Fatalf("xfer.begin: %v", err)
	}
	return st
}

func (r *rig) tryBegin(t *testing.T, receiver, name string, size int64, sum string) (protocol.TransferState, error) {
	t.Helper()
	b, err := r.call(t, "sender", "xfer.begin", protocol.TransferBegin{Receiver: receiver, Name: name, Size: size, SHA256: sum})
	var st protocol.TransferState
	if err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st, err
}

func (r *rig) part(t *testing.T, id string, data []byte, i int) error {
	t.Helper()
	b := partOf(data, i)
	_, err := r.call(t, "sender", "xfer.part", protocol.TransferPart{UploadID: id, Index: i, SHA256: hexSum(b), Data: b})
	return err
}

func (r *rig) status(t *testing.T, id string) protocol.TransferState {
	t.Helper()
	b, err := r.call(t, "sender", "xfer.status", protocol.TransferStatus{UploadID: id})
	if err != nil {
		t.Fatal(err)
	}
	var st protocol.TransferState
	_ = json.Unmarshal(b, &st)
	return st
}

func wantRefusal(t *testing.T, err error, substr string) {
	t.Helper()
	var rej Rejection
	if !errors.As(err, &rej) || !strings.Contains(rej.Msg, substr) {
		t.Fatalf("got %v, want a Rejection containing %q", err, substr)
	}
}

func (r *rig) rowCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM transfers`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLifecycleUploadDownloadConfirm(t *testing.T) {
	r := newRig(t)
	data := transferData(2*protocol.TransferPartSize + 777)
	st := r.begin(t, "receiver", "report.html", data)
	if st.Parts != 3 || st.PartSize != protocol.TransferPartSize {
		t.Fatalf("parts %d, part size %d", st.Parts, st.PartSize)
	}
	for i := 0; i < st.Parts; i++ {
		if err := r.part(t, st.UploadID, data, i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.call(t, "sender", "xfer.finish", protocol.TransferFinish{UploadID: st.UploadID}); err != nil {
		t.Fatal(err)
	}
	// Only the receiver may download or confirm.
	_, err := r.call(t, "other", "xfer.get", protocol.TransferGet{UploadID: st.UploadID})
	wantRefusal(t, err, "only the receiving machine may do that")
	_, err = r.call(t, "sender", "xfer.confirm", protocol.TransferConfirm{UploadID: st.UploadID})
	wantRefusal(t, err, "only the receiving machine may do that")

	var got []byte
	for i := 0; i < st.Parts; i++ {
		b, err := r.call(t, "receiver", "xfer.get", protocol.TransferGet{UploadID: st.UploadID, Index: i})
		if err != nil {
			t.Fatal(err)
		}
		var c protocol.TransferChunk
		_ = json.Unmarshal(b, &c)
		got = append(got, c.Data...)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("downloaded bytes differ")
	}
	if _, err := r.call(t, "receiver", "xfer.confirm", protocol.TransferConfirm{UploadID: st.UploadID}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.dir, "transfers", st.UploadID)); !os.IsNotExist(err) {
		t.Fatalf("parts remain after confirm: %v", err)
	}
	if r.rowCount(t) != 0 {
		t.Fatal("row remains after confirm")
	}
	for _, ev := range []string{"transfer.started", "transfer.finished", "transfer.confirmed"} {
		if !r.logs.has(ev) {
			t.Errorf("missing log event %s", ev)
		}
	}
}

func TestResumeOutOfOrderParts(t *testing.T) {
	r := newRig(t)
	data := transferData(3*protocol.TransferPartSize + 5)
	st := r.begin(t, "receiver", "a.bin", data)
	for _, i := range []int{2, 0} {
		if err := r.part(t, st.UploadID, data, i); err != nil {
			t.Fatal(err)
		}
	}
	got := r.status(t, st.UploadID)
	if fmt.Sprint(got.Have) != "[0 2]" || got.Finished {
		t.Fatalf("status have %v finished %v", got.Have, got.Finished)
	}
	_, err := r.call(t, "sender", "xfer.finish", protocol.TransferFinish{UploadID: st.UploadID})
	wantRefusal(t, err, "the upload is incomplete: 2 of 4 parts")
	for _, i := range []int{1, 3} {
		if err := r.part(t, st.UploadID, data, i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.call(t, "sender", "xfer.finish", protocol.TransferFinish{UploadID: st.UploadID}); err != nil {
		t.Fatal(err)
	}
}

func TestBadPartRefusedThenRetried(t *testing.T) {
	r := newRig(t)
	data := transferData(2*protocol.TransferPartSize + 5)
	st := r.begin(t, "receiver", "a.bin", data)
	b := partOf(data, 0)
	send := func(index int, sum string, body []byte) error {
		_, err := r.call(t, "sender", "xfer.part", protocol.TransferPart{UploadID: st.UploadID, Index: index, SHA256: sum, Data: body})
		return err
	}
	wantRefusal(t, send(0, hexSum([]byte("x")), b), "part 0 checksum does not match")
	wantRefusal(t, send(9, hexSum(b), b), "part 9 is outside 0 to 2")
	wantRefusal(t, send(1, hexSum(b[:10]), b[:10]), "part 1 is 10 bytes, want")
	if h := r.status(t, st.UploadID).Have; len(h) != 0 {
		t.Fatalf("a refused part was stored: %v", h)
	}
	for i := 0; i < st.Parts; i++ {
		if err := r.part(t, st.UploadID, data, i); err != nil {
			t.Fatalf("good part %d after bad ones: %v", i, err)
		}
	}
	if _, err := r.call(t, "sender", "xfer.finish", protocol.TransferFinish{UploadID: st.UploadID}); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, r.part(t, st.UploadID, data, 0), "this upload is already finished")
}

func TestWrongFinalHashDropsUpload(t *testing.T) {
	r := newRig(t)
	data := transferData(protocol.TransferPartSize + 5)
	st, err := r.tryBegin(t, "receiver", "a.bin", int64(len(data)), hexSum([]byte("not the data")))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < st.Parts; i++ {
		if err := r.part(t, st.UploadID, data, i); err != nil {
			t.Fatal(err)
		}
	}
	_, err = r.call(t, "sender", "xfer.finish", protocol.TransferFinish{UploadID: st.UploadID})
	wantRefusal(t, err, "the whole sha256 hash does not match; the upload was dropped")
	if _, err := os.Stat(filepath.Join(r.dir, "transfers", st.UploadID)); !os.IsNotExist(err) {
		t.Fatalf("parts remain: %v", err)
	}
	if r.rowCount(t) != 0 {
		t.Fatal("row remains")
	}
}

func TestBeginLimitsRefused(t *testing.T) {
	r := newRig(t)
	sum := hexSum([]byte("x"))
	_, err := r.tryBegin(t, "receiver", "a", 0, sum)
	wantRefusal(t, err, "the upload size must be positive")
	_, err = r.tryBegin(t, "receiver", "a", MaxTransferBytes+1, sum)
	wantRefusal(t, err, "larger than the 100 MB limit")
	_, err = r.tryBegin(t, "receiver", "a", 5, "abc")
	wantRefusal(t, err, "64 hexadecimal characters")
	_, err = r.tryBegin(t, "receiver", strings.Repeat("n", 256), 5, sum)
	wantRefusal(t, err, "longer than 255 bytes")
	_, err = r.tryBegin(t, "receiver", "a\tb", 5, sum)
	wantRefusal(t, err, "control character")
	_, err = r.tryBegin(t, "nobody", "a", 5, sum)
	wantRefusal(t, err, "not an enrolled machine")

	// 10 maximum-size uploads fit under the 1 GiB cap; the next one does not.
	for i := 0; i < 10; i++ {
		if _, err := r.tryBegin(t, "receiver", "big", MaxTransferBytes, sum); err != nil {
			t.Fatalf("upload %d: %v", i, err)
		}
	}
	_, err = r.tryBegin(t, "receiver", "big", MaxTransferBytes, sum)
	wantRefusal(t, err, "already has")
}

func TestFindShowsFinishedUploadsToReceiverOnly(t *testing.T) {
	r := newRig(t)
	// One connection: find must close its list before it reads the parts.
	r.db.SetMaxOpenConns(1)
	data := transferData(protocol.TransferPartSize + 9)
	st := r.begin(t, "receiver", "x.txt", data)
	for i := 0; i < st.Parts; i++ {
		if err := r.part(t, st.UploadID, data, i); err != nil {
			t.Fatal(err)
		}
	}
	// Unfinished uploads are hidden.
	found, err := r.svc.Find("receiver", []string{"x.txt"})
	if err != nil || len(found.Uploads) != 0 {
		t.Fatalf("unfinished upload found: %v %+v", err, found)
	}
	if _, err := r.call(t, "sender", "xfer.finish", protocol.TransferFinish{UploadID: st.UploadID}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		found, err = r.svc.Find("receiver", []string{"x.txt", "y.txt"})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Find waited for the connection its own rows held")
	}
	if err != nil || len(found.Uploads) != 1 || found.Uploads[0].UploadID != st.UploadID || found.Uploads[0].Parts != 2 {
		t.Fatalf("found %+v, err %v", found, err)
	}
	if other, _ := r.svc.Find("other", []string{"x.txt"}); len(other.Uploads) != 0 {
		t.Fatalf("a non-receiver sees %+v", other)
	}
	raw, _ := json.Marshal(protocol.TransferFind{})
	_, err = r.svc.Handle("receiver", "xfer.find", raw)
	wantRefusal(t, err, "xfer.find takes 1 to 10 names")
}

func TestExpirySweepDeletesPartsAndRows(t *testing.T) {
	for _, via := range []string{"SweepNow", "Handle"} {
		t.Run(via, func(t *testing.T) {
			r := newRig(t)
			data := transferData(protocol.TransferPartSize + 9)
			st := r.begin(t, "receiver", "a.bin", data)
			if err := r.part(t, st.UploadID, data, 0); err != nil {
				t.Fatal(err)
			}
			r.now = r.now.Add(TransferRetention + time.Minute)
			if via == "SweepNow" {
				r.svc.SweepNow()
			} else if _, err := r.call(t, "sender", "xfer.status", protocol.TransferStatus{UploadID: st.UploadID}); err == nil {
				t.Fatal("status of an expired upload succeeded")
			}
			if _, err := os.Stat(filepath.Join(r.dir, "transfers", st.UploadID)); !os.IsNotExist(err) {
				t.Fatalf("parts remain: %v", err)
			}
			if r.rowCount(t) != 0 || !r.logs.has("transfer.expired") {
				t.Fatalf("rows %d, expired logged %v", r.rowCount(t), r.logs.has("transfer.expired"))
			}
		})
	}
}
