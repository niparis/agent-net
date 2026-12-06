package daemon

import (
	"context"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// listenLocalLogged listens on path with a daemon whose log the test reads.
func listenLocalLogged(t *testing.T, path string) (*localServer, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	srv, err := listenLocal(&Daemon{log: log.New(logs, "", 0)}, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.close)
	return srv, logs
}

func TestSocketLinkIsLinkedAgainWhenRemoved(t *testing.T) {
	path := filepath.Join(shortDir(t), "daemon.sock")
	srv, logs := listenLocalLogged(t, path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	srv.checkSocket(context.Background())

	if !linkPointsTo(path, linkTarget(socketFile(path))) {
		t.Fatalf("the public path is not a link to the socket again")
	}
	if want := "daemon socket link " + path + " was removed; linked again"; !strings.Contains(logs.String(), want) {
		t.Fatalf("the log does not say the link was restored; want %q in:\n%s", want, logs.String())
	}
	if !socketLive(path) {
		t.Fatal("a client cannot reach the public path")
	}
}

// A check on a healthy socket changes nothing and logs nothing. Every check runs
// every few seconds, so a check that listened again would churn the socket.
func TestHealthySocketIsNotListenedAgain(t *testing.T) {
	path := filepath.Join(shortDir(t), "daemon.sock")
	srv, logs := listenLocalLogged(t, path)
	id, ln := srv.id, srv.ln

	srv.checkSocket(context.Background())
	srv.checkSocket(context.Background())

	if srv.id != id || srv.ln != ln {
		t.Fatal("a healthy socket was listened on again")
	}
	if logs.String() != "" {
		t.Fatalf("a healthy socket logged %q", logs.String())
	}
}

// Another daemon may have taken the path after this daemon's socket file went
// away. Taking its socket would cut that daemon off, so this daemon leaves it
// alone, logs the problem once, and does not remove it when it closes.
func TestSocketFileOfAnotherDaemonIsLeftAlone(t *testing.T) {
	path := filepath.Join(shortDir(t), "daemon.sock")
	srv, logs := listenLocalLogged(t, path)
	file := socketFile(path)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	other, err := net.ListenUnix("unix", &net.UnixAddr{Name: file, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	otherID, err := statFileID(file)
	if err != nil {
		t.Fatal(err)
	}

	srv.checkSocket(context.Background())
	srv.checkSocket(context.Background())

	if got, err := statFileID(file); err != nil || got != otherID {
		t.Fatalf("the other daemon's socket file was replaced: %v", err)
	}
	if n := strings.Count(logs.String(), "another daemon is listening on "+file); n != 1 {
		t.Fatalf("the problem was logged %d times, want once:\n%s", n, logs.String())
	}
	srv.close()
	if got, err := statFileID(file); err != nil || got != otherID {
		t.Fatalf("closing this daemon removed the other daemon's socket file: %v", err)
	}
}

// A regular file at the public path is not the daemon's. The daemon leaves it
// as it is and logs why the link is missing.
func TestRegularFileAtPublicPathIsLeftAlone(t *testing.T) {
	path := filepath.Join(shortDir(t), "daemon.sock")
	srv, logs := listenLocalLogged(t, path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv.checkSocket(context.Background())

	if data, err := os.ReadFile(path); err != nil || string(data) != "not a socket" {
		t.Fatalf("the file at the public path changed: %q, %v", data, err)
	}
	if want := "daemon socket " + path + " cannot be restored: " + path + " is neither a link nor a socket"; !strings.Contains(logs.String(), want) {
		t.Fatalf("the log does not name the problem; want %q in:\n%s", want, logs.String())
	}
}
