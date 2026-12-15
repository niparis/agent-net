package protocol

import (
	"bytes"
	"encoding/json"
	"github.com/niparis/agent-net/internal/settings"
	"os"
	"testing"
)

// This fixture records delivery output before the settings cutover. Each node
// override is exercised once, and once with no override.
func deliveryFixture() []byte {
	out := map[string]any{}
	choices := map[string][]string{
		"none": {""}, SettingTestsBeforeMerge: {"optional", "suite", "suite-new-tests", "suite-new-tests-review"},
		SettingWorkerSandbox: {"sandboxed"}, SettingAutonomy: {"off", "wake"},
	}
	for key, values := range choices {
		for _, value := range values {
			overrides := map[string]string{}
			if key != "none" {
				overrides[key] = value
			}
			out[key+"/"+value] = map[string]any{"trust": AuthorityNote(true, false), "brief": WorkerTaskBodyBrief("codex", WorkerBrief{Notes: "do work"}, "/tmp/worktree", "agent-net/w_test", "", "", "", "sandboxed", "", settings.Snapshot{}, ""), "autonomy": NodeAutonomy(overrides), "brief-claude": WorkerTaskBodyBrief("claude", WorkerBrief{Notes: "do work"}, "/tmp/worktree", "agent-net/w_test", "", "", "", "sandboxed", "", settings.Snapshot{}, ""), "brief-agy": WorkerTaskBodyBrief("agy", WorkerBrief{Notes: "do work"}, "/tmp/worktree", "agent-net/w_test", "", "", "", "sandboxed", "", settings.Snapshot{}, ""), "brief-opencode": WorkerTaskBodyBrief("opencode", WorkerBrief{Notes: "do work"}, "/tmp/worktree", "agent-net/w_test", "", "", "", "sandboxed", "", settings.Snapshot{}, "")}
		}
	}
	out["checklist-worktree"] = noticeChecklist("/tmp/worktree")
	out["checklist-project"] = noticeChecklist("")
	b, _ := json.MarshalIndent(out, "", "  ")
	return append(b, '\n')
}
func TestDeliveryBaselineFixture(t *testing.T) {
	got := deliveryFixture()
	const path = "testdata/delivery-baseline.json"
	if os.Getenv("UPDATE_DELIVERY_FIXTURE") == "1" {
		if err := os.WriteFile(path, got, 0644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("delivery output differs from baseline fixture")
	}
}
