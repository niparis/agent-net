// Package testsock lets a test that needs a unix socket skip itself in a
// sandbox that blocks unix sockets, and gives it a socket path short enough for
// the platform's limit. It is imported by tests only.
package testsock

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// LogEnv names a file that gets one line per skipped test. The script counts
// the lines, so a skip is never silent. It is optional.
const LogEnv = "AGENT_NET_NO_UNIX_SOCKETS_LOG"

// Env is set to 1 by scripts/test-changed.sh when its probe found that this
// sandbox cannot create a unix socket.
const Env = "AGENT_NET_NO_UNIX_SOCKETS"

// Reason is the skip message, and the text the script counts.
const Reason = "unix sockets are blocked in this sandbox; the merge queue CI runs this test (decision 0164)"

// maxPath is the longest bindable unix socket path on macOS: sockaddr_un.sun_path
// is 104 bytes including the trailing NUL. Linux allows a few more bytes, so a
// path under this limit works on both.
const maxPath = 103

// socketNameRoom is the room Dir keeps for the socket's own name. The longest
// name a test gives a socket is the fake Claude inbox, "fc-" plus 8 hex digits
// plus ".sock", which is 16 bytes.
const socketNameRoom = 17

// roots are the folders Dir tries, shortest first. /tmp is short and usually
// writable. A worker's sandbox blocks /tmp and its TMPDIR is long, so the cache
// folder is tried too; it is shorter than the worker TMPDIR. Tests replace this
// to force a folder.
var roots = shortRoots()

func shortRoots() []string {
	cands := []string{"/tmp"}
	if dir := os.TempDir(); dir != "" {
		cands = append(cands, dir)
	}
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		cands = append(cands, dir)
	}
	sort.Slice(cands, func(i, j int) bool { return len(cands[i]) < len(cands[j]) })
	seen := map[string]bool{}
	out := cands[:0]
	for _, dir := range cands {
		if !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
	}
	return out
}

// Skip skips the test when Env is 1. Without Env it does nothing, so a real
// socket failure on a normal machine still fails the test.
func Skip(t testing.TB) {
	t.Helper()
	if os.Getenv(Env) != "1" {
		return
	}
	if path := os.Getenv(LogEnv); path != "" {
		// One short append per skip is atomic, so parallel tests and several
		// test binaries can share the file. A log error must not fail the test.
		if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.WriteString(t.Name() + "\n")
			f.Close()
		}
	}
	t.Skip(Reason)
}

// Dir returns a new short temp dir for unix sockets, removed after the test.
// A unix socket path is limited to 104 bytes on macOS including the NUL, and
// t.TempDir puts the test name in the path, so a socket under it can be too
// long. A worker's TMPDIR can be long too, so the folder goes under /tmp when
// that can be written.
func Dir(t testing.TB) string {
	t.Helper()
	d, err := dir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// Path returns a socket path named name in a new short temp dir.
func Path(t testing.TB, name string) string {
	t.Helper()
	return filepath.Join(Dir(t), name)
}

// dir makes the shortest folder it can. The name is short enough to leave
// socketNameRoom bytes for the socket name, which keeps the fake harness
// sockets inside the limit as well.
func dir() (string, error) {
	var firstErr error
	for _, base := range roots {
		nameLen := maxPath - len(base) - 1 - socketNameRoom
		switch {
		case nameLen > 9:
			nameLen = 9
		case nameLen < 3:
			// Even a folder this long may not fit a socket name; try it before
			// the next base, and let its error say why.
			nameLen = 3
		}
		d, err := mkShort(base, nameLen)
		if err == nil {
			return d, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = errors.New("no temp folder for unix sockets")
	}
	return "", fmt.Errorf("no short temp folder for unix sockets: %w", firstErr)
}

// mkShort makes a folder in base whose name is n bytes, starting with "s".
// os.MkdirTemp always adds ten digits, which is too long when TMPDIR is long.
func mkShort(base string, n int) (string, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	raw := make([]byte, (n)/2+1)
	for i := 0; i < 100; i++ {
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		name := ("s" + hex.EncodeToString(raw))[:n]
		dir := filepath.Join(base, name)
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("no free folder name in %s", base)
}
