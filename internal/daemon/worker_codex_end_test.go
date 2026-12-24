package daemon

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// storeSessionIDRacing stores a gateway ID in ls the way pushSessionMode does,
// under d.mu, from another goroutine. The caller reads the session while the
// store is in flight. A read that does not hold d.mu is reported by -race when
// the store lands after it. The returned func waits for the store.
func storeSessionIDRacing(d *Daemon, ls *localSession) func() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.mu.Lock()
		ls.sessionID = "s_race"
		d.mu.Unlock()
	}()
	return wg.Wait
}

// TestCodexEndRacesSessionPush ends a Codex worker while a session report
// stores the session's gateway ID. The end reads that ID to take the session
// offline, so the read must hold d.mu like the write does.
func TestCodexEndRacesSessionPush(t *testing.T) {
	d := &Daemon{
		cfg: Config{testGatewayCall: func(context.Context, string, any) (json.RawMessage, bool, error) {
			return nil, true, nil
		}},
		sessions: map[string]*localSession{},
	}
	const native = "thread-end-race"
	k := key("codex", native)
	for range 200 {
		ls := &localSession{info: protocol.SessionInfo{Harness: "codex", NativeID: native}}
		d.mu.Lock()
		d.sessions[k] = ls
		d.mu.Unlock()
		wait := storeSessionIDRacing(d, ls)
		codexLauncher{}.end(d, &worker{nativeID: native})
		wait()
		d.mu.Lock()
		_, still := d.sessions[k]
		d.mu.Unlock()
		if still {
			t.Fatal("end left the session in the registry")
		}
	}
}

// TestSessionWaitRacesSessionPush reads a session's wait while a session report
// stores its gateway ID. The wait lookup takes the ID from the session, so the
// read must hold d.mu like the write does.
func TestSessionWaitRacesSessionPush(t *testing.T) {
	d := &Daemon{sessions: map[string]*localSession{}}
	ls := &localSession{info: protocol.SessionInfo{Harness: "codex", NativeID: "thread-wait-race"}}
	for range 200 {
		wait := storeSessionIDRacing(d, ls)
		d.sessionWait(ls)
		wait()
	}
}
