package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/settings"
)

// Node settings (decision 0022). A node's rules come from the network settings:
// tests before merge, merge authority, the worker sandbox level, and the deploy
// rule. A node may override any one of them with a node setting stored beside
// its charter.

// Values of the node rules. They are stable names, not display text.
const (
	TestsOptional            = "optional"
	TestsSuite               = "suite"
	TestsSuiteNewTests       = "suite-new-tests"
	TestsSuiteNewTestsReview = "suite-new-tests-review"

	MergeFull      = "full"
	MergeDelegated = "delegated"
	MergeAsk       = "ask"

	DeployBrief = "brief"
	DeployAsk   = "ask"
	DeployOwner = "owner"
)

// Node setting names. They are charter-adjacent: stored in the graph beside the
// charter, with an owner-only method to read and set them.
const (
	SettingTestsBeforeMerge = "tests_before_merge"
	SettingMergeAuthority   = "merge_authority"
	SettingWorkerSandbox    = "worker_sandbox"
	SettingDeployRule       = "deploy_rule"
	// SettingAutonomy is whether agent-net may wake an idle agent that still
	// has work (decision 0036). It is a public rule, so every agent can read
	// it. The default is off.
	SettingAutonomy = "autonomy"
	// SettingLoopEvery and SettingLoopPrompt are the standing loop (decision
	// 0094): how often agent-net wakes the node's agent to keep working toward
	// its purpose, and the text it sends. Both are empty by default, and an
	// empty every means no loop.
	SettingLoopEvery  = "loop_every"
	SettingLoopPrompt = "loop_prompt"
	// SettingLoopMode is always (the default: every tick is sent) or
	// on_change (a tick with nothing new is skipped). SettingLoopPlan is a
	// path, relative to the session's folder, of a plan file the tick names.
	SettingLoopMode = "loop_mode"
	SettingLoopPlan = "loop_plan"
	// SettingWakeOnMessage is whether an offline session is woken by a message.
	// The default is on.
	SettingWakeOnMessage = "wake_on_message"
)

// Autonomy values. They are rules, not display text.
const (
	AutonomyOff  = "off"
	AutonomyWake = "wake"
)

// WakeOnMessage values.
const (
	WakeOnMessageOn  = "on"
	WakeOnMessageOff = "off"
)

// NodeRules is the set of controls a node's settings resolve to.
type NodeRules struct {
	TestsBeforeMerge string `json:"tests_before_merge"`
	MergeAuthority   string `json:"merge_authority"`
	WorkerSandbox    string `json:"worker_sandbox"`
	DeployRule       string `json:"deploy_rule"`
}

// NodeSettingsResult answers node_settings_get and node_settings_set: the
// node's overrides, the network defaults, and the effective values.
type NodeSettingsResult struct {
	Node      string            `json:"node"`
	Overrides map[string]string `json:"overrides"`
	Defaults  NodeRules         `json:"defaults"`
	Effective NodeRules         `json:"effective"`
	// Autonomy is the effective autonomy rule, off when it is unset. It sits
	// beside the node rules because no delivery setting carries it.
	Autonomy string `json:"autonomy"`
	// WakeOnMessage is the effective wake_on_message rule, on when it is unset.
	WakeOnMessage string `json:"wake_on_message,omitempty"`
}

// NodeSettingsGetRequest is the request of node_settings_get.
type NodeSettingsGetRequest struct {
	Node string `json:"node"`
}

// NodeSettingsSetRequest is the request of node_settings_set. An empty Value
// clears the override. A Ref names the repo or agent exactly; it wins over
// Node, as it does for charter_set, because a name can be both.
type NodeSettingsSetRequest struct {
	Node    string    `json:"node"`
	Ref     *GraphRef `json:"ref,omitempty"`
	Setting string    `json:"setting"`
	Value   string    `json:"value"`
}

// DefaultNodeRules returns the network default rules, with no node override.
func DefaultNodeRules() NodeRules { return NodeRulesFor(nil) }

// NodeRulesFor applies a node's valid overrides to the network defaults.
func NodeRulesFor(overrides map[string]string) NodeRules {
	return nodeRules(overrides, settings.Snapshot{}, "repo", false)
}

// NodeRulesWithSettings resolves the current snapshot for one node.
func NodeRulesWithSettings(overrides map[string]string, snap settings.Snapshot, repo string) NodeRules {
	return nodeRules(overrides, snap, repo, true)
}

func nodeRules(overrides map[string]string, snap settings.Snapshot, repo string, carry bool) NodeRules {
	if repo == "" {
		repo = "repo"
	}
	snap = snap.Clone()
	keys := map[string]string{SettingTestsBeforeMerge: "delivery.tests_before_merge", SettingMergeAuthority: "delivery.merge_authority", SettingDeployRule: "delivery.deploy_rule"}
	if carry && !snap.DeliveryCutover {
		// A pre-cutover snapshot may contain shadow values which were not in
		// force on that gateway. Its graph remains authoritative for them.
		filtered := snap.Values[:0]
		for _, v := range snap.Values {
			moved := false
			for _, key := range keys {
				if v.Key == key {
					moved = true
					break
				}
			}
			if !moved {
				filtered = append(filtered, v)
			}
		}
		snap.Values = filtered
	}
	for old, key := range keys {
		v := overrides[old]
		if v == "" || ValidateNodeSetting(old, v) != nil {
			continue
		}
		// The graph remains the fallback for an older gateway. Once a settings
		// snapshot says the delivery cutover completed, it is authoritative.
		if carry && snap.DeliveryCutover {
			continue
		}
		b, _ := json.Marshal(v)
		snap.Values = append(snap.Values, settings.Value{Key: key, Level: "repo", Scope: repo, Value: b})
	}
	where := settings.Where{Repo: repo}
	d := NodeRules{TestsBeforeMerge: snap.String("delivery.tests_before_merge", where), MergeAuthority: snap.String("delivery.merge_authority", where), DeployRule: snap.String("delivery.deploy_rule", where), WorkerSandbox: WorkersSandboxed}
	if carry && snap.WorkerSandboxCutover {
		d.WorkerSandbox = WorkerPermissionsOrDefault(snap.String("workers.sandbox_level", where))
	} else if v := overrides[SettingWorkerSandbox]; v != "" && ValidateNodeSetting(SettingWorkerSandbox, v) == nil {
		d.WorkerSandbox = WorkerPermissionsOrDefault(v)
	}
	return d
}

// NodeSettingNames lists the settings an owner may override.
func NodeSettingNames() []string {
	return []string{SettingTestsBeforeMerge, SettingMergeAuthority, SettingWorkerSandbox, SettingDeployRule, SettingAutonomy, SettingWakeOnMessage}
}

// NodeAutonomy returns the node's effective autonomy rule. The default is off,
// and an invalid or unknown stored value can only narrow it to off.
func NodeAutonomy(settings map[string]string) string {
	if ValidateNodeSetting(SettingAutonomy, settings[SettingAutonomy]) != nil {
		return AutonomyOff
	}
	if settings[SettingAutonomy] == AutonomyWake {
		return AutonomyWake
	}
	return AutonomyOff
}

// NodeWakeOnMessage returns the node's effective wake_on_message rule. The
// default is on, and only off turns it off.
func NodeWakeOnMessage(settings map[string]string) string {
	if ValidateNodeSetting(SettingWakeOnMessage, settings[SettingWakeOnMessage]) != nil {
		return WakeOnMessageOn
	}
	if settings[SettingWakeOnMessage] == WakeOnMessageOff {
		return WakeOnMessageOff
	}
	return WakeOnMessageOn
}

// ValidateNodeSetting checks a setting name and value. An empty value is valid:
// it clears the override.
func ValidateNodeSetting(setting, value string) error {
	switch setting {
	case SettingLoopEvery:
		if value == "" {
			return nil
		}
		if d, err := time.ParseDuration(value); err != nil || d <= 0 {
			return fmt.Errorf("%s must be a duration above zero, such as 4h", setting)
		}
		return nil
	case SettingLoopPrompt:
		if len(value) > MaxBodyBytes {
			return fmt.Errorf("%s is too long", setting)
		}
		return nil
	case SettingLoopMode:
		if value != "" && value != LoopModeAlways && value != LoopModeOnChange {
			return fmt.Errorf("%s must be one of %s, %s", setting, LoopModeAlways, LoopModeOnChange)
		}
		return nil
	case SettingLoopPlan:
		if value == "" {
			return nil
		}
		if strings.ContainsAny(value, "\n\r\x00") || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "~") ||
			strings.Contains(value, "..") || len(value) > 200 {
			return fmt.Errorf("%s must be a path inside the session's folder, such as PLAN.md", setting)
		}
		return nil
	}
	var allowed []string
	keys := map[string]string{SettingAutonomy: "charter.autonomy_mode", SettingWakeOnMessage: "charter.wake_on_message"}
	if setting == SettingWorkerSandbox {
		allowed = []string{WorkersSandboxed}
	} else if setting == SettingTestsBeforeMerge {
		allowed = []string{TestsOptional, TestsSuite, TestsSuiteNewTests, TestsSuiteNewTestsReview}
	} else if setting == SettingMergeAuthority {
		allowed = []string{MergeFull, MergeDelegated, MergeAsk}
	} else if setting == SettingDeployRule {
		allowed = []string{DeployBrief, DeployAsk, DeployOwner}
	} else if key, ok := keys[setting]; ok {
		d, _ := settings.DefinitionFor(key)
		allowed = d.Values
	} else {
		return fmt.Errorf("unknown node setting")
	}
	if value == "" {
		return nil
	}
	for _, v := range allowed {
		if v == value {
			return nil
		}
	}
	return fmt.Errorf("%s must be one of %s", setting, strings.Join(allowed, ", "))
}

// The merge rules in plain words. The TS adapters carry the same text.
var (
	MergeFullText      = MergeRuleText(MergeFull, settings.Snapshot{}, "")
	MergeDelegatedText = MergeRuleText(MergeDelegated, settings.Snapshot{}, "")
	MergeAskText       = MergeRuleText(MergeAsk, settings.Snapshot{}, "")
)

// MergeRuleText is a merge authority in plain words, for the trust note of a
// message and the per-turn text. A custom authority names the approver of the
// repo's merge step.
func MergeRuleText(authority string, snap settings.Snapshot, repo string) string {
	if authority == ShorthandCustom {
		if approve, ok := pipelineApproval(snap, repo, StepRef{Step: StepApprove, For: StepMerge}); ok {
			switch approve.Owner.Kind {
			case OwnerNode:
				return "merge needs approval from " + approve.Owner.Node + " for the exact merge"
			case OwnerCaller:
				return "merge needs the caller's approval for the exact merge"
			}
		}
		authority = MergeAsk
	}
	if authority != MergeDelegated && authority != MergeAsk {
		authority = MergeFull
	}
	return snap.String("delivery.merge_text_"+authority, settings.Where{})
}

// DeployRuleText is a deploy rule in plain words, for the node's own sessions
// and for whoever deploys it. A custom rule names the approver of the repo's
// deploy step.
func DeployRuleText(rule string, snap settings.Snapshot, repo string) string {
	if rule == ShorthandCustom {
		if approve, ok := pipelineApproval(snap, repo, StepRef{Step: StepApprove, For: StepDeploy, AfterMerge: true}); ok {
			switch approve.Owner.Kind {
			case OwnerNode:
				return "deploy needs approval from " + approve.Owner.Node
			case OwnerCaller:
				return "deploy needs the caller's approval"
			}
		}
		rule = DeployOwner
	}
	if rule != DeployAsk && rule != DeployOwner {
		rule = DeployBrief
	}
	return snap.String("delivery.deploy_text_"+rule, settings.Where{})
}

// pipelineApproval finds one approval step of a repo's pipeline. Only a
// snapshot past the pipeline cutover has one.
func pipelineApproval(snap settings.Snapshot, repo string, ref StepRef) (PipelineStep, bool) {
	if !snap.DeliveryPipelineCutover || repo == "" {
		return PipelineStep{}, false
	}
	p, err := PipelineFromSettings(snap, repo)
	if err != nil {
		return PipelineStep{}, false
	}
	return p.Find(ref)
}
