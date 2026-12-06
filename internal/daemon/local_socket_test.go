package daemon

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The daemon listens in a folder of its own, and the public path is a link to
// it. That folder holds only the socket, so a sandbox that binds it exposes
// nothing else, and the new socket a restarted daemon creates there replaces
// the old one for every client.
func TestDaemonSocketLivesInItsOwnFolder(t *testing.T) {
	path := filepath.Join(shortDir(t), "daemon.sock")
	srv, err := listenLocal(&Daemon{}, path)
	if err != nil {
		t.Fatal(err)
	}
	open := srv
	t.Cleanup(func() { open.close() })

	target, err := os.Readlink(path)
	if err != nil {
		t.Fatalf("the public socket path is not a link: %v", err)
	}
	if want := filepath.Join("sock", "daemon.sock"); target != want {
		t.Fatalf("the link points at %q, want %q", target, want)
	}
	entries, err := os.ReadDir(socketDir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "daemon.sock" {
		t.Fatalf("the socket folder holds %v, want only daemon.sock", entries)
	}

	dial := func() {
		t.Helper()
		c, err := net.Dial("unix", path)
		if err != nil {
			t.Fatalf("a client cannot reach the public path: %v", err)
		}
		c.Close()
	}
	dial()

	// A restart removes the socket and creates a new one at the same path.
	srv.close()
	srv, err = listenLocal(&Daemon{}, path)
	if err != nil {
		t.Fatal(err)
	}
	open = srv
	dial()
}

// helloReaches reports whether a new client gets a hello reply on the socket
// at path. It is the check a new worker session makes first.
func helloReaches(path string) bool {
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	line, _ := json.Marshal(map[string]any{"id": "1", "method": "hello", "params": map[string]any{"client": "pi", "harness": "pi", "native_id": "probe", "cwd": "/work/probe", "status": "idle"}})
	if _, err := c.Write(append(line, '\n')); err != nil {
		return false
	}
	sc := bufio.NewScanner(c)
	if !sc.Scan() {
		return false
	}
	var reply struct {
		Result struct {
			SessionID string `json:"session_id"`
		} `json:"result"`
	}
	return json.Unmarshal(sc.Bytes(), &reply) == nil && reply.Result.SessionID != ""
}

// A cleaner can remove the socket file under a running daemon. New clients then
// cannot reach it, and the daemon says nothing. The daemon listens again on the
// same path and logs it. A client connected before the removal keeps working.
func TestDaemonListensAgainWhenItsSocketFileIsRemoved(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	kept, _ := helloPi(t, n, "kept", "/work/kept", false)

	if err := os.Remove(socketFile(n.sock)); err != nil {
		t.Fatal(err)
	}
	want := "daemon socket " + n.sock + " was removed; listening again"
	eventually(t, "a new client gets a hello reply, and the log names the path", func() bool {
		return strings.Contains(n.logs.String(), want) && helloReaches(n.sock)
	})
	kept.mustCall("list", map[string]any{"online_only": true})
}

// A cleaner that removes the folder of the socket removes the link and the
// socket folder with it. The daemon makes the folders, the socket and the link
// again, and the socket folder gets its mode back.
func TestDaemonListensAgainWhenItsFolderIsRemoved(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})

	if err := os.RemoveAll(filepath.Dir(n.sock)); err != nil {
		t.Fatal(err)
	}
	want := "daemon socket " + n.sock + " was removed; listening again"
	eventually(t, "a new client gets a hello reply after the folder is back", func() bool {
		return strings.Contains(n.logs.String(), want) && helloReaches(n.sock)
	})
	fi, err := os.Stat(socketDir(n.sock))
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o700 {
		t.Fatalf("the socket folder mode is %v, want 0700", mode)
	}
}
