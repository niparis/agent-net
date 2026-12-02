package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A worker has no user at its prompt, so its OpenCode session must carry the
// allow-all rule. A tool that ends in "ask" would wait for an answer nobody
// can give. Web search asks by default, and it stalled a headless worker.
func TestOpenCodeWorkerSessionAllowsEveryTool(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:wait-handback", Isolation: protocol.IsolationNone})
	assertWorkerAllowAll(t, readFake(t, repo))
}

// The rule is stored on the session. A session created before the rule existed
// gets it again when the worker resumes, so a follow-up cannot stall either.
func TestOpenCodeWorkerResumeRestoresAllowAll(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	owner := w.ownerID()

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback first", Isolation: protocol.IsolationNone})
	first := readFake(t, repo)
	assertWorkerAllowAll(t, first)
	eventually(t, "the worker ends after its hand-back", func() bool {
		return w.d.workerCount() == 0 && !alive(first.Pid)
	})

	var sent protocol.MessageSent
	mustJSON(t, w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "one more thing"}), &sent)
	w.replyTo(t, owner, sent.Message.ID)
	var rec fakeOCRecord
	eventually(t, "a new worker process for the same session", func() bool {
		raw, err := os.ReadFile(filepath.Join(repo, "fake-opencode.json"))
		rec = fakeOCRecord{}
		return err == nil && json.Unmarshal(raw, &rec) == nil && rec.Pid != 0 && rec.Pid != first.Pid
	})
	eventually(t, "the resumed worker session carries the allow-all rule", func() bool {
		raw, err := os.ReadFile(filepath.Join(repo, "fake-opencode.json"))
		var got fakeOCRecord
		if err != nil || json.Unmarshal(raw, &got) != nil {
			return false
		}
		rec = got
		return hasAllowAllPermissions(got)
	})
	assertWorkerAllowAll(t, rec)
}

func workerPermissions(t *testing.T, rec fakeOCRecord) []ctoPermission {
	t.Helper()
	raw, err := json.Marshal(rec.SessionBody["permissions"])
	if err != nil {
		t.Fatal(err)
	}
	var rules []ctoPermission
	if err := json.Unmarshal(raw, &rules); err != nil {
		t.Fatal(err)
	}
	return rules
}

func hasAllowAllPermissions(rec fakeOCRecord) bool {
	raw, _ := json.Marshal(rec.SessionBody["permissions"])
	var rules []ctoPermission
	if json.Unmarshal(raw, &rules) != nil || len(rules) != 1 {
		return false
	}
	return rules[0] == openCodeAllowAllRule
}

func assertWorkerAllowAll(t *testing.T, rec fakeOCRecord) {
	t.Helper()
	if rules := workerPermissions(t, rec); len(rules) != 1 || rules[0] != openCodeAllowAllRule {
		t.Fatalf("worker session permissions = %v, want the allow-all rule", rules)
	}
}
