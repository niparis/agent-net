package gateway

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// mustCloseForExit fails the test when the stop takes more than a second.
func mustCloseForExit(t *testing.T, s *Store) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.closeForExit() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the stop waited for the disk")
	}
}

// wantRows opens the file of a stopped store again and counts the written rows.
func wantRows(t *testing.T, path string, want int) {
	t.Helper()
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ckpt_test`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != want {
		t.Fatalf("%d rows after the next open, want %d", n, want)
	}
}

// A stopping gateway does not checkpoint the log, so a busy disk cannot hold
// the stop. The next open reads the log.
func TestStopDoesNotCheckpoint(t *testing.T) {
	t.Parallel()
	hook, release, _ := stuckFsync()
	s := openSlowSyncStore(t, hook, nil)
	t.Cleanup(release)
	mustWriteWAL(t, s, 200)
	mustCloseForExit(t, s)
	release()
	wantRows(t, s.path, 200)
}

// A stop does not wait for a background checkpoint that is stuck, with a read
// still holding the log.
func TestStopDoesNotWaitForARunningCheckpoint(t *testing.T) {
	t.Parallel()
	hook, release, reached := stuckFsync()
	s := openSlowSyncStore(t, hook, nil)
	t.Cleanup(release)
	mustWriteWAL(t, s, walCheckpointPages+500)
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("no checkpoint ran in the background")
	}
	tx, err := s.db.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM ckpt_test`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	mustCloseForExit(t, s)
	release()
	wantRows(t, s.path, n)
}

// A node that does not answer the close, such as a sleeping laptop, does not
// hold the gateway's stop, and the stop leaves the log for the next start.
func TestCloseDoesNotWaitForASilentNode(t *testing.T) {
	t.Parallel()
	g, url, id, token := newQuietLinkGateway(t, time.Second)
	// This peer never reads, so it never echoes the close frame.
	ws, _, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	sendLinkSession(t, ws)
	waitLink(t, "node connected", func() bool { return nodeConnected(g, id) })
	start := time.Now()
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the gateway took %v to stop", took)
	}
	if walSizeBytes(g.store.path) == 0 {
		t.Fatal("the stop checkpointed the log")
	}
}
