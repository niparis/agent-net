package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A worker has no user at its prompt, so its OpenCode session must carry the
// allow-all rule. A tool that ends in "ask" would wait for an answer nobody
// can give. The allow-all rule does not cover the tools that open a form
// instead of a permission request: the question tool, and web search without
// a provider. The session denies the first and the config picks a provider
// for the second.
func TestOpenCodeWorkerSessionAllowsEveryTool(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:wait-handback", Isolation: protocol.IsolationNone})
	rec := readFake(t, repo)
	assertWorkerAllowAll(t, rec)
	assertWorkerWebSearchConfigured(t, rec)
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
	return json.Unmarshal(raw, &rules) == nil && reflect.DeepEqual(rules, openCodeWorkerPermissions())
}

func assertWorkerAllowAll(t *testing.T, rec fakeOCRecord) {
	t.Helper()
	if rules := workerPermissions(t, rec); !reflect.DeepEqual(rules, openCodeWorkerPermissions()) {
		t.Fatalf("worker session permissions = %v, want %v", rules, openCodeWorkerPermissions())
	}
}

// The server reads the provider choice from its config. Without one, the web
// search tool opens a form and waits for an answer (OpenCode 2.4.3).
func assertWorkerWebSearchConfigured(t *testing.T, rec fakeOCRecord) {
	t.Helper()
	var cfg struct {
		WebSearch any `json:"websearch"`
	}
	if err := json.Unmarshal([]byte(rec.Env["OPENCODE_CONFIG_CONTENT"]), &cfg); err != nil {
		t.Fatalf("OPENCODE_CONFIG_CONTENT %q: %v", rec.Env["OPENCODE_CONFIG_CONTENT"], err)
	}
	if want := map[string]any{"provider": "random"}; !reflect.DeepEqual(cfg.WebSearch, want) {
		t.Fatalf("worker websearch config = %v, want %v", cfg.WebSearch, want)
	}
}

func TestOpenCodeWorkerConfigKeepsOtherSettings(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		existing string
		want     map[string]any
	}{
		"empty": {"", map[string]any{"websearch": map[string]any{"provider": "random"}}},
		"other settings stay": {`{"theme":"dark","skills":["/s"]}`, map[string]any{
			"theme": "dark", "skills": []any{"/s"}, "websearch": map[string]any{"provider": "random"}}},
		"a chosen provider is replaced": {`{"websearch":{"provider":"exa"}}`, map[string]any{"websearch": map[string]any{"provider": "random"}}},
		"disabled stays disabled":       {`{"websearch":false}`, map[string]any{"websearch": false}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw, err := openCodeWorkerConfig(tc.existing)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatalf("config %q: %v", raw, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("config = %v, want %v", got, tc.want)
			}
		})
	}
	if _, err := openCodeWorkerConfig("not json"); err == nil {
		t.Fatal("a config that is not JSON must be an error")
	}
}
