package protocol

import (
	"encoding/json"
	"fmt"

	"github.com/niparis/agent-net/internal/settings"
	"strings"
	"time"
)

// Maturity (decision 0022). A node's maturity level sets the defaults of the
// controls that used to be separate switches: tests before merge, merge
// authority, the worker sandbox level, how strictly the node judges requests
// from its consumers, and the deploy rule. A node may override any one default
// with a node setting stored beside its charter.
const (
	MaturityExperimental = "experimental"
	MaturityEarly        = "early"
	MaturityGrowing      = "growing"
	MaturityMature       = "mature"
	MaturityCritical     = "critical"
)

// Values of the maturity defaults. They are stable names, not display text.
const (
	TestsOptional            = "optional"
	TestsSuite               = "suite"
	TestsSuiteNewTests       = "suite-new-tests"
	TestsSuiteNewTestsReview = "suite-new-tests-review"

	MergeFull      = "full"
	MergeDelegated = "delegated"
	MergeAsk       = "ask"

	JudgeFree     = "free"
	JudgeCharter  = "charter"
	JudgeStrict   = "strict"
	JudgeEscalate = "escalate"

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
	SettingJudgeConsumers   = "judge_consumers"
	SettingDeployRule       = "deploy_rule"
	// SettingAutonomy is whether agent-net may wake an idle agent that still
	// has work (decision 0036). Unlike the maturity overrides it is a public
	// rule, so every agent can read it. The default is off.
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

// MaturityDefaults is the set of controls a maturity level selects.
type MaturityDefaults struct {
	recipe             *settings.Snapshot
	pipelineTestText   string
	pipelineMergeText  string
	pipelineDeployText string
	pipelineReviewText string
	Level              string `json:"level,omitempty"`
	TestsBeforeMerge   string `json:"tests_before_merge"`
	MergeAuthority     string `json:"merge_authority"`
	WorkerSandbox      string `json:"worker_sandbox"`
	JudgeConsumers     string `json:"judge_consumers"`
	DeployRule         string `json:"deploy_rule"`
}

// NodeSettingsResult answers node_settings_get and node_settings_set: the
// node's overrides, the defaults its maturity gives, and the effective values.
type NodeSettingsResult struct {
	Node      string            `json:"node"`
	Maturity  string            `json:"maturity,omitempty"`
	Overrides map[string]string `json:"overrides"`
	Defaults  MaturityDefaults  `json:"defaults"`
	Effective MaturityDefaults  `json:"effective"`
	// Autonomy is the effective autonomy rule, off when it is unset. It sits
	// beside the maturity defaults because it is not one of them.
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

// DefaultsForMaturity returns the defaults of a maturity value, which may carry
// an explanation after " - ". An empty or unknown level gets the growing
// defaults with an empty Level: nothing says otherwise, so the conservative
// middle applies. Only a set maturity is written into a node's text.
func DefaultsForMaturity(value string) MaturityDefaults {
	return nodeDefaults(value, nil, settings.Snapshot{}, "repo", false)
}

// NodeDefaults resolves the recipe defaults and applies legacy node overrides.
func NodeDefaults(maturity string, overrides map[string]string) MaturityDefaults {
	return nodeDefaults(maturity, overrides, settings.Snapshot{}, "repo", false)
}

// NodeDefaultsWithSettings resolves the current snapshot for one node.
func NodeDefaultsWithSettings(maturity string, overrides map[string]string, snap settings.Snapshot, repo string) MaturityDefaults {
	return nodeDefaults(maturity, overrides, snap, repo, true)
}

func nodeDefaults(maturity string, overrides map[string]string, snap settings.Snapshot, repo string, carry bool) MaturityDefaults {
	level, _, _ := ParseMaturity(strings.TrimSpace(maturity))
	if repo == "" {
		repo = "repo"
	}
	snap = snap.Clone()
	if snap.Maturity == nil {
		snap.Maturity = map[string]string{}
	}
	snap.Maturity[repo] = level
	keys := map[string]string{SettingTestsBeforeMerge: "delivery.tests_before_merge", SettingMergeAuthority: "delivery.merge_authority", SettingJudgeConsumers: "charter.judge_consumers", SettingDeployRule: "delivery.deploy_rule"}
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
	d := MaturityDefaults{Level: level, TestsBeforeMerge: snap.String("delivery.tests_before_merge", where), MergeAuthority: snap.String("delivery.merge_authority", where), JudgeConsumers: snap.String("charter.judge_consumers", where), DeployRule: snap.String("delivery.deploy_rule", where), WorkerSandbox: WorkersSandboxed}
	if snap.DeliveryPipelineCutover {
		from := snap.String("delivery.pipeline.review.required_from", where)
		independent := snap.String("delivery.pipeline.review.independent", where)
		requires := snap.Strings("delivery.pipeline.review.requires", where)
		if from != "hard" || independent != IndependentNone || len(requires) != 0 {
			d.pipelineReviewText = "review from " + from + ", independent " + independent
			if len(requires) != 0 {
				d.pipelineReviewText += ", requires " + strings.Join(requires, ", ")
			}
		}
	}
	if snap.DeliveryPipelineCutover && d.MergeAuthority == ShorthandCustom {
		if p, err := PipelineFromSettings(snap, repo); err == nil {
			if approve, ok := p.Find(StepRef{Step: StepApprove, For: StepMerge}); ok {
				switch approve.Owner.Kind {
				case OwnerNode:
					d.pipelineMergeText = "merge needs approval from " + approve.Owner.Node + " for the exact merge"
				case OwnerCaller:
					d.pipelineMergeText = "merge needs the caller's approval for the exact merge"
				}
			}
		}
	}
	if snap.DeliveryPipelineCutover && d.DeployRule == ShorthandCustom {
		if p, err := PipelineFromSettings(snap, repo); err == nil {
			if approve, ok := p.Find(StepRef{Step: StepApprove, For: StepDeploy, AfterMerge: true}); ok {
				switch approve.Owner.Kind {
				case OwnerNode:
					d.pipelineDeployText = "deploy needs approval from " + approve.Owner.Node
				case OwnerCaller:
					d.pipelineDeployText = "deploy needs the caller's approval"
				}
			}
		}
	}
	if snap.DeliveryPipelineCutover && d.TestsBeforeMerge == ShorthandCustom {
		if p, err := PipelineFromSettings(snap, repo); err == nil {
			if merge, ok := p.Find(StepRef{Step: StepMerge}); ok {
				var requirements []string
				for _, req := range merge.Requires {
					if req.Step != StepApprove {
						requirements = append(requirements, req.String())
					}
				}
				if len(requirements) == 0 {
					d.pipelineTestText = "merge has no test or review requirements"
				} else {
					d.pipelineTestText = "merge requires " + strings.Join(requirements, ", ")
				}
			}
		}
	}
	if carry && snap.WorkerSandboxCutover {
		d.WorkerSandbox = WorkerPermissionsOrDefault(snap.String("workers.sandbox_level", where))
	} else if v := overrides[SettingWorkerSandbox]; v != "" && ValidateNodeSetting(SettingWorkerSandbox, v) == nil {
		d.WorkerSandbox = WorkerPermissionsOrDefault(v)
	}
	if carry {
		d.recipe = &snap
	}
	return d
}

func (d MaturityDefaults) settingText(key string) string {
	if d.recipe != nil {
		return d.recipe.String(key, settings.Where{})
	}
	return (settings.Snapshot{}).String(key, settings.Where{})
}

// Apply is NodeDefaults for a value that already has its level parsed.
func (d MaturityDefaults) Apply(settings map[string]string) MaturityDefaults {
	return NodeDefaults(d.Level, settings)
}

// NodeSettingNames lists the settings an owner may override.
func NodeSettingNames() []string {
	return []string{SettingTestsBeforeMerge, SettingMergeAuthority, SettingWorkerSandbox, SettingJudgeConsumers, SettingDeployRule, SettingAutonomy, SettingWakeOnMessage}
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
	keys := map[string]string{SettingJudgeConsumers: "charter.judge_consumers", SettingAutonomy: "charter.autonomy_mode", SettingWakeOnMessage: "charter.wake_on_message"}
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

// TestText is the tests-before-merge rule in plain words.
func (d MaturityDefaults) TestText() string {
	if d.pipelineTestText != "" {
		return d.pipelineTestText
	}
	testRule := d.TestsBeforeMerge
	switch testRule {
	case TestsOptional, TestsSuiteNewTests, TestsSuiteNewTestsReview:
	default:
		testRule = TestsSuite
	}
	suffix := strings.ReplaceAll(testRule, "-", "_")
	return d.settingText("delivery.test_text_" + suffix)
}

// These exported values are retained for older callers; the recipe owns them.
var (
	MergeFullText      = (settings.Snapshot{}).String("delivery.merge_text_full", settings.Where{})
	MergeDelegatedText = (MaturityDefaults{MergeAuthority: MergeDelegated}).MergeText()
	MergeAskText       = (settings.Snapshot{}).String("delivery.merge_text_ask", settings.Where{})
)

func MergeTextWithSettings(authority string, snap settings.Snapshot) string {
	return (MaturityDefaults{MergeAuthority: authority, recipe: &snap}).MergeText()
}

func (d MaturityDefaults) MergeText() string {
	if d.pipelineMergeText != "" {
		return d.pipelineMergeText
	}
	authority := d.MergeAuthority
	if authority == ShorthandCustom {
		authority = MergeAsk
	}
	if authority != MergeDelegated && authority != MergeAsk {
		authority = MergeFull
	}
	return d.settingText("delivery.merge_text_" + authority)
}
func (d MaturityDefaults) DeployText() string {
	if d.pipelineDeployText != "" {
		return d.pipelineDeployText
	}
	rule := d.DeployRule
	if rule == ShorthandCustom {
		rule = DeployOwner
	}
	if rule != DeployAsk && rule != DeployOwner {
		rule = DeployBrief
	}
	return d.settingText("delivery.deploy_text_" + rule)
}
func (d MaturityDefaults) ConsumerText() string {
	rule := d.JudgeConsumers
	if rule != JudgeFree && rule != JudgeStrict && rule != JudgeEscalate {
		rule = JudgeCharter
	}
	return d.settingText("charter.consumer_text_" + rule)
}

// RulesText is the short sentence a session of the node gets every turn and a
// worker gets in its brief. It is empty when the node has no maturity and no
// approval override.
func (d MaturityDefaults) RulesText() string { return d.RulesTextFor("") }

// RulesTextFor is RulesText for a session that is not the one who merges. A
// member of a repo that has a lead is told to hand its branch to that lead
// instead of the repo's merge rule, which only the lead (or the merger) acts on.
// An empty lead gives the plain rule.
func (d MaturityDefaults) RulesTextFor(memberOf string) string {
	level := d.Level
	if level == "" {
		if d.MergeAuthority != MergeAsk && d.MergeAuthority != MergeDelegated && d.DeployRule != DeployOwner && d.pipelineTestText == "" && d.pipelineMergeText == "" && d.pipelineDeployText == "" && d.pipelineReviewText == "" {
			return ""
		}
		level = "not set"
	}
	merge := d.MergeText()
	if memberOf != "" {
		merge = "hand your branch to your lead, " + memberOf + ", who merges"
	}
	text := fmt.Sprintf("maturity %s: %s; %s; %s", level, d.TestText(), merge, d.DeployText())
	if d.pipelineReviewText != "" {
		text += "; " + d.pipelineReviewText
	}
	return text
}

// MergeApproval is the approval a merge under a node's authority needs.
type MergeApproval struct {
	Authority string   `json:"authority"`
	Required  bool     `json:"required"`
	Written   bool     `json:"written"`
	Approvers []string `json:"approvers,omitempty"`
	Text      string   `json:"text"`
}

// MergeApprovalFor works out the merge authority of a node from its maturity
// and overrides. The delegates of a delegated node are the leads above it in
// the tree and the owner.
func MergeApprovalFor(g Graph, node string) MergeApproval {
	return MergeApprovalForWithSettings(g, node, settings.Snapshot{})
}
func MergeApprovalForWithSettings(g Graph, node string, snap settings.Snapshot) MergeApproval {
	var n *Node
	for i := range g.Nodes {
		if g.Nodes[i].Name == node {
			n = &g.Nodes[i]
			break
		}
	}
	var d MaturityDefaults
	if n == nil {
		d = NodeDefaultsWithSettings("", nil, snap, "")
		d.MergeAuthority = snap.String("delivery.merge_authority", settings.Where{})
	} else {
		d = NodeDefaultsWithSettings(n.Charter.Maturity, n.Settings, snap, node)
	}
	out := MergeApproval{Authority: d.MergeAuthority}
	switch d.MergeAuthority {
	case ShorthandCustom:
		out.Required = true
		out.Text = d.MergeText()
		if p, err := PipelineFromSettings(snap, node); err == nil {
			if approve, ok := p.Find(StepRef{Step: StepApprove, For: StepMerge}); ok && approve.Owner.Kind == OwnerNode {
				out.Approvers = []string{approve.Owner.Node}
				break
			}
		}
		out.Written = true
		out.Approvers = []string{"the owner"}
	case MergeDelegated:
		// Anyone above the node in the tree who holds merge may approve, and so
		// may the owner (decision 0089). The graph names the repo's lead.
		out.Required = true
		out.Approvers = []string{"the owner"}
		if n != nil && n.Lead != nil && n.Lead.ID != "" {
			out.Approvers = append(out.Approvers, n.Lead.ID)
		}
		out.Text = d.MergeText()
		if len(out.Approvers) > 1 {
			out.Text += " (" + strings.Join(out.Approvers[1:], ", ") + " leads this node)"
		}
	case MergeAsk:
		out.Required = true
		out.Written = true
		out.Approvers = []string{"the owner"}
		out.Text = d.MergeText()
	default:
		out.Text = d.MergeText()
	}
	return out
}

// ApprovalRequest is an action that needs the owner's written approval.
type ApprovalRequest struct {
	Action         string `json:"action"`
	Recommendation string `json:"recommendation,omitempty"`
}

// WrittenApprovalNote is the note only agent-net can write for an approved
// action. It names one action: a different commit needs a new approval.
func WrittenApprovalNote(owner, action string, at time.Time) string {
	return fmt.Sprintf("%s approved: %s, %s", owner, action, at.UTC().Format(time.RFC3339))
}
