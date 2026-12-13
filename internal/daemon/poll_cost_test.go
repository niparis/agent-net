package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Every session_enter and session_text asks for the CTO session ID, so it must
// not take the daemon's one database connection each time.
func TestCTOSessionIDCachedAvoidsDB(t *testing.T) {
	open := func() *Daemon {
		st, err := openState(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.db.Close() })
		return &Daemon{st: st}
	}

	d := open()
	if err := d.storeCTOSessionID("s_cto"); err != nil {
		t.Fatal(err)
	}
	if got := d.ctoSessionID(); got != "s_cto" {
		t.Fatalf("id = %q", got)
	}
	if err := d.st.db.Close(); err != nil {
		t.Fatal(err)
	}
	if got := d.ctoSessionID(); got != "s_cto" {
		t.Fatalf("with the database closed, id = %q", got)
	}

	// A machine with no CTO remembers that too. A row written behind the
	// cache's back proves the second call did not read the table.
	d = open()
	if got := d.ctoSessionID(); got != "" {
		t.Fatalf("id = %q on a fresh database", got)
	}
	if _, err := d.st.db.Exec(`INSERT INTO cto_network(id,session_id) VALUES(1,'s_behind')`); err != nil {
		t.Fatal(err)
	}
	if got := d.ctoSessionID(); got != "" {
		t.Fatalf("the empty answer was not kept: %q", got)
	}
	if err := d.storeCTOSessionID("s_new"); err != nil {
		t.Fatal(err)
	}
	if got := d.ctoSessionID(); got != "s_new" {
		t.Fatalf("id after a save = %q", got)
	}
}

// The TUI polls the CTO timeline. One read asks the gateway for the settings once.
func TestCTOEventsFetchesSettingsOnce(t *testing.T) {
	var reads atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/cto-settings" {
			reads.Add(1)
			w.Write([]byte(`{"harness":"claude","model":"claude-x"}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(gateway.Close)
	state := t.TempDir()
	d, err := New(Config{StateDir: state, SocketPath: filepath.Join(state, "unused.sock"), ClaudeSessionsDir: filepath.Join(t.TempDir(), "sessions"),
		GatewayURL: gateway.URL, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)

	out, err := d.ctoEvents(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.Model != "claude-x" {
		t.Fatalf("model = %q", out.Model)
	}
	if n := reads.Load(); n != 1 {
		t.Fatalf("settings were fetched %d times", n)
	}
}

// Cleaning masks secrets with regular expressions, so entries that the limit
// drops must not be cleaned at all. Their allocations would show it.
func TestSanitizePageSlicesBeforeCleaning(t *testing.T) {
	const limit, dropped = 10, 1000
	entry := func(cursor string) protocol.TextEntry {
		return protocol.TextEntry{Cursor: cursor, Role: protocol.RoleAssistant, Text: "token=abc123\x07 " + strings.Repeat("x", 100)}
	}
	var kept []protocol.TextEntry
	for range limit {
		kept = append(kept, entry("new"))
	}
	var all []protocol.TextEntry
	for range dropped {
		all = append(all, entry("old"))
	}
	all = append(all, kept...)
	q := protocol.TextQuery{Limit: limit}

	page := sanitizePage(protocol.TextPage{Entries: all}, q)
	if len(page.Entries) != limit || page.Entries[0].Cursor != "new" || page.Older != "new" {
		t.Fatalf("page = %d entries, older %q", len(page.Entries), page.Older)
	}
	if strings.Contains(page.Entries[0].Text, "abc123") || strings.Contains(page.Entries[0].Text, "\x07") {
		t.Fatalf("a kept entry was not cleaned: %q", page.Entries[0].Text)
	}
	allocs := func(entries []protocol.TextEntry) float64 {
		return testing.AllocsPerRun(20, func() { sanitizePage(protocol.TextPage{Entries: entries}, q) })
	}
	// The slack covers the regexp pools; cleaning the dropped entries costs
	// at least one allocation each.
	if few, many := allocs(kept), allocs(all); many-few > dropped/2 {
		t.Fatalf("%d dropped entries cost %.0f more allocations", dropped, many-few)
	}
}
