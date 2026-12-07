package protocol

import "testing"

// A Claude session with a background task is idle, not exited. Readers must
// not get the bare word "shell", which reads like a session that quit.
func TestShellStatusReadsAsIdleWithBackgroundTask(t *testing.T) {
	status, background := ReadStatus("shell")
	if status != "idle" || !background {
		t.Fatalf("ReadStatus(shell) = %q, %v; want idle, true", status, background)
	}
	if got := StatusText("shell"); got != "idle, background task" {
		t.Fatalf("StatusText(shell) = %q", got)
	}
}

func TestOtherStatusesReadUnchanged(t *testing.T) {
	for _, stored := range []string{"idle", "busy", "exited", "unknown", StatusDormant} {
		status, background := ReadStatus(stored)
		if status != stored || background {
			t.Errorf("ReadStatus(%s) = %q, %v", stored, status, background)
		}
		if got := StatusText(stored); got != stored {
			t.Errorf("StatusText(%s) = %q", stored, got)
		}
	}
}
