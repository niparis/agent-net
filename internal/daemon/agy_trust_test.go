package daemon

import "testing"

// The trust of a start outlives the daemon: a daemon started later on the same
// state directory still knows which conversation its start trusted.
func TestAgyTrustOfAConversationSurvivesARestart(t *testing.T) {
	state := t.TempDir()
	before := &Daemon{cfg: Config{StateDir: state}}
	if err := before.rememberAgyTrust("conv-1"); err != nil {
		t.Fatal(err)
	}
	after := &Daemon{cfg: Config{StateDir: state}}
	if !after.agyTrusted("conv-1") {
		t.Fatal("a restarted daemon forgot that the start trusted its folder")
	}
	if after.agyTrusted("conv-2") {
		t.Fatal("a conversation that was never trusted reads as trusted")
	}
}
