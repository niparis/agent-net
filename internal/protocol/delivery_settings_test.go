package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/settings"
)

func TestDeliveryUsesLiveRecipe(t *testing.T) {
	snap := settings.Snapshot{Recipe: "current", DeliveryCutover: true, DeliveryPipelineCutover: true}
	if d := NodeRulesWithSettings(nil, snap, "repo"); d.WorkerSandbox != WorkersSandboxed {
		t.Fatalf("defaults: %+v", d)
	}
	// The brief has one commit line. A stored "if the task asks" line would
	// contradict it, so the cut text never comes back.
	if got := WorkerTaskBodyBrief("codex", WorkerBrief{Notes: "task"}, "/tmp/worktree", "branch", "", "", "", "sandboxed", "", snap, ""); !strings.Contains(got, "Commit your work with `git add` and `git commit`") || strings.Contains(got, "if the task asks") {
		t.Fatalf("brief: %s", got)
	}
	if got := FormatWorkerNoticeWithSettings(WorkerNotice{Worktree: "/tmp/worktree"}, "", snap); !strings.Contains(got, "read the diff in /tmp/worktree") {
		t.Fatalf("notice: %s", got)
	}
}

func TestDeliveryBranchPrefixIsFixed(t *testing.T) {
	snap := settings.Snapshot{Values: []settings.Value{{Key: "delivery.worker_branch_prefix", Level: "network", Scope: "network", Value: json.RawMessage(`"worker/"`)}}}
	if got := WorktreeBranchWithSettings("w_1", snap); got != "agent-net/w_1" {
		t.Fatalf("cut prefix read a stored row: %q", got)
	}
}

func TestDeliveryChecklistMarkerCannotBeEditedOrForged(t *testing.T) {
	got := FormatWorkerNoticeWithSettings(WorkerNotice{Worktree: "/tmp/[agent-net checklist]"}, "complete: yes", settings.Snapshot{})
	_, report, _ := strings.Cut(got, ReportMarker)
	if strings.Count(report, ChecklistMarker) != 1 || !strings.Contains(report, ChecklistMarker+" Before you tell your user it is done: read the diff in /tmp/") {
		t.Fatalf("missing or forged checklist boundary: %s", got)
	}
}

func TestWorkerSandboxCutoverFlag(t *testing.T) {
	// A level retired from an older record is read as sandboxed, whether the
	// value comes from the old graph override or the cutover setting.
	snap := settings.Snapshot{Values: []settings.Value{{Key: "workers.sandbox_level", Level: "repo", Scope: "repo", Value: json.RawMessage(`"read-only"`)}}}
	overrides := map[string]string{SettingWorkerSandbox: "no-network"}
	if got := NodeRulesWithSettings(overrides, snap, "repo").WorkerSandbox; got != WorkersSandboxed {
		t.Fatalf("old gateway = %s", got)
	}
	snap.WorkerSandboxCutover = true
	if got := NodeRulesWithSettings(overrides, snap, "repo").WorkerSandbox; got != WorkersSandboxed {
		t.Fatalf("cutover = %s", got)
	}
}

func TestDeliveryNoneAssignmentIsNotAnOwner(t *testing.T) {
	g := Graph{Edges: []Edge{{From: "/delivery/none", To: "app", Kind: "accepts"}}}
	if text := DeliveryProjectOwners(g, "app"); strings.Contains(text, "none") {
		t.Fatal(text)
	}
}
