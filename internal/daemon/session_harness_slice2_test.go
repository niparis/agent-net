package daemon

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// fakeCompacter is a harness that can compact, and records what it was asked.
type fakeCompacter struct {
	recordingHarness
	compacted []string
}

func (h *fakeCompacter) compactContext(context.Context, *Daemon, autoCompactTarget) (int64, int64, string, bool, bool) {
	return 900, 1000, "fake/model", false, true
}

func (h *fakeCompacter) compact(_ context.Context, _ *Daemon, t autoCompactTarget, reason string) (bool, error) {
	h.compacted = append(h.compacted, reason)
	return true, nil
}

// stubCleaner is a launcher that answers the cleanup and resume seams itself.
type stubCleaner struct {
	refusal error
	deleted *[]string
}

func (stubCleaner) start(context.Context, *Daemon, *worker) error { return nil }
func (s stubCleaner) refuseCleanup(workerRow) error               { return s.refusal }
func (s stubCleaner) deleteSession(_ context.Context, _ *Daemon, r workerRow) error {
	*s.deleted = append(*s.deleted, r.ID)
	return nil
}
func (stubCleaner) preserveFolder() bool { return false }

func TestSessionCompacterRegistryConformance(t *testing.T) {
	for name, h := range defaultSessionHarnesses() {
		_, ok := h.(sessionCompacter)
		if want := name == "opencode" || name == "codex" || name == "pi"; ok != want {
			t.Errorf("%s implements sessionCompacter = %v, want %v", name, ok, want)
		}
	}
	fake := &fakeCompacter{}
	d := &Daemon{sessionHarnesses: map[string]sessionHarness{"fake": fake}, sessions: map[string]*localSession{}}
	d.sessions[key("fake", "native-1")] = &localSession{sessionID: "s_fake", info: protocol.SessionInfo{Harness: "fake", NativeID: "native-1", Status: "idle"}}
	targets := d.autoCompactTargets()
	if len(targets) != 1 || targets[0].compacter != sessionCompacter(fake) {
		t.Fatalf("targets = %+v, want the custom compacter selected", targets)
	}
}

func TestSessionModelProberRegistryConformance(t *testing.T) {
	for name, h := range defaultSessionHarnesses() {
		_, ok := h.(sessionModelProber)
		if want := name == "claude" || name == "codex" || name == "opencode"; ok != want {
			t.Errorf("%s implements sessionModelProber = %v, want %v", name, ok, want)
		}
	}
	for _, name := range []string{"pi", "agy"} {
		_, err := modelTestArgs(context.Background(), "bin", name, "model", "")
		if err == nil || err.Error() != "a test start is not supported for "+name {
			t.Errorf("modelTestArgs(%s) error = %v", name, err)
		}
	}

	flags, readAnswer, cleanup, err := claudeSessionHarness{}.roleProbe()
	if err != nil || !slices.Equal(flags, []string{"--output-format", "json"}) {
		t.Fatalf("claude roleProbe flags = %v, error = %v", flags, err)
	}
	if got := readAnswer([]byte(`{"type":"result","is_error":false,"result":"OK"}`)); got != "OK" {
		t.Errorf("claude answer = %q, want OK", got)
	}
	if got := readAnswer([]byte(`{"type":"result","is_error":true,"result":"OK"}`)); got != "" {
		t.Errorf("claude answer on is_error = %q, want empty", got)
	}
	cleanup()

	flags, readAnswer, cleanup, err = opencodeSessionHarness{}.roleProbe()
	if err != nil || !slices.Equal(flags, []string{"--standalone", "--format", "json"}) {
		t.Fatalf("opencode roleProbe flags = %v, error = %v", flags, err)
	}
	if got := readAnswer([]byte("{\"type\":\"text\",\"part\":{\"text\":\"O\"}}\n{\"type\":\"text\",\"part\":{\"text\":\"K\"}}\n")); got != "OK" {
		t.Errorf("opencode answer = %q, want OK", got)
	}
	cleanup()

	flags, readAnswer, cleanup, err = codexSessionHarness{}.roleProbe()
	if err != nil || len(flags) != 2 || flags[0] != "--output-last-message" {
		t.Fatalf("codex roleProbe flags = %v, error = %v", flags, err)
	}
	if err := os.WriteFile(flags[1], []byte("OK"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := readAnswer(nil); got != "OK" {
		t.Errorf("codex answer = %q, want OK", got)
	}
	cleanup()
	if _, err := os.Stat(flags[1]); !os.IsNotExist(err) {
		t.Errorf("codex answer file survives cleanup: %v", err)
	}
}

func TestWorkerLauncherCleanupAndResumeRegistryConformance(t *testing.T) {
	for name, ln := range defaultLaunchers() {
		_, cleaner := ln.(sessionCleaner)
		if want := name == "codex" || name == "opencode"; cleaner != want {
			t.Errorf("%s implements sessionCleaner = %v, want %v", name, cleaner, want)
		}
		_, refuser := ln.(resumeRefuser)
		if want := name == "pi"; refuser != want {
			t.Errorf("%s implements resumeRefuser = %v, want %v", name, refuser, want)
		}
	}
	if got := (piLauncher{}).cannotResumeReason(); got != cannotResumeReason("pi") {
		t.Errorf("pi refusal = %q, want %q", got, cannotResumeReason("pi"))
	}
	codex := codexLauncher{}
	if codex.preserveFolder() {
		t.Error("codex preserves its folder, want it removed")
	}
	if err := codex.refuseCleanup(workerRow{ID: "w_codex", Harness: "codex", NativeID: "not-a-uuid", EndedReason: "done"}); err == nil || err.Error() != "invalid worker thread ID: invalid UUID length: 10" {
		t.Errorf("codex refusal = %v", err)
	}
	if !(opencodeLauncher{}).preserveFolder() {
		t.Error("opencode does not preserve its folder")
	}

	bare := &Daemon{}
	if _, ok := bare.launcherFor("codex").(sessionCleaner); !ok {
		t.Error("a bare daemon does not resolve the codex cleaner")
	}

	var deleted []string
	stub := stubCleaner{deleted: &deleted}
	d := &Daemon{launchers: map[string]launcher{"stub": stub}}
	r := workerRow{ID: "w_stub", Harness: "stub", NativeID: "native", EndedReason: "done"}
	stub.refusal = workerSessionSafetyError("stub refusal")
	d.launchers["stub"] = stub
	if err := d.workerSessionRefusal(r); err == nil || err.Error() != "stub refusal" {
		t.Errorf("refusal = %v, want the stub's refusal", err)
	}
	stub.refusal = nil
	d.launchers["stub"] = stub
	if err := d.deleteWorkerHarnessSession(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(deleted, []string{"w_stub"}) {
		t.Errorf("deleted = %v, want the stub to delete w_stub", deleted)
	}
}
