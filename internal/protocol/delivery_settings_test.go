package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/settings"
)

func TestDeliveryUsesLiveRecipe(t *testing.T) {
	snap := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true, Values: []settings.Value{
		{Key: "delivery.pipeline.merge.approver", Level: "network", Scope: "network", Value: json.RawMessage(`"owner"`)},
	}}
	d := NodeDefaultsWithSettings("", nil, snap, "repo")
	if d.MergeAuthority != "ask" || d.MergeText() != MergeAskText {
		t.Fatalf("defaults: %+v %q", d, d.MergeText())
	}
	if got := MergeApprovalForWithSettings(Graph{}, "missing", snap); got.Authority != "ask" || got.Text != MergeAskText {
		t.Fatalf("no graph node: %+v", got)
	}
	if got := WorkerTaskBodyBriefBar("codex", WorkerBrief{Notes: "task"}, "/tmp/worktree", "branch", "", "", "", "sandboxed", "", snap, "", nil); !strings.Contains(got, "Commit your work there if the task asks for it.") {
		t.Fatalf("brief: %s", got)
	}
	if got := FormatWorkerNoticeWithSettings(WorkerNotice{Worktree: "/tmp/worktree"}, "", snap); !strings.Contains(got, "read the diff in /tmp/worktree") {
		t.Fatalf("notice: %s", got)
	}
}

func TestDeliveryNoteUsesGatewayRuleText(t *testing.T) {
	note := AuthorityNoteWithRule(true, false, "ask", "custom merge rule")
	if !strings.Contains(note, "custom merge rule") || strings.Contains(note, MergeAskText) {
		t.Fatal(note)
	}
	if got := AuthorityNoteWithRule(true, false, "ask", ""); strings.Contains(got, MergeAskText) {
		t.Fatalf("empty rule was replaced: %s", got)
	}
	owner := OwnerInstructionNoteWithRule("please merge", "sender", time.Time{}, "custom merge rule")
	if !strings.Contains(owner, "custom merge rule") {
		t.Fatal(owner)
	}
}

func TestDeliveryBranchPrefixIsFixed(t *testing.T) {
	snap := settings.Snapshot{Values: []settings.Value{{Key: "delivery.worker_branch_prefix", Level: "network", Scope: "network", Value: json.RawMessage(`"worker/"`)}}}
	if got := WorktreeBranchWithSettings("w_1", snap); got != "agent-net/w_1" {
		t.Fatalf("cut prefix read a stored row: %q", got)
	}
}

func TestDeliveryContextUsesSnapshotText(t *testing.T) {
	snap := settings.Snapshot{Recipe: "current", DeliveryCutover: true, DeliveryPipelineCutover: true, Values: []settings.Value{{Key: "delivery.pipeline.merge.approver", Level: "repo", Scope: "repo", Value: json.RawMessage(`"owner"`)}}}
	g := Graph{Nodes: []Node{{Name: "repo", Charter: Charter{Maturity: "growing"}}}}
	if got := NodeContextWithSettings(g, "repo", snap); !strings.Contains(got, MergeAskText) {
		t.Fatal(got)
	}
	if got := (MaturityDefaults{TestsBeforeMerge: "invalid"}).TestText(); got != "run the suite" {
		t.Fatalf("invalid test rule: %q", got)
	}
}

func TestDeliveryDelegatedTextNamesTheTree(t *testing.T) {
	got := MergeTextWithSettings(MergeDelegated, settings.Snapshot{})
	for _, want := range []string{"anyone above you in the tree who holds merge", "your lead approves"} {
		if !strings.Contains(got, want) {
			t.Fatalf("delegated text lacks %q: %s", want, got)
		}
	}
	for _, gone := range []string{"governs", "architect", "arbiter", "{{modes}}"} {
		if strings.Contains(got, gone) {
			t.Fatalf("delegated text still has %q: %s", gone, got)
		}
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
	if got := NodeDefaultsWithSettings("early", overrides, snap, "repo").WorkerSandbox; got != WorkersSandboxed {
		t.Fatalf("old gateway = %s", got)
	}
	snap.WorkerSandboxCutover = true
	if got := NodeDefaultsWithSettings("early", overrides, snap, "repo").WorkerSandbox; got != WorkersSandboxed {
		t.Fatalf("cutover = %s", got)
	}
}

func TestDeliveryCustomDeployContextIncludesLegacyEdges(t *testing.T) {
	snap := settings.Snapshot{DeliveryPipelineCutover: true, DeliveryAssignments: []settings.DeliveryAssignment{{Project: "app", Step: "approve", For: "deploy", AfterMerge: true, Node: "reviewer", Kind: "approves_deploy"}}}
	for _, kind := range []string{"deploys", "delivery_deploys"} {
		g := Graph{Nodes: []Node{{Name: "deployer"}, {Name: "app"}}, Edges: []Edge{{From: "deployer", To: "app", Kind: kind}}}
		text := NodeContextWithSettings(g, "deployer", snap)
		if !strings.Contains(text, "reviewer") {
			t.Errorf("%s context: %q", kind, text)
		}
	}
}

func TestDeliveryNoneAssignmentIsNotAnOwner(t *testing.T) {
	g := Graph{Edges: []Edge{{From: "/delivery/none", To: "app", Kind: "approves"}}}
	if text := DeliveryProjectOwners(g, "app"); strings.Contains(text, "none") {
		t.Fatal(text)
	}
}

func TestDeliverySuiteNewTestsRuleText(t *testing.T) {
	snap := settings.Snapshot{DeliveryPipelineCutover: true, Values: []settings.Value{{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "demo", Value: json.RawMessage(`["accept","review","test:suite","test:tests_added"]`)}}}
	text := NodeDefaultsWithSettings("", nil, snap, "demo").TestText()
	if !strings.Contains(text, "suite") || !strings.Contains(text, "tests") {
		t.Fatalf("rule omits a requirement: %q", text)
	}
}
