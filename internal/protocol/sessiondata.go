package protocol

import "fmt"

// This file holds the types for the data a session owner can ask for: how
// much CPU and memory each machine and session uses, what happens inside a
// session, and how many sessions are online. See decision 0007.

// ---- CPU and memory ----

// UsageSampleSeconds and UsageWindowSeconds are how often a daemon samples and
// how far back its averages go. UsageReportSeconds is how often it reports to
// the gateway.
const (
	UsageReportSeconds = 10
	// UsageStaleSeconds is the age after which a reader treats a report as
	// unknown (a few missed reports).
	UsageStaleSeconds = 45
)

// MachineUsage is what a daemon reports about its machine. The "Avg" figures
// cover the last UsageWindowSeconds.
type MachineUsage struct {
	Cores int `json:"cores"`
	// DiskFree is the free space in bytes on the filesystem containing the
	// daemon user's home directory.
	DiskFree uint64 `json:"disk_free,omitempty"`
	// CPU is the share of all cores in use, 0 to 100.
	CPU     float64 `json:"cpu"`
	CPUAvg  float64 `json:"cpu_avg"`
	MemUsed uint64  `json:"mem_used"` // bytes
	// MemUsedAvg is the average of MemUsed over the window.
	MemUsedAvg uint64     `json:"mem_used_avg"`
	MemTotal   uint64     `json:"mem_total"`
	Load       [3]float64 `json:"load"` // 1, 5 and 15 minutes
	Procs      int        `json:"procs"`
	// Samples is how many CPU samples the averages cover. 0 means the daemon
	// has no CPU figure yet.
	Samples int `json:"samples"`
}

// TreeUsage is one process tree: a root process and all its descendants. It
// belongs to one session, except for OpenCode, where one service process hosts
// many sessions. Then Shared is true, Sessions lists them all, and the figures
// are for the whole service. They are never divided between the sessions.
type TreeUsage struct {
	PID      int      `json:"pid"`
	Harness  string   `json:"harness"`
	Sessions []string `json:"sessions"`
	Shared   bool     `json:"shared,omitempty"`
	// CPU is a percentage of one core: 100 is one full core, and a tree that
	// uses three cores shows 300.
	CPU     float64 `json:"cpu"`
	CPUAvg  float64 `json:"cpu_avg"`
	RSS     uint64  `json:"rss"` // bytes, summed over the tree
	RSSAvg  uint64  `json:"rss_avg"`
	Procs   int     `json:"procs"`
	Samples int     `json:"samples"`
}

// TestSlotUsage is a machine's test slot: whether a suite holds it, who holds
// it, the parallel count a suite gets, and who waits in the queue. HeldBy and
// the queue are session IDs and names, so a step task can say another
// session's suite is running. Nil from an older daemon.
type TestSlotUsage struct {
	Held       bool   `json:"held"`
	HeldBy     string `json:"held_by,omitempty"`
	HeldByName string `json:"held_by_name,omitempty"`
	Class      string `json:"class,omitempty"`
	Draining   bool   `json:"draining,omitempty"`
	// Parallel is the holder's parallel count, or the count the next suite
	// would get when the slot is free.
	Parallel int              `json:"parallel"`
	Queued   []TestSlotWaiter `json:"queued,omitempty"`
}

// TestSlotWaiter is one suite that waits for the machine's test slot.
type TestSlotWaiter struct {
	SessionID string `json:"session_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Class     string `json:"class,omitempty"`
}

// UsageReport is the "node.usage" request: a daemon's report to the gateway,
// about every UsageReportSeconds. Small by design; the top lists are not in it.
type UsageReport struct {
	Machine  MachineUsage   `json:"machine"`
	TestSlot *TestSlotUsage `json:"test_slot,omitempty"`
	Trees    []TreeUsage    `json:"trees"`
	// Workers is the machine's worker load. Nil from an older daemon.
	Workers *WorkerLoad `json:"workers,omitempty"`
	// Quotas is the newest quota-axi reading of the machine. Nil when the
	// owner turned the integration off, when quota-axi is not installed and
	// could not be installed, or before the first reading.
	Quotas *Quotas `json:"quotas,omitempty"`
	// QuotaCopy is the selected executable, including before a first reading.
	QuotaCopy *QuotaCopy `json:"quota_copy,omitempty"`
	// QuotaError is the latest quota-axi command failure, if any.
	QuotaError string `json:"quota_error,omitempty"`
	// QuotaNote explains why no quota reading can be made yet, for example
	// that Node 22.19 or newer is missing. The TUI shows it in the Quotas tab
	// when there is nothing to show.
	QuotaNote string `json:"quota_note,omitempty"`
}

// Room values of WorkerLoad: why a machine has no room for another worker, or
// "ok".
const (
	RoomOK        = "ok"
	RoomCPU       = "cpu"
	RoomMem       = "mem"
	RoomCap       = "cap"       // the hard cap of workers is reached
	RoomGap       = "gap"       // a worker started less than a minute ago
	RoomMeasuring = "measuring" // the daemon has not measured the machine long enough
	RoomGate      = "gate"      // a gate slot is waiting or running
)

// WorkerLoad is a machine's worker count and admission state (decision 0018).
type WorkerLoad struct {
	Running int `json:"running"`
	// Room is RoomOK, or the first reason that stops a new worker.
	Room string `json:"room"`
	// Headroom ranks machines for a start: the smaller of the free memory
	// share and the free CPU share a new worker would leave, 0 to 1. Zero or
	// less means no room. It is -1 when the daemon cannot say.
	Headroom float64 `json:"headroom"`
	// Reason is the sentence that goes with Room, for example "CPU 5-min
	// average 82% on 8 cores (target 75%)". Empty when Room is ok.
	Reason string `json:"reason,omitempty"`
}

// QueuedWorker is a start that waits at the gateway for a machine with room.
type QueuedWorker struct {
	QueueID  string `json:"queue_id"`
	Position int    `json:"position"`
	Hostname string `json:"hostname,omitempty"`
	Harness  string `json:"harness"`
	Model    string `json:"model,omitempty"`
	Owner    string `json:"owner"`
	Project  string `json:"project"`
	// QueuedAt is Unix seconds.
	QueuedAt int64 `json:"queued_at"`
	// Reason is why it waits now.
	Reason string `json:"reason,omitempty"`
}

// RoomText is a short phrase for a WorkerLoad.
func (w WorkerLoad) RoomText() string {
	room := w.Room
	if room == "" {
		room = "?"
	}
	return fmt.Sprintf("workers %d running \u00b7 room: %s", w.Running, room)
}

// UsageNode is one machine in the answer to "query.usage".
type UsageNode struct {
	NodeID   string `json:"node_id"`
	Hostname string `json:"hostname"`
	// AgeSeconds is the time since the machine's last report. A machine that
	// sent none (an older agent-net) is not listed.
	AgeSeconds int64       `json:"age_s"`
	Usage      UsageReport `json:"usage"`
}

// UsageAnswer is the answer to "query.usage".
type UsageAnswer struct {
	Nodes []UsageNode `json:"nodes"`
	// Queue lists the starts that wait for room, first in line first.
	Queue []QueuedWorker `json:"queue,omitempty"`
}

// ProcUsage is one process in a top list.
type ProcUsage struct {
	PID int    `json:"pid"`
	Cmd string `json:"cmd"`
	// Args are the first 80 characters of the command line with secrets masked.
	Args string  `json:"args"`
	CPU  float64 `json:"cpu"` // percent of one core over the last sample interval
	RSS  uint64  `json:"rss"`
}

// UsageTop is the heaviest processes of one session's tree. It is only sent on
// request.
type UsageTop struct {
	SessionID string      `json:"session_id"`
	Tree      TreeUsage   `json:"tree"`
	ByCPU     []ProcUsage `json:"by_cpu"`
	ByRSS     []ProcUsage `json:"by_rss"`
}

// QueryUsageTop asks for the top lists of one session.
type QueryUsageTop struct {
	SessionID string `json:"session_id"`
}

// ---- what happens inside a session ----

// Text limits. They are the same for every harness. The daemon enforces them
// on what a harness returns, so a plugin cannot widen them.
const (
	TextDefaultLimit = 50
	TextMaxLimit     = 200
	// TextMaxEntry is the longest text of one entry, in characters.
	TextMaxEntry = 2000
)

// Roles of an entry.
const (
	RoleUser       = "user"
	RoleAssistant  = "assistant"
	RoleToolCall   = "tool_call"
	RoleToolResult = "tool_result"
)

// ValidRole tells whether s is a role of an entry.
func ValidRole(s string) bool {
	return s == RoleUser || s == RoleAssistant || s == RoleToolCall || s == RoleToolResult
}

// TextQuery asks for the recent conversation of one session. At most one of
// Before and After is set.
type TextQuery struct {
	SessionID string `json:"session_id"`
	// Limit is how many entries to return: TextDefaultLimit when 0, at most
	// TextMaxLimit.
	Limit int `json:"limit,omitempty"`
	// Before is the Older cursor of an earlier answer: return the entries
	// before it (paging back).
	Before string `json:"before,omitempty"`
	// After is the Newer cursor of an earlier answer: return the entries after
	// it (following).
	After string `json:"after,omitempty"`
	// Sidechain also returns the entries of sub-agents. Claude Code only.
	Sidechain bool `json:"sidechain,omitempty"`
}

// EnterRequest is OpSessionEnter: how can the owner take over the terminal for
// one session? (decision 0002, W16)
type EnterRequest struct {
	SessionID string `json:"session_id"`
	// HerdrSocket is the value of $HERDR_SOCKET_PATH when the asking terminal
	// runs inside herdr (HERDR_ENV=1), else "". That herdr is the owner's, so
	// the daemon only reads it and never opens anything there (decision 0154).
	HerdrSocket string `json:"herdr_socket,omitempty"`
	// HerdrPaneID is the pane containing the asking TUI, when known.
	HerdrPaneID string `json:"herdr_pane_id,omitempty"`
	// HerdrClient is set by the daemon of the asking machine when it has a
	// herdr binary that can run `herdr --remote`. A session on another machine
	// then answers a herdr pane for it, so the asking machine can use herdr's
	// own remote client instead of an ssh attach. The TUI and the CLI do not
	// set it.
	HerdrClient bool `json:"herdr_client,omitempty"`
	// HerdrVersion is the herdr version of the asking machine, so the machine
	// that holds the session can update an older herdr before it answers.
	HerdrVersion string `json:"herdr_version,omitempty"`
}

// EnterPlan answers OpSessionEnter. OpenedHerdr means the daemon already opened
// the session. Otherwise a front end runs Argv in Dir with Env added and comes
// back when it ends. When Argv is empty, Note explains the result.
type EnterPlan struct {
	// SharedCodexView marks a local plan whose viewer joins the shared Codex server.
	SharedCodexView bool     `json:"-"`
	Argv            []string `json:"argv,omitempty"`
	Dir             string   `json:"dir,omitempty"`
	Name            string   `json:"name,omitempty"`
	// Env is added to the environment of the command. It holds secrets of a
	// private worker server, so it only comes for a session on the asking
	// machine and never crosses the gateway.
	Env map[string]string `json:"env,omitempty"`
	// Host is the machine that holds the session.
	Host string `json:"host,omitempty"`
	// User is the login name of the machine that holds the session, when its
	// daemon sends one. The asking machine puts it in the ssh target
	// (user@host) unless enter_ssh_hosts names the host. An older daemon sends
	// none. The asking machine ignores a name that is not a safe login name.
	User string `json:"user,omitempty"`
	// Note is one line for the owner: what the plan does, or why there is none.
	Note string `json:"note,omitempty"`
	// Fallback is the manual way to enter the session on its own machine, such
	// as "On build-box run: ...". It is set when Argv uses ssh, so a front end
	// can show it when ssh cannot connect (exit status 255).
	Fallback string `json:"fallback,omitempty"`
	// HerdrPane is the herdr pane of the session. It is set when the session
	// runs in herdr and the asking machine said it has a herdr client
	// (EnterRequest.HerdrClient). That machine then opens the pane with
	// `herdr --remote` instead of running the ssh attach command.
	HerdrPane string `json:"herdr_pane,omitempty"`
	// HerdrSession is the named herdr session that holds HerdrPane, empty for
	// the default one. The asking machine passes it to herdr --remote as
	// --session. agent-net's own server is the session "agent-net".
	HerdrSession string `json:"herdr_session,omitempty"`
	// OpenedHerdr means the daemon runs the command in a pane of agent-net's
	// herdr server, so there is nothing to run here (decision 0154).
	OpenedHerdr bool `json:"opened_herdr,omitempty"`
	// HerdrVersion is the herdr version the asking machine needs to open
	// HerdrPane with `herdr --remote`: an older client would put itself over a
	// newer herdr on the machine that holds the session.
	HerdrVersion string `json:"herdr_version,omitempty"`
	// MoveToBackground says the session runs in a terminal the owner started,
	// so it has nothing to attach to. The front end offers to move it to the
	// background (SessionResumeRequest.MoveToBackground); the plan has no Argv.
	MoveToBackground bool `json:"move_to_background,omitempty"`
}

// TextEntry is one step of a session: a prompt, a reply, a tool call or a tool
// result.
type TextEntry struct {
	// Cursor identifies the entry. It is opaque.
	Cursor string `json:"cursor"`
	// Time is when it happened, in Unix milliseconds. 0 when unknown.
	Time int64  `json:"time"`
	Role string `json:"role"`
	// Tool is the tool name for a tool call and its result.
	Tool string `json:"tool,omitempty"`
	// Text has secrets masked and is cut to TextMaxEntry characters.
	Text string `json:"text"`
	// Cut is true when Text was cut.
	Cut bool `json:"cut,omitempty"`
	// Sidechain marks an entry of a sub-agent.
	Sidechain bool `json:"sidechain,omitempty"`
}

// TextPage is the answer: entries oldest first, newest last.
type TextPage struct {
	SessionID string      `json:"session_id,omitempty"`
	Harness   string      `json:"harness,omitempty"`
	Entries   []TextEntry `json:"entries"`
	// Older is the cursor to pass as Before to page back. Empty when the
	// start of the conversation is reached.
	Older string `json:"older,omitempty"`
	// Newer is the cursor to pass as After to get what comes next.
	Newer string `json:"newer,omitempty"`
}

// ---- how many sessions ----

// SessionCounts answers "query.counts": what a header needs, without listing
// every session. Offline sessions are kept for 30 days, so the total of
// sessions is mostly old ones; Offline24h is the number that matters.
type SessionCounts struct {
	// ConsoleAsks counted open asks to the owner. There are none to count since
	// decision 0196.
	ConsoleAsks int `json:"console_asks"`
	// ConsoleSessions matches the unfiltered agent list, excluding owners.
	ConsoleSessions int `json:"console_sessions"`
	MachinesOnline  int `json:"machines_online"`
	PendingStalls   int `json:"pending_stalls"`
	// ChecksSent counts the idle check messages sent.
	ChecksSent int `json:"checks_sent"`
	// WakeUpsToday counts autonomy wake-ups sent today, across agents.
	WakeUpsToday int `json:"wake_ups_today"`
	Online       int `json:"online"`
	// Offline24h is the sessions that are offline and were seen in the last
	// 24 hours.
	Offline24h int `json:"offline_24h"`
	// OfflineTotal is every offline session the gateway still keeps.
	OfflineTotal int `json:"offline_total"`
}
