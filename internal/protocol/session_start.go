package protocol

import (
	"strconv"
	"strings"
	"time"
)

const (
	OpSessionStop     = "session_stop"
	OpSessionResume   = "session_resume"
	OpSessionStart    = "session_start"
	OpSessionStartGet = "session_start_get"
)

// Gateway frames that relay an owner session action to the machine that holds
// the project or the session. They come from the owner's machine and carry the
// owner session ID. The gateway checks it and asks the target machine; that
// machine checks the flag again against the gateway.
const (
	FrameSessionStart              = "session.start"
	FrameSessionProposalStart      = "session.proposal_start"
	FrameSessionProposalClone      = "session.proposal_clone"
	FrameSessionResume             = "session.resume"
	FrameSessionWake               = "session.wake"
	FrameSessionWakeRebind         = "session.wake_rebind"
	FrameSessionResumeRebind       = "session.resume_rebind"
	FrameSessionReplace            = "session.replace"
	FrameSessionOwnerReplace       = "session.owner_replace"
	FrameSessionStop               = "session.stop"
	FrameSessionGet                = "session.get"
	FrameSessionOwnerStart         = "session.owner_start"
	FrameSessionOwnerProposalStart = "session.owner_proposal_start"
	FrameSessionOwnerProposalClone = "session.owner_proposal_clone"
	FrameSessionOwnerResume        = "session.owner_resume"
	FrameSessionOwnerStop          = "session.owner_stop"
	FrameSessionOwnerGet           = "session.owner_get"
)

// FrameSessionStopped tells the gateway that the owner or the CTO stopped a
// session of this machine on purpose, so no message wakes it.
const FrameSessionStopped = "session.stopped"

// The Folder choices of the New session form. Empty means FolderProject, so
// a request from an older TUI still starts in the project folder. FolderWorktree
// makes a new git worktree next to the project and starts the session there.
const (
	FolderProject  = "project"
	FolderWorktree = "worktree"
)

// OwnerWorktreeProject is the project part of an owner session's worktree
// branch. A branch name cannot hold spaces or every character git refuses, so
// those become a single hyphen.
func OwnerWorktreeProject(project string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.TrimSpace(project) {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.'
		if ok {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	name := b.String()
	for strings.Contains(name, "..") {
		name = strings.ReplaceAll(name, "..", ".")
	}
	name = strings.Trim(name, "-.")
	if name == "" {
		name = "session"
	}
	return name
}

// OwnerWorktreeBranchPrefix is the start of the automatic branch names of a
// project's owner worktrees: agent-net/<project>-.
func OwnerWorktreeBranchPrefix(project string) string {
	return "agent-net/" + OwnerWorktreeProject(project) + "-"
}

// OwnerWorktreeBranch is agent-net/<project>-<n>, the branch of an owner
// session's worktree.
func OwnerWorktreeBranch(project string, n int) string {
	return OwnerWorktreeBranchPrefix(project) + strconv.Itoa(n)
}

// SessionStartRequest starts an owner session in a known project.
// Empty Harness means Claude; empty Model keeps the harness default. NodeID
// picks the machine when the project is on another one; empty means the local
// machine. Folder is the folder choice of the form and is carried to the
// machine that runs the start. Branch names the new worktree's branch; empty
// asks the machine for the lowest free agent-net/<project>-<n>.
type SessionStartRequest struct {
	// AgentID selects the lasting Agent. Empty keeps the Repo owner default.
	AgentID string `json:"agent_id,omitempty"`
	// Name is the owner's name for the new session (decision 0033). The
	// daemon applies it once the session registers, as session_rename does.
	// Empty keeps the automatic name.
	Name   string `json:"name,omitempty"`
	Remote string `json:"remote,omitempty"`
	Merger bool   `json:"merger,omitempty"`
	// MCPProfile selects the MCP server access profile for a managed role
	// launch ("agent" or "cto"). "cto" is accepted only for local daemon role
	// launches and refused for untrusted or relayed callers.
	MCPProfile string `json:"mcp_profile,omitempty"`
	// AutoMemoryOff disables the harness's built-in auto memory for this launch
	// when a managed role requests it.
	AutoMemoryOff bool `json:"auto_memory_off,omitempty"`
	// FullPower grants unattended role permissions on the target harness.
	FullPower bool `json:"full_power,omitempty"`
	// InitialPrompt is an optional role system/developer instruction block
	// attached to the launch.
	InitialPrompt string `json:"initial_prompt,omitempty"`
	// RoleSkills lists extra role-scoped skills for the launch.
	RoleSkills   []string `json:"role_skills,omitempty"`
	Project      string   `json:"project"`
	Harness      string   `json:"harness,omitempty"`
	Model        string   `json:"model,omitempty"`
	FirstMessage string   `json:"first_message,omitempty"`
	// FirstMessageByOwner says the owner wrote FirstMessage in the owner's
	// TUI or command line. The daemon that takes the request sets it; a value
	// in the request is not trusted. A relay keeps it, so the machine that
	// runs the start knows. Without it the text never counts as the owner's
	// words: a machine that does not send it loses words, it never adds them.
	FirstMessageByOwner bool `json:"first_message_by_owner,omitempty"`
	// FirstMessageFrom is the session that wrote FirstMessage when the owner
	// did not. The daemon that takes the request sets it, and the message goes
	// out from that session. It never crosses the wire: a relayed start
	// leaves the message with the machine that holds its writer.
	FirstMessageFrom string `json:"-"`
	// FirstMessageWriter names the session that wrote FirstMessage for a start
	// that passes it as the harness's first prompt (agy -i). It only labels the
	// prompt: nothing is sent from that session. FirstMessageFrom never crosses
	// the wire, so a relayed start carries the writer here, and the machine
	// that runs the start would otherwise not know who wrote the text.
	FirstMessageWriter string `json:"first_message_writer,omitempty"`
	// FirstMessageWriterCTO says that writer is the CTO session, which the
	// label then marks as model output.
	FirstMessageWriterCTO bool `json:"first_message_writer_cto,omitempty"`
	// Requester is the session told when a relayed start fails after it was
	// answered as started. The daemon that relays the start sets it.
	Requester string `json:"requester,omitempty"`
	// FirstMessageID is the message ID that a relayed prompt start names, so
	// the started session can reply. The daemon that holds the writer picks it
	// and stores the message under it once the session is up.
	FirstMessageID string `json:"first_message_id,omitempty"`
	NodeID         string `json:"node_id,omitempty"`
	Folder         string `json:"folder,omitempty"`
	Branch         string `json:"branch,omitempty"`
	// Path is a folder typed in the Project field. It must be absolute or
	// start with ~, and it is checked on the machine that runs the start.
	// Project is empty for a path start.
	Path string `json:"path,omitempty"`
	// Create is the owner's yes to creating Path with git init when it does
	// not exist. Without it the start answers status "needs_create".
	Create bool `json:"create,omitempty"`
	// TrustClaude is the owner's yes to trusting an existing folder for
	// Claude Code. Without it an untrusted folder answers "needs_trust".
	TrustClaude bool `json:"trust_claude,omitempty"`
	// TrustFolder is the yes to trusting the folder for a harness that takes
	// the trust on its command line, not in a file (agy). The CTO's trust:true
	// and the owner's verified words set it; a flag in the CTO's own arguments
	// is dropped.
	TrustFolder bool `json:"trust_folder,omitempty"`
	// Yolo starts an agy or Claude owner session with the harness's own
	// permission skip (--dangerously-skip-permissions). Only the CTO's session
	// tools set it. The daemon keeps it for the conversation, so a later
	// automatic resume passes it again until a CTO restart without it.
	Yolo *bool `json:"yolo,omitempty"`
	// MCPServers is "approve" or "disable". Before a Claude session starts, the
	// machine records that choice for the .mcp.json servers Claude Code would
	// load in the session folder (decision 0096). Empty records nothing.
	MCPServers string `json:"mcp_servers,omitempty"`
	// CTOProposal asks the destination to enforce proposal-specific folder limits.
	CTOProposal bool `json:"cto_proposal,omitempty"`
	// HerdrSocket names the owner's local Herdr server, if the TUI is in one.
	HerdrSocket string `json:"herdr_socket,omitempty"`
	HerdrPaneID string `json:"herdr_pane_id,omitempty"`
	// HerdrClient asks the target to host the view for a remote herdr client.
	HerdrClient bool `json:"herdr_client,omitempty"`
}

// SessionStartRelay is "session.start" from the owner's machine. The gateway
// fills the target when NodeID is empty by resolving the project.
type SessionStartRelay struct {
	Owner  string `json:"owner_session"`
	NodeID string `json:"node_id,omitempty"`
	SessionStartRequest
}

// SessionRelay is "session.resume", "session.stop" or "session.get" from the
// owner's machine.
type SessionRelay struct {
	Owner         string `json:"owner_session"`
	NodeID        string `json:"node_id,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	StartID       string `json:"start_id,omitempty"`
	Restart       bool   `json:"restart,omitempty"`
	ResumeOffline bool   `json:"resume_offline,omitempty"`
	// TrustFolder is the yes to trusting an agy session's folder on this
	// resume (see SessionResumeRequest.TrustFolder).
	TrustFolder bool `json:"trust_folder,omitempty"`
	// Yolo carries the permission-skip choice of a resume or restart to the
	// machine that holds the session (see SessionResumeRequest.Yolo).
	Yolo *bool `json:"yolo,omitempty"`
	// Model overrides the session's stored model on this resume. Empty keeps
	// the session's durable model (requested_model, or else last reported model).
	Model string `json:"model,omitempty"`
	// Requester is the session told when the resumed session cannot run (see
	// SessionStartRequest.Requester).
	Requester string `json:"requester,omitempty"`
}

// SessionOwnerRequest is the gateway's frame to the machine that owns the
// project or session. FromNode is the machine the owner session belongs to.
// The target checks both fields against the gateway before it acts.
type SessionOwnerRequest struct {
	Owner    string `json:"owner_session"`
	FromNode string `json:"from_node"`
	SessionStartRequest
	SessionID     string `json:"session_id,omitempty"`
	StartID       string `json:"start_id,omitempty"`
	Restart       bool   `json:"restart,omitempty"`
	ResumeOffline bool   `json:"resume_offline,omitempty"`
}

type SessionStartQuery struct {
	ID string `json:"id"`
}

// StartedSession is separate from a worker. It has no owner agent, brief,
// deadline or cleanup rules. SessionID is filled after normal registration.
type StartedSession struct {
	// LimitReserved is local launch bookkeeping; it is not sent to the UI.
	LimitReserved bool `json:"-"`
	// Local-only composable role launch options carried from SessionStartRequest
	// into the harness launchers; never sent over the wire.
	MCPProfile    string   `json:"-"`
	AutoMemoryOff bool     `json:"-"`
	FullPower     bool     `json:"-"`
	InitialPrompt string   `json:"-"`
	RoleSkills    []string `json:"-"`
	// Yolo says this start runs agy or Claude with the harness's own
	// permission skip, and must keep it for the conversation. Local only.
	Yolo            bool            `json:"-"`
	SuggestedChange *SettingsChange `json:"suggested_change,omitempty"`
	AgentID         string          `json:"agent_id,omitempty"`
	// StartName is the name asked for at start. It is local bookkeeping.
	StartName string `json:"-"`
	// NameError says the session started but the gateway refused its name,
	// for example because another live session has it. The session keeps its
	// automatic name and its Agent.
	NameError  string `json:"name_error,omitempty"`
	Type       string `json:"type,omitempty"`
	Background bool   `json:"background,omitempty"`
	ID         string `json:"id"`
	Status     string `json:"status"` // starting, started, failed
	NodeID     string `json:"node_id"`
	Hostname   string `json:"hostname,omitempty"`
	// User is the login name of the machine that holds the session, when the
	// start crosses to another machine. The asking machine uses it in the ssh
	// target of the result line, also when the start has no enter plan. An
	// older daemon sends none.
	User    string `json:"user,omitempty"`
	Harness string `json:"harness"`
	Project string `json:"project"`
	Path    string `json:"path"`
	Branch  string `json:"branch,omitempty"`
	Model   string `json:"model,omitempty"`
	// EnterNote says how Enter reaches a session on another machine, for the
	// result line after a start with a first message. Empty on this machine.
	EnterNote string `json:"enter_note,omitempty"`
	// Resumes is the session a resume started from. It is local bookkeeping
	// for the restart that must keep the session ID, and is never sent.
	Resumes string `json:"-"`
	// Attached says a resume started nothing: the session was already running
	// here, and the resume registered it with the gateway again.
	Attached  bool       `json:"attached,omitempty"`
	StartedAt int64      `json:"started_at"`
	JobID     string     `json:"job_id,omitempty"`
	NativeID  string     `json:"native_id,omitempty"`
	SessionID string     `json:"session_id,omitempty"`
	Error     string     `json:"error,omitempty"`
	EnterPlan *EnterPlan `json:"enter_plan,omitempty"`
	// ErrorCode is a reason code a caller can act on, for example
	// "mcp_approval_needed". Error holds the words.
	ErrorCode string `json:"error_code,omitempty"`
	// JobAlive says the Claude background job of a failed start still runs.
	// JobID names it.
	JobAlive bool `json:"job_alive,omitempty"`
	// MCPServers lists the servers a failed start waits for approval of.
	MCPServers []MCPServerInfo `json:"mcp_servers,omitempty"`
	// TrustMCPServers names the servers of the folder's own .mcp.json that a
	// needs_trust answer's trust click also approves.
	TrustMCPServers []string `json:"trust_mcp_servers,omitempty"`
	// MCPChoice is the choice recorded before this start, when one was asked for.
	MCPChoice *MCPChoiceResult `json:"mcp_choice,omitempty"`
	// Requester is the session that asked for the start and is told when it
	// fails. It is local bookkeeping and is not sent anywhere.
	Requester string `json:"-"`
	// LaunchedAt is when this daemon launched the harness, for a harness whose
	// first turn is checked (Claude). Local only.
	LaunchedAt time.Time `json:"-"`
	// Actor is the CTO actor of the start, empty for the owner. Local only.
	Actor string `json:"-"`
	// UnsentFirstMessage is the first message of a start that could not send
	// it from its writer. agent-net never sends it as the owner instead, so
	// the text stays here for whoever asked for the start.
	UnsentFirstMessage string `json:"unsent_first_message,omitempty"`
}

// SessionResumeRequest identifies an offline conversation. NodeID is the
// machine that holds it, when the caller knows it; empty lets the daemon or
// the gateway resolve it.
type SessionResumeRequest struct {
	SessionID   string `json:"session_id"`
	NodeID      string `json:"node_id,omitempty"`
	HerdrSocket string `json:"herdr_socket,omitempty"`
	HerdrPaneID string `json:"herdr_pane_id,omitempty"`
	// MoveToBackground asks to end the foreground client of a live Claude
	// session on this machine and resume it as a background job, keeping the
	// session ID.
	MoveToBackground bool `json:"move_to_background,omitempty"`
	// TrustFolder is the yes to trusting the folder of an agy session on this
	// resume, as a start's trust_folder is. It keeps the trust for later resumes.
	// The CTO's trust:true and the owner's verified words set it; other
	// harnesses ignore it.
	TrustFolder bool `json:"trust_folder,omitempty"`
	// Yolo turns the harness's own permission skip on or off for this resume
	// of an agy or Claude session. nil leaves the session's record as it is;
	// true turns it on; false turns it off. Only the CTO's session tools set it.
	Yolo *bool `json:"yolo,omitempty"`
	// Model overrides the session's stored model on this resume. Empty keeps
	// the session's durable model (requested_model, or else last reported model).
	Model string `json:"model,omitempty"`
}

// SessionStopResult describes the harness stop without removing the conversation.
type SessionStopResult struct {
	Note string `json:"note"`
}

// SessionResumeRebind keeps the gateway record of a resumed session when the
// harness gave the resumed conversation a new native ID. The session ID stays;
// only the harness handle moves.
type SessionResumeRebind struct {
	SessionID string `json:"session_id"`
	NativeID  string `json:"native_id"`
}

// SessionReplace moves a restarted session's work to the session a new
// conversation registered, when keeping the old ID is not possible.
type SessionReplace struct {
	SessionID    string `json:"session_id"`
	NewSessionID string `json:"new_session_id"`
}

// SessionOwnerReplace asks the gateway to repair a restart that already
// orphaned a session. The owner's command line may be on any machine, and so
// may the new session: the work follows the conversation. Actor is "cto" when
// the CTO asked, so the log line says who moved the work.
type SessionOwnerReplace struct {
	OldSession string `json:"old_session"`
	NewSession string `json:"new_session"`
	Actor      string `json:"actor,omitempty"`
}

// SessionAgentReservation is an owner-authorized selection for a future session.
// NativeID may be empty for validation before launch.
type SessionAgentReservation struct {
	Failed  bool   `json:"failed,omitempty"`
	Project string `json:"project,omitempty"`
	// Ref and Cwd prepare a durable launch hold before its native ID exists.
	Ref      string `json:"start_ref,omitempty"`
	Cwd      string `json:"cwd,omitempty"`
	Owner    string `json:"owner_session"`
	AgentID  string `json:"agent_id"`
	Harness  string `json:"harness"`
	NativeID string `json:"native_id,omitempty"`
}

// SessionStartFailure is the daemon's report that a start it answered as
// starting did not start. The gateway records it as an event.
type SessionStartFailure struct {
	NoticeOnly bool   `json:"notice_only,omitempty"`
	Requester  string `json:"requester,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
	Hostname   string `json:"hostname,omitempty"`
	Owner      string `json:"owner_session"`
	StartID    string `json:"start_id"`
	Project    string `json:"project,omitempty"`
	Harness    string `json:"harness,omitempty"`
	Error      string `json:"error,omitempty"`
}

// RepoStartReservation reserves a place during an agent-net session launch.
// NativeID binds the place to the exact harness session; Release cancels it.
type RepoStartReservation struct {
	Owner    string `json:"owner"`
	Ref      string `json:"ref"`
	Project  string `json:"project"`
	Harness  string `json:"harness"`
	NativeID string `json:"native_id,omitempty"`
	Release  bool   `json:"release,omitempty"`
	Check    bool   `json:"check,omitempty"`
}

type RepoStartResult struct {
	Reserved        bool            `json:"reserved,omitempty"`
	Status          string          `json:"status,omitempty"`
	Error           string          `json:"error,omitempty"`
	SuggestedChange *SettingsChange `json:"suggested_change,omitempty"`
}

// FrameMessagePrompt records a message that is already in the recipient's first
// prompt (MsgSend.PromptID). A separate frame makes an older gateway refuse it,
// not deliver the text a second time.
const FrameMessagePrompt = "msg.record_prompt"
