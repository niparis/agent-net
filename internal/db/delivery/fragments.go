// Package delivery holds the SQL fragments that the delivery statements share:
// the session, holder and notice predicates, and the change column list. A
// fragment is written for table aliases, so each statement that uses one is
// built in dynamic.go. sqlc cannot read these, so they stay as Go strings.
package delivery

// StepNodePrefix starts the gateway_state key "step_node:<change>/<node>" that
// says node did a node step of the change. A done step keeps no task, so this
// key and the open tasks are what OwnsOtherStepSQL reads. A slash cannot occur
// in a node name.
const StepNodePrefix = "step_node:"

// OwnsOtherStepSQL is true when session a owns a step of change c that is not
// a caller step, done or open: it is the project's merger, or the node that
// owns a node step of the change. Such a session does its own step. It is not
// handed the caller's steps, and may not act on them, so one session does not
// accept, test and merge the same change. The one exception is the lead
// session of the caller's agent while the caller's session is gone: it stands
// for the caller, and may close the change but not pass an approval. It uses
// a separate identity check that does not grant claim or pass rights.
func OwnsOtherStepSQL(a string) string {
	node := `COALESCE(` + a + `.repo_id,NULLIF(` + a + `.repo_project,''),` + a + `.announced_project)`
	return `(` + MergerSessionSQL(a) + `
 OR EXISTS(SELECT 1 FROM delivery_step_tasks o WHERE o.change_id=c.id AND o.owner_node NOT LIKE '/%' AND o.owner_node=` + node + `)
 OR EXISTS(SELECT 1 FROM gateway_state d WHERE d.key='` + StepNodePrefix + `'||c.id||'/'||` + node + `))`
}

// LiveSessionSQL is a session that can act on delivery steps.
var LiveSessionSQL = LiveSessionSQLFor("x")

// LiveSessionSQLFor writes the same check for another table alias.
func LiveSessionSQLFor(alias string) string {
	return alias + `.online=1 AND ` + alias + `.worker='' AND ` + alias + `.harness NOT IN ('owner','bot','cto')`
}

// Resolve each holder once per query so statements can be reused across passes.
const CallerHoldersSQL = `caller_leads(data) AS (VALUES(?)), holders AS MATERIALIZED (
 SELECT t.rowid AS task, CASE WHEN t.step IN ('accept','review') THEN COALESCE(
 (SELECT value FROM json_each((SELECT data FROM caller_leads)) WHERE key=c.caller),c.caller) ELSE c.caller END AS id
 FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision)`

// The holder alias h is shared by task reads and the single-change check.
// Prefer the holder itself, then another live session of its agent.
const CallerHolderAgent = `COALESCE((SELECT a.agent_id FROM sessions a WHERE a.id=h.id),'')`

// CallerHolderGone is true when the session that holds the caller's step is no
// longer live. The agent's lead then stands for it, so a caller that is gone
// does not leave its steps with nobody who may act.
var CallerHolderGone = `NOT EXISTS(SELECT 1 FROM sessions hx WHERE hx.id=h.id AND ` + LiveSessionSQLFor("hx") + `)`

// CallerAgentLead is true when the session alias is the lead session of its
// agent. A merger is never the lead here: the merger does not judge its own
// change (decision 0208).
func CallerAgentLead(alias string) string {
	return `(SELECT la.lead_session FROM agents la WHERE la.id=` + alias + `.agent_id)=` + alias + `.id AND NOT ` + MergerSessionSQL(alias)
}

var CallerAgentSession = LiveSessionSQL + ` AND ` + CallerHolderAgent + `<>'' AND x.agent_id=` + CallerHolderAgent + ` AND NOT ` + OwnsOtherStepSQL("x")
var CallerHolderLive = `EXISTS(SELECT 1 FROM sessions x WHERE (x.id=h.id AND ` + LiveSessionSQL + `) OR (` + CallerAgentSession + `))`
var CallerLiveSession = `COALESCE((SELECT x.id FROM sessions x WHERE x.id=h.id AND ` + LiveSessionSQL + `),
 (SELECT x.id FROM sessions x WHERE ` + CallerAgentSession + ` ORDER BY x.last_seen DESC,x.id LIMIT 1))`
var CallerHolderActs = `(s.id=h.id OR (` + CallerHolderAgent + `<>'' AND s.agent_id=` + CallerHolderAgent + ` AND NOT ` + OwnsOtherStepSQL("s") + `))`

// SessionRepoSQL is shared with queries that run inside a transaction, where
// calling the resolver on the store's single database connection would block.
const SessionRepoSQL = `COALESCE(s.repo_id,NULLIF(s.repo_project,''),s.announced_project)`

// MergerSessionSQL is true when session alias s is the merger registered for
// change alias c: the repo's one merger session. The change's machine does
// not matter, since every change branch is pushed to origin.
func MergerSessionSQL(s string) string {
	return `EXISTS(SELECT 1 FROM repos pm WHERE pm.id=c.project AND pm.merger_session=` + s + `.id)`
}

// RepoTopAgentOfSQL is the lead of the Repo named by a SQL expression.
func RepoTopAgentOfSQL(repo string) string {
	return `COALESCE((SELECT lead_agent_id FROM repos lr WHERE lr.id=` + repo + `),'')`
}

// SessionNoticeSQL is the id of the notice task t sent to session s, or NULL.
const SessionNoticeSQL = `(SELECT value FROM json_each(t.notices) WHERE key=s.id)`

const ChangeColumns = `id, project, machine, branch, target_branch, base_commit, head_commit, uncommitted, revision, origin, caller, title, difficulty, state, merged_commit, created_at, updated_at, done`
