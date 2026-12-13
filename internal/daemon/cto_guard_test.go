package daemon

import (
	"os"
	"testing"
	"time"
)

// Guard for tier 3 #15, which moves the CTO's private runtime onto a managed
// session. It drives the socket and reads the gateway store. The one daemon
// read it makes is marked where it is, so a slice that changes the CTO's
// internals can keep the rest as it is.

// What the owner types in the CTO box is kept for the quote check, and a quote
// of it is found in the gateway's owner-words store, named to the CTO's session.
// A quote he never typed is not found.
func TestCTOGuardOwnerTypedWordsAreFoundAfterwards(t *testing.T) {
	withFakeOpenCodeRouteSets(t, testCTOGuardOwnerTypedWordsAreFoundAfterwards)
}

func testCTOGuardOwnerTypedWordsAreFoundAfterwards(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{detect: fakeInventory, interval: time.Hour, cfg: func(c *Config) { c.HarnessPaths = map[string]string{"opencode": os.Args[0]} }})
	cli := cliClient(t, n)
	const quote = "fix the login page first"
	cli.mustCall("cto_send", map[string]string{"text": "please " + quote + " now"})

	eventually(t, "the gateway keeps the owner's words", func() bool {
		found, err := g.gw.Store().FindOwnerWords(quote)
		return err == nil && found.Found
	})
	found, err := g.gw.Store().FindOwnerWords(quote)
	if err != nil {
		t.Fatal(err)
	}
	// The gateway store has no CTO marker, so the CTO's session id comes from
	// the daemon. It is the one read here that is not a public path.
	if cto := n.d.ctoSessionID(); cto == "" || found.Session != cto {
		t.Fatalf("the owner's words are named to session %q, want the CTO's %q", found.Session, cto)
	}
	if none, err := g.gw.Store().FindOwnerWords("an opus worker on the mac"); err != nil || none.Found {
		t.Fatalf("a quote he never typed was found: %+v %v", none, err)
	}
}
