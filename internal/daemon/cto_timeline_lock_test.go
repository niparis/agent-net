package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func waitWithin(t *testing.T, label string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("%s blocked for more than 1500ms", label)
	}
}

func openFIFOWriter(t *testing.T, path string) (entered <-chan struct{}, closeWriter func()) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	ch := make(chan struct{})
	wCh := make(chan *os.File, 1)
	go func() {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		wCh <- f
		close(ch)
	}()
	return ch, func() {
		select {
		case f := <-wCh:
			_ = f.Close()
		default:
			// Unblock O_WRONLY if no reader ever arrived.
			if r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = r.Close()
			}
			select {
			case f := <-wCh:
				_ = f.Close()
			case <-time.After(time.Second):
			}
		}
	}
}

func TestClaudeJobFileBlockDoesNotBlockOtherHarnessOrStop(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	d := n.d
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	writeCTOSessionFile(t, d, child.Process.Pid, "ses_block", "job_block", nil)
	d.cto.mu.Lock()
	d.claudeCTOJobID, d.claudeCTOPID = "job_block", child.Process.Pid
	d.setClaudeCTONative("ses_block")
	d.cto.mu.Unlock()
	t.Cleanup(func() {
		d.cto.mu.Lock()
		d.releaseClaudeCTOLocked()
		d.cto.mu.Unlock()
	})

	statePath := filepath.Join(filepath.Dir(d.cfg.ClaudeSessionsDir), "jobs", "job_block", "state.json")
	entered, closeWriter := openFIFOWriter(t, statePath)
	defer closeWriter()

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.ctoRunning()
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("ctoRunning did not reach state.json read")
	}

	ctx := context.Background()
	waitWithin(t, "codex timeline during claude job read", func() { _, _ = d.codexCTOEvents(ctx, 0) })
	waitWithin(t, "owner stop during claude job read", func() { _, _ = d.stopCTOSession(ctx) })

	// Removed first, so a later discovery pass does not open a FIFO that no
	// one writes.
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	closeWriter()
	<-done
}

func TestClaudeTranscriptReadDoesNotBlockPresenceOtherHarnessOrStop(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	d := n.d
	if err := d.setCTOConversation("claude", "ses_block"); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(filepath.Dir(d.cfg.ClaudeSessionsDir), "projects", "proj1", "ses_block.jsonl")
	entered, closeWriter := openFIFOWriter(t, transcriptPath)
	defer closeWriter()

	ctx := context.Background()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = (claudeCTOHarness{}).events(ctx, d, 0)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("claude events did not reach transcript read")
	}

	waitWithin(t, "presence during claude transcript read", func() { d.ctoRunning() })
	waitWithin(t, "codex timeline during claude transcript read", func() { _, _ = d.codexCTOEvents(ctx, 0) })
	waitWithin(t, "owner stop during claude transcript read", func() { _, _ = d.stopCTOSession(ctx) })

	closeWriter()
	<-done
}
