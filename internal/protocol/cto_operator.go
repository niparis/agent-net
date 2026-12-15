package protocol

import "strings"

// CTOOperatorReads and CTOOperatorChanges are the owner operations exposed by
// settings_change area operator. The private CTO process check is still required.
// Consent completion and UI transport acknowledgements are deliberately absent.
const (
	OpWorkerFloorsReset = "worker_floors_reset"
	OpMergerGet         = "merger_get"
	OpMergerRestore     = "merger_restore"
	OpAppsPublicRestore = "apps.public.restore"
	// OpDeliveryOwnerAnswer completes an @owner delivery step, or an owner
	// merge approval, on the owner's quoted words (decision 0196).
	OpDeliveryOwnerAnswer = "delivery_owner_answer"
	// OpLoopResume restarts a paused loop on the owner's quoted words
	// (decision 0196).
	OpLoopResume = "loop_resume"
)

const CTOOperatorReads = `info nodes list projects events message_status workers project_display_get sessions_archived worker_log apps.pending
merger_get session_start_get outcome_inbox
usage usage_top session_text counts conversations conversation_messages graph_view
session_agent_list integrations_get hidden_get timezone_get
protected_providers_get worker_floors_get worker_providers_get difficulty_get scores_get scores_weekly
worker_rotation_get difficulty_judge_pick cto_graph_history held_list
graph_get charter_history edge_history node_settings_get settings_owner_read changes_owner_find picker_get
friction_find`

const CTOOperatorChanges = `sessions_archive cto_enter cto_send session_enter session_pin gateway_backup
session_stop session_resume session_agent_set notes_copy notes_uncopy hidden_set timezone_set
worker_floors_set worker_floors_reset difficulty_set delivery_owner_set merger_set merger_restore changes_owner_report worker_defect bar_edit
permission_apply friction_mark edge_set delivery_owner_answer loop_resume`

// CTOOperatorMethods is an explicit allowlist, shared by schema generation and
// daemon dispatch. It never accepts arbitrary daemon methods or consent approval.
func CTOOperatorMethods() map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Fields(CTOOperatorReads) {
		out[name] = true
	}
	for _, name := range strings.Fields(CTOOperatorChanges) {
		out[name] = false
	}
	return out
}

// OrderInfo is what agent-net knows about an order when it delivers it.
type OrderInfo struct {
	Lead  string // the sender's name
	Name  string // repo name
	Above string // who decides one level above the lead, for example "the owner"
}

// CTOOwnerWordsActor is the actor of an owner-only CTO action (node_remove,
// repo_archive, agent_tombstone, machine_remove, machine_rotate) that the
// owner's verified words approved (decision 0165). The daemon sends it after
// it checked the quote; the gateway accepts it as the owner's authority and
// keeps it in the history, so the change is known to be the CTO's.
const CTOOwnerWordsActor = "owner (CTO on the owner's words)"
