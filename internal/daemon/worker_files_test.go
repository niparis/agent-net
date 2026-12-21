package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestWorkerHandbackFilesAcrossNodes(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, func(c *Config) { c.Files.Home = t.TempDir() })
	remote := &fakeAdapter{harness: "fake"}
	b := startNode(t, g, nodeOpts{adapter: remote, cfg: func(c *Config) {
		c.Files.Home = t.TempDir()
		c.Files.Poll, c.Files.PollMax = 20*time.Millisecond, 50*time.Millisecond
	}})
	remote.setSessions(protocol.SessionInfo{Harness: "fake", NativeID: "caller", PID: 1, Cwd: t.TempDir(), Status: "idle"})
	var caller string
	eventually(t, "remote caller", func() bool { caller = remote.host.SessionID("fake", "caller"); return caller != "" })
	repo := newRepo(t, "shop")
	a.register(t, repo)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(30*time.Second))
	defer cancel()
	res, err := b.d.workerStartCall(ctx, caller, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "FAKE:ignore wait", Isolation: protocol.IsolationWorktree}, false, "")
	if err != nil {
		t.Fatalf("remote worker start: %v", err)
	}
	eventually(t, "remote worker ready", func() bool {
		w := a.d.workerBySession(res.SessionID)
		if w == nil {
			return false
		}
		a.d.wmu.Lock()
		defer a.d.wmu.Unlock()
		return w.owner == caller && w.taskMsg != "" && w.startDone != nil && isClosed(w.startDone)
	})
	inside := writeTestFile(t, filepath.Join(res.Worktree, "result.txt"), []byte("worker result\n"))
	// Ordinary Go code with a key= in its SQL is sent, not refused as a secret.
	code := writeTestFile(t, filepath.Join(res.Worktree, "lead_route.go"), []byte("package gateway\n\n"+leadRouteLine+"\n"))
	outside := writeTestFile(t, filepath.Join(t.TempDir(), "outside.txt"), []byte("outside\n"))
	link := filepath.Join(res.Worktree, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	secret := writeTestFile(t, filepath.Join(res.Worktree, "secret.txt"), []byte("OPENAI=sk-"+strings.Repeat("a1", 12)+"\n"))
	for _, p := range []string{outside, link, secret} {
		if _, err := a.d.handback(ctx, res.SessionID, protocol.WorkerHandbackRequest{Report: "done", Files: []string{p}}); err == nil {
			t.Errorf("handback accepted outside path %s", p)
		}
	}
	out, err := a.d.handback(ctx, res.SessionID, protocol.WorkerHandbackRequest{Report: "the report", Status: protocol.StatusBlocked, Files: []string{code}, VisualEvidence: protocol.VisualEvidence{UserVisible: "yes", ProofUnavailable: "resize region could not be captured", VisualProof: []protocol.VisualProof{{File: inside, Caption: "open at 120x34"}}}})
	if err != nil {
		t.Fatalf("handback: %v", err)
	}
	if out.Sent == nil || len(out.Sent.Files) != 2 {
		t.Fatalf("handback result: %+v", out)
	}
	if !strings.Contains(out.Sent.Body, "open at 120x34") {
		t.Fatal("proof caption missing")
	}
	proofFound := false
	for _, f := range out.Sent.Files {
		if f.VisualProof {
			proofFound = true
		}
	}
	if !proofFound {
		t.Fatal("proof frame not marked in manifest")
	}
	msgID := out.Sent.ID
	dest := filepath.Join(b.cfg.StateDir, "inbox", caller, msgID, "result.txt")
	codeDest := filepath.Join(b.cfg.StateDir, "inbox", caller, msgID, "lead_route.go")
	eventually(t, "caller receives notice with file", func() bool {
		for _, m := range remote.delivered() {
			if m.ID == msgID && strings.Contains(m.Body, "the report") && strings.Contains(m.Body, filepath.Dir(dest)) {
				return true
			}
		}
		return false
	})
	if got := string(mustReadFile(t, dest)); got != "worker result\n" {
		t.Fatalf("file contents = %q", got)
	}
	if got := string(mustReadFile(t, codeDest)); got != "package gateway\n\n"+leadRouteLine+"\n" {
		t.Fatalf("code file contents = %q", got)
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestWorkerHandbackFilesRequireWorktree(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, func(c *Config) { c.Files.Home = t.TempDir() })
	repo := newRepo(t, "shop")
	a.register(t, repo)
	res := a.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "FAKE:ignore wait", Isolation: protocol.IsolationNone})
	file := filepath.Join(repo, "README.md")
	_, err := a.d.handback(context.Background(), res.SessionID, protocol.WorkerHandbackRequest{Report: "done", Files: []string{file}})
	if err == nil || !strings.Contains(err.Error(), "worktree") {
		t.Fatalf("handback without worktree: %v", err)
	}
}

func TestWorkerNoticeMissingFilesDeliversReport(t *testing.T) {
	n := startFilesNet(t, filesNetOpts{layout: "darwin", wait: 200 * time.Millisecond})
	paths := []string{
		writeTestFile(t, filepath.Join(n.project, "arrived.txt"), []byte("present")),
		writeTestFile(t, filepath.Join(n.project, "missing.txt"), []byte("missing")),
	}
	out, err := PrepareFiles(paths, FileRules{Roots: []string{n.project}, Home: n.senderHome}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer out.Remove()
	m := protocol.Message{ID: "m_timeout", From: n.alice, To: n.bob, Type: protocol.TypeReply,
		FromWorker: true, Body: "[agent-net worker notice]\nstatus: done\nreport text", Files: out.Manifest(),
		CreatedAt: time.Now().Add(-3 * time.Minute), ExpiresAt: time.Now().Add(time.Hour)}
	dir := n.b.d.fileInboxDir(m.To, m.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "arrived.txt"), []byte("present"), 0600); err != nil {
		t.Fatal(err)
	}
	n.b.d.collectThenDeliver(context.Background(), m)
	eventually(t, "worker notice delivered with missing files", func() bool {
		for _, got := range n.fb.delivered() {
			if got.ID == m.ID {
				if !strings.Contains(got.Body, "files missing: missing.txt, transfer did not finish") || !strings.Contains(got.Body, "report text") || !strings.Contains(got.Body, "arrived.txt") {
					t.Errorf("incomplete notice: %s", got.Body)
				}
				return true
			}
		}
		return false
	})
}

func TestWorkerNoticeNotPushedInStatus(t *testing.T) {
	n, f := startDeliveryNode(t)
	f.answer("msg.send", func(raw json.RawMessage) (any, error) {
		return map[string]any{"message": protocol.Message{ID: "m_notice"}}, nil
	})
	repo, wt := deliveryWorktree(t)
	if err := os.WriteFile(filepath.Join(wt, "uncommitted.txt"), []byte("work"), 0600); err != nil {
		t.Fatal(err)
	}
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return protocol.DeliveryNeedsPushResult{NeedsPush: true}, nil
	})
	f.answer(protocol.FrameChangeSubmit, func(json.RawMessage) (any, error) {
		return nil, errors.New("record unavailable")
	})
	w := &worker{id: "w_dirty", sessionID: "s_worker", owner: "s_owner", worktree: wt, branch: "feat/x", base: gitHead(t, repo, "main"), project: "demo"}
	_, problem := n.d.recordHandbackChange(context.Background(), w, nil)
	if !strings.Contains(problem, handbackUncommittedPushProblem) || !strings.Contains(problem, "record unavailable") {
		t.Fatalf("record problem does not preserve both errors: %q", problem)
	}
	_, err := n.d.sendNoticeToKey(context.Background(), w, protocol.WorkerNotice{Status: protocol.StatusDone, Worktree: "/worktree", DeliveryError: problem}, "report", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	frames := f.frames("msg.send")
	if len(frames) != 1 {
		t.Fatalf("messages: %d", len(frames))
	}
	var msg protocol.MsgSend
	if err := json.Unmarshal(frames[0], &msg); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(msg.Body, "[agent-net worker notice]\nstatus: done, NOT PUSHED: uncommitted changes in the worktree\n") {
		t.Errorf("status line: %s", msg.Body)
	}
}

func TestWorkerNoticeFileDeadline(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m := protocol.Message{FromWorker: true, Body: "[agent-net worker notice]\nstatus: done\n", CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour)}
	if got, want := fileWaitDeadline(m, FileConfig{}, now), now.Add(time.Minute); !got.Equal(want) {
		t.Fatalf("deadline = %s, want %s", got, want)
	}
	m.CreatedAt = now.Add(-3 * time.Minute)
	// A notice that reaches this daemon long after it was stored still gets
	// a short look, because its files wait for the normal file retention.
	if got, want := fileWaitDeadline(m, FileConfig{}, now), now.Add(workerNoticeFileLook); !got.Equal(want) {
		t.Fatalf("replayed notice deadline = %s, want %s", got, want)
	}
	m.FromWorker = false
	m.FromHarness, m.FromName = "fake", "peer"
	if got := fileWaitDeadline(m, FileConfig{}, now); !got.Equal(m.ExpiresAt) {
		t.Fatalf("ordinary message deadline = %s, want expiry %s", got, m.ExpiresAt)
	}
	m.FromWorker = true
	m.CreatedAt = now
	if got, want := fileWaitDeadline(m, FileConfig{Wait: time.Second}, now), now.Add(time.Second); !got.Equal(want) {
		t.Fatalf("configured shorter wait = %s, want %s", got, want)
	}
}

func TestLocalFileOfferCanBeRetried(t *testing.T) {
	root := t.TempDir()
	file := writeTestFile(t, filepath.Join(root, "file.txt"), []byte("file data"))
	out, err := PrepareFiles([]string{file}, FileRules{Roots: []string{root}, Home: t.TempDir()}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer out.Remove()
	d := &Daemon{cfg: Config{StateDir: t.TempDir()}}
	for i := 0; i < 2; i++ {
		if _, err := d.pushFile(context.Background(), "m_test", out.Files[0], FilePathLocal, "", "", ""); err != nil {
			t.Fatalf("offer %d: %v", i+1, err)
		}
	}
	if err := os.Remove(filepath.Join(d.cfg.StateDir, fileLocalFolder, protocol.TaildropName("m_test", out.Files[0].Entry))); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pushFile(context.Background(), "m_test", out.Files[0], FilePathLocal, "", "", ""); err != nil {
		t.Fatalf("offer after collection: %v", err)
	}
}

func workerNoticeGatewayDelivery(t *testing.T, failAll bool) (protocol.Message, *node, string) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testGatewayCall = func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ == "xfer.begin" && (failAll || strings.HasSuffix(params.(protocol.TransferBegin).Name, "-missing.txt")) {
				return nil, true, errors.New("test transfer unavailable")
			}
			return nil, false, nil
		}
	})
	remote := &fakeAdapter{harness: "fake"}
	b := startNode(t, g, nodeOpts{adapter: remote, cfg: func(c *Config) {
		c.Files.Wait = 200 * time.Millisecond
		if !failAll {
			c.Files.Wait = 2 * time.Second
		}
		c.Files.Poll, c.Files.PollMax = 20*time.Millisecond, 50*time.Millisecond
	}})
	remote.setSessions(protocol.SessionInfo{Harness: "fake", NativeID: "caller", PID: 1, Cwd: t.TempDir(), Status: "idle"})
	var caller string
	eventually(t, "remote caller", func() bool { caller = remote.host.SessionID("fake", "caller"); return caller != "" })
	a.register(t, newRepo(t, "shop"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res, err := b.d.workerStartCall(ctx, caller, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "FAKE:ignore wait", Isolation: protocol.IsolationWorktree}, false, "")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "worker ready", func() bool {
		w := a.d.workerBySession(res.SessionID)
		if w == nil {
			return false
		}
		a.d.wmu.Lock()
		defer a.d.wmu.Unlock()
		return w.taskMsg != "" && w.startDone != nil && isClosed(w.startDone)
	})
	file := writeTestFile(t, filepath.Join(res.Worktree, "missing.txt"), []byte("file data"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.d.handback(ctx, res.SessionID, protocol.WorkerHandbackRequest{Report: "the report", Status: protocol.StatusBlocked, Files: []string{file}})
	}()
	var notice protocol.Message
	eventually(t, "worker report without missing file", func() bool {
		for _, m := range remote.delivered() {
			if m.From == res.SessionID && strings.Contains(m.Body, "the report") {
				notice = m
				return true
			}
		}
		return false
	})
	eventually(t, "gateway records notice delivery", func() bool {
		m, ok, err := g.gw.Store().Message(notice.ID)
		return err == nil && ok && m.State == protocol.StateDelivered
	})
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handback did not stop after cancellation")
	}
	return notice, b, caller
}

func TestWorkerNoticeMissingFilesGatewayDelivery(t *testing.T) {
	notice, _, _ := workerNoticeGatewayDelivery(t, true)
	if !strings.Contains(notice.Body, "files missing: missing.txt, diff.patch, transfer did not finish") {
		t.Fatalf("notice: %s", notice.Body)
	}
}

func TestWorkerNoticeDiffSurvivesOtherFileFailure(t *testing.T) {
	notice, b, caller := workerNoticeGatewayDelivery(t, false)
	if !strings.Contains(notice.Body, "files missing: missing.txt, transfer did not finish") {
		t.Fatalf("notice: %s", notice.Body)
	}
	patch, err := os.ReadFile(filepath.Join(b.cfg.StateDir, "inbox", caller, notice.ID, "diff.patch"))
	if err != nil || !strings.Contains(string(patch), "+file data") {
		t.Fatalf("diff.patch: %q, %v", patch, err)
	}
}

func TestOrphanedWorkerNoticeFileDeadline(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	// The gateway deletes old worker sessions while keeping their messages.
	// On replay, the left join no longer marks the sender as a worker.
	m := protocol.Message{Body: "[agent-net worker notice]\nstatus: done\nreport", CreatedAt: now.Add(-3 * time.Minute), ExpiresAt: now.Add(time.Hour)}
	if got, want := fileWaitDeadline(m, FileConfig{}, now), now.Add(workerNoticeFileLook); !got.Equal(want) {
		t.Fatalf("orphaned worker notice deadline = %s, want %s", got, want)
	}
}

// A caller that was offline longer than workerNoticeFileWait gets the notice
// replayed after the wait is over. The files staged on this machine must still
// come with it (the local handoff keeps them for the file retention).
func TestWorkerNoticeLateReplayStillGetsLocalFiles(t *testing.T) {
	n := startFilesNet(t, filesNetOpts{layout: "darwin", wait: 5 * time.Second})
	paths := []string{
		writeTestFile(t, filepath.Join(n.project, "one.txt"), []byte("first")),
		writeTestFile(t, filepath.Join(n.project, "two.txt"), []byte("second")),
	}
	out, err := PrepareFiles(paths, FileRules{Roots: []string{n.project}, Home: n.senderHome}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer out.Remove()
	m := protocol.Message{ID: "m_late", From: n.alice, To: n.bob, Type: protocol.TypeReply,
		FromWorker: true, Body: "[agent-net worker notice]\nstatus: done\nreport text", Files: out.Manifest(),
		CreatedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(time.Hour)}
	for _, f := range out.Files {
		if _, err := n.b.d.pushFile(context.Background(), m.ID, f, FilePathLocal, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	n.b.d.collectThenDeliver(context.Background(), m)
	eventually(t, "late worker notice delivered with its files", func() bool {
		for _, got := range n.fb.delivered() {
			if got.ID == m.ID {
				if strings.Contains(got.Body, "files missing") || !strings.Contains(got.Body, "one.txt") || !strings.Contains(got.Body, "two.txt") {
					t.Errorf("notice lost its files: %s", got.Body)
				}
				return true
			}
		}
		return false
	})
	if b, err := os.ReadFile(filepath.Join(n.b.d.fileInboxDir(m.To, m.ID), "two.txt")); err != nil || string(b) != "second" {
		t.Fatalf("two.txt in the inbox: %q, %v", b, err)
	}
}

func remoteDiffRig(t *testing.T, isolations ...string) (*workerNode, *node, string, *protocol.WorkerStartResult, context.Context) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, func(c *Config) { c.Files.Home = t.TempDir() })
	remote := &fakeAdapter{harness: "fake"}
	b := startNode(t, g, nodeOpts{adapter: remote, cfg: func(c *Config) {
		c.Files.Home = t.TempDir()
		// The notice reaches b before its files finish uploading. Poll like the
		// other file tests, not on the 2s-to-30s production backoff.
		c.Files.Poll, c.Files.PollMax = 20*time.Millisecond, 50*time.Millisecond
	}})
	remote.setSessions(protocol.SessionInfo{Harness: "fake", NativeID: "caller", PID: 1, Cwd: t.TempDir(), Status: "idle"})
	var caller string
	eventually(t, "remote caller", func() bool { caller = remote.host.SessionID("fake", "caller"); return caller != "" })
	a.register(t, newRepo(t, "shop"))
	ctx, cancel := context.WithTimeout(context.Background(), scaled(30*time.Second))
	t.Cleanup(cancel)
	isolation := protocol.IsolationWorktree
	if len(isolations) > 0 {
		isolation = isolations[0]
	}
	res, err := b.d.workerStartCall(ctx, caller, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "FAKE:ignore wait", Isolation: isolation}, false, "")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "remote worker ready", func() bool {
		w := a.d.workerBySession(res.SessionID)
		if w == nil {
			return false
		}
		a.d.wmu.Lock()
		defer a.d.wmu.Unlock()
		return w.taskMsg != "" && (w.startDone == nil || isClosed(w.startDone))
	})
	return a, b, caller, res, ctx
}

func TestRemoteHandbackDiffArrives(t *testing.T) {
	a, b, caller, res, ctx := remoteDiffRig(t)
	writeTestFile(t, filepath.Join(res.Worktree, "result.txt"), []byte("unique patch content\n"))
	out, err := a.d.handback(ctx, res.SessionID, protocol.WorkerHandbackRequest{Report: "done", Status: protocol.StatusDone})
	if err != nil {
		t.Fatal(err)
	}
	if out.Sent == nil || len(out.Sent.Files) != 1 || out.Sent.Files[0].Name != "diff.patch" {
		t.Fatalf("missing diff attachment: %+v", out.Sent)
	}
	if strings.Contains(out.Sent.Body, "unique patch content") || strings.Contains(out.Sent.Body, "read the diff in "+res.Worktree) {
		t.Fatalf("notice: %s", out.Sent.Body)
	}
	t.Logf("step: receive remote hand-back\nframe:\n%s", out.Sent.Body)
	dest := filepath.Join(b.cfg.StateDir, "inbox", caller, out.Sent.ID, "diff.patch")
	eventually(t, "diff in caller inbox", func() bool {
		data, err := os.ReadFile(dest)
		return err == nil && strings.Contains(string(data), "+unique patch content")
	})
}

func TestRemoteHandbackDiffAtFileCap(t *testing.T) {
	a, b, caller, res, ctx := remoteDiffRig(t)
	writeTestFile(t, filepath.Join(res.Worktree, "result.txt"), []byte("patch content\n"))
	var paths []string
	for i := 0; i < protocol.MaxFilesPerMessage; i++ {
		paths = append(paths, writeTestFile(t, filepath.Join(res.Worktree, fmt.Sprintf("file-%d.txt", i)), []byte("attachment\n")))
	}
	out, err := a.d.handback(ctx, res.SessionID, protocol.WorkerHandbackRequest{Report: "done", Status: protocol.StatusDone, Files: paths})
	if err != nil {
		t.Fatal(err)
	}
	if out.Sent == nil || len(out.Sent.Files) != protocol.MaxFilesPerMessage {
		t.Fatalf("notice: %+v", out.Sent)
	}
	last := out.Sent.Files[len(out.Sent.Files)-1]
	if last.Name != "diff.patch" || !strings.Contains(out.Sent.Body, filepath.Base(paths[len(paths)-1])) {
		t.Fatalf("notice: %+v", out.Sent)
	}
	dest := filepath.Join(b.cfg.StateDir, "inbox", caller, out.Sent.ID, "diff.patch")
	eventually(t, "patch delivered", func() bool { _, err := os.Stat(dest); return err == nil })
	t.Logf("step: receive remote hand-back\nframe:\n%s\nerrors: none", out.Sent.Body)
}

func TestHandbackDiffFallbacks(t *testing.T) {
	for _, tc := range []struct{ name, content, reason string }{
		{"empty", "", "empty"},
		{"oversized", strings.Repeat("a", (1<<20)+1), "large"},
		{"secret", "OPENAI=sk-" + strings.Repeat("a1", 12) + "\n", "secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, repo, wt := leftoverWorker(t)
			if tc.name == "empty" {
				if err := os.Remove(filepath.Join(wt, "a.txt")); err != nil {
					t.Fatal(err)
				}
			} else {
				writeFiles(t, wt, map[string]string{"a.txt": tc.content})
			}
			d, _ := handbackRecordDaemon(t)
			out, reason := d.prepareRemoteDiff(context.Background(), w, nil)
			if out != nil {
				out.Remove()
				t.Fatal("unexpected attachment")
			}
			if !strings.Contains(reason, tc.reason) {
				t.Fatalf("reason %q does not contain %q (repo %s)", reason, tc.reason, repo)
			}
		})
	}
}

func TestLocalHandbackKeepsWorktreeDiff(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, func(c *Config) { c.Files.Home = t.TempDir() })
	a.register(t, newRepo(t, "shop"))
	res := a.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "FAKE:ignore wait", Isolation: protocol.IsolationWorktree})
	writeTestFile(t, filepath.Join(res.Worktree, "result.txt"), []byte("local content\n"))
	out, err := a.d.handback(context.Background(), res.SessionID, protocol.WorkerHandbackRequest{Report: "done", Status: protocol.StatusDone})
	if err != nil {
		t.Fatal(err)
	}
	if out.Sent == nil {
		t.Fatal("no notice")
	}
	for _, file := range out.Sent.Files {
		if file.Name == "diff.patch" {
			t.Fatal("local hand-back attached diff.patch")
		}
	}
	if !strings.Contains(out.Sent.Body, "read the diff in "+res.Worktree) {
		t.Fatalf("notice: %s", out.Sent.Body)
	}
	t.Logf("step: receive local hand-back\nframe:\n%s", out.Sent.Body)
}

func TestRemoteHandbackDiffFallbackDelivery(t *testing.T) {
	for _, tc := range []struct{ name, content, reason string }{
		{"empty", "", "empty"},
		{"oversized", strings.Repeat("a", (1<<20)+1), "too large"},
		{"secret", "OPENAI=sk-" + strings.Repeat("a1", 12) + "\n", "secret scan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _, res, ctx := remoteDiffRig(t)
			if tc.name != "empty" {
				writeTestFile(t, filepath.Join(res.Worktree, "result.txt"), []byte(tc.content))
			}
			out, err := a.d.handback(ctx, res.SessionID, protocol.WorkerHandbackRequest{Report: "done", Status: protocol.StatusDone})
			if err != nil {
				t.Fatal(err)
			}
			if out.Sent == nil {
				t.Fatal("notice was not sent")
			}
			for _, file := range out.Sent.Files {
				if file.Name == "diff.patch" {
					t.Fatal("unexpected diff attachment")
				}
			}
			if !strings.Contains(out.Sent.Body, tc.reason) || !strings.Contains(out.Sent.Body, "origin branch ") || strings.Contains(out.Sent.Body, "read the diff in "+res.Worktree) {
				t.Fatalf("notice: %s", out.Sent.Body)
			}
			t.Logf("step: receive %s fallback hand-back\nframe:\n%s", tc.name, out.Sent.Body)
		})
	}
}

func TestRemoteDiffOnDefaultBranch(t *testing.T) {
	w, repo, _ := leftoverWorker(t)
	w.worktree, w.branch = repo, "main"
	writeFiles(t, repo, map[string]string{"default-change.txt": "default branch change\n"})
	gitIn(t, repo, "add", "default-change.txt")
	gitIn(t, repo, "commit", "-q", "-m", "default change")
	d, _ := handbackRecordDaemon(t)
	out, reason := d.prepareRemoteDiff(context.Background(), w, nil)
	if out == nil {
		t.Fatalf("no diff: %s", reason)
	}
	defer out.Remove()
	patch, err := os.ReadFile(out.Files[0].Copy)
	if err != nil || !strings.Contains(string(patch), "+default branch change") {
		t.Fatalf("patch %q: %v", patch, err)
	}
}

func TestRemoteHandbackWithoutWorktree(t *testing.T) {
	a, _, _, res, ctx := remoteDiffRig(t, protocol.IsolationNone)
	if res.Worktree != "" {
		t.Fatalf("worktree = %q", res.Worktree)
	}
	out, err := a.d.handback(ctx, res.SessionID, protocol.WorkerHandbackRequest{Report: "done", Status: protocol.StatusDone})
	if err != nil || out.Sent == nil {
		t.Fatalf("hand-back: %+v, %v", out, err)
	}
	if len(out.Sent.Files) != 0 || strings.Contains(out.Sent.Body, "diff.patch") || strings.Contains(out.Sent.Body, "origin branch") || !strings.Contains(out.Sent.Body, "read the changes in the project folder") {
		t.Fatalf("notice: %+v", out.Sent)
	}
	t.Logf("step: receive remote hand-back without a worktree\nframe:\n%s", out.Sent.Body)
}

func TestRemoteHandbackFallbackWithoutBranch(t *testing.T) {
	a, _, _, res, ctx := remoteDiffRig(t)
	w := a.d.workerBySession(res.SessionID)
	a.d.wmu.Lock()
	w.branch, w.base = "", ""
	a.d.wmu.Unlock()
	out, err := a.d.handback(ctx, res.SessionID, protocol.WorkerHandbackRequest{Report: "done", Status: protocol.StatusDone})
	if err != nil || out.Sent == nil {
		t.Fatalf("hand-back: %+v, %v", out, err)
	}
	if strings.Contains(out.Sent.Body, "origin branch") || !strings.Contains(out.Sent.Body, "diff.patch was not attached") {
		t.Fatalf("notice: %s", out.Sent.Body)
	}
}

func TestRemoteHandbackFallbackUsesDeliveredBranch(t *testing.T) {
	a, _, _, res, ctx := remoteDiffRig(t)
	gitIn(t, res.Worktree, "checkout", "-q", "-b", "delivered-branch")
	writeTestFile(t, filepath.Join(res.Worktree, "result.txt"), []byte(strings.Repeat("a", (1<<20)+1)))
	gitIn(t, res.Worktree, "add", "result.txt")
	gitIn(t, res.Worktree, "commit", "-q", "-m", "deliver on another branch")
	out, err := a.d.handback(ctx, res.SessionID, protocol.WorkerHandbackRequest{Report: "done", Status: protocol.StatusDone})
	if err != nil || out.Sent == nil {
		t.Fatalf("hand-back: %+v, %v", out, err)
	}
	if !strings.Contains(out.Sent.Body, "see origin branch delivered-branch") {
		t.Fatalf("notice: %s", out.Sent.Body)
	}
}
