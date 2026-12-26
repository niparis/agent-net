package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/protocol"
)

// urgentHookBudget is how long `agent-net urgent-hook` may take in all. It
// runs after every tool call, so it gives up quickly and then prints nothing.
const urgentHookBudget = 1800 * time.Millisecond

// urgentTakeDeadline is how long the daemon may take to answer a take. It is
// shorter than the budget, so the daemon stops handing messages over before
// this process gives up and a message is never marked delivered but unseen.
const urgentTakeDeadline = 1200 * time.Millisecond

// urgentContextHead is agent-net's own line before the message, so the model
// knows why it is reading it between two tool calls (decision 0180).
const urgentContextHead = "[agent-net] An urgent message arrived while you were working. Read it now, before your next step, and act on it. Do not wait for the end of your turn.\n\n"

type urgentHookInput struct {
	SessionID string `json:"session_id"`
	EventName string `json:"hook_event_name"`
	// AgentID is set only inside a subagent. SessionID and TranscriptPath are
	// then still the main conversation's.
	AgentID        string `json:"agent_id"`
	TranscriptPath string `json:"transcript_path"`
}

type urgentHookOutput struct {
	HookSpecificOutput struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

// runUrgentHook is `agent-net urgent-hook`, a Claude Code PostToolUse and
// PostToolUseFailure hook (decision 0180). It asks the daemon for the urgent
// messages held for this session and prints them as additionalContext, which
// the model reads before its next step. A message is shown once: the daemon
// reports it delivered when it hands the text over. On anything else it prints
// nothing and never fails a tool call.
//
// The hook also runs after the tool calls of subagents, and what it prints
// there is read by the subagent alone. A message is for the main conversation,
// so inside a subagent nothing is shown (decision 0180, j).
//
// This runs after every tool call, and almost always nothing waits. The daemon
// leaves a marker file for a session with a held urgent message, so without
// one the hook exits after one stat: no dial and no daemon call.
func runUrgentHook(ctx context.Context, stdin io.Reader, stdout io.Writer, stateDir string,
	take func(ctx context.Context, req protocol.UrgentTakeRequest) (protocol.UrgentTakeResult, error)) {
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return
	}
	var in urgentHookInput
	if json.Unmarshal(raw, &in) != nil || in.SessionID == "" || (in.EventName != "PostToolUse" && in.EventName != "PostToolUseFailure") {
		return
	}
	marker := daemon.UrgentMarkerPath(stateDir, "claude", in.SessionID)
	if marker == "" {
		return
	}
	if _, err := os.Stat(marker); err != nil {
		return
	}
	// While the main conversation waits for a subagent, the message waits for
	// it too. It does not wait for a background one, so the message goes to its
	// inbox now.
	toInbox := in.AgentID != ""
	if toInbox && !inBackground(in.TranscriptPath, in.AgentID) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, urgentHookBudget)
	defer cancel()
	res, err := take(ctx, protocol.UrgentTakeRequest{Harness: "claude", NativeID: in.SessionID, StartRef: claudeHookStartRef(),
		DeadlineMS: int(urgentTakeDeadline / time.Millisecond), ToInbox: toInbox})
	if err != nil || res.Text == "" {
		return
	}
	var out urgentHookOutput
	out.HookSpecificOutput.HookEventName = in.EventName
	out.HookSpecificOutput.AdditionalContext = urgentContextHead + res.Text
	b, err := json.Marshal(out)
	if err != nil {
		return
	}
	stdout.Write(append(b, '\n'))
}

// inBackground reports whether Claude Code started the subagent in the
// background, from the record it keeps beside the main transcript (seen in
// 2.1.348, not documented). Without that record the answer is no, and the
// message only waits longer.
func inBackground(transcript, agentID string) bool {
	raw, err := os.ReadFile(filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents", "agent-"+agentID+".meta.json"))
	if err != nil {
		return false
	}
	var meta struct {
		RequestShape string `json:"requestShape"`
	}
	return json.Unmarshal(raw, &meta) == nil && meta.RequestShape == "background"
}

func cmdUrgentHook(ctx context.Context) error {
	runUrgentHook(ctx, os.Stdin, os.Stdout, daemon.StateDir(), func(ctx context.Context, req protocol.UrgentTakeRequest) (protocol.UrgentTakeResult, error) {
		var res protocol.UrgentTakeResult
		cl, err := dialCLI(ctx)
		if err != nil {
			return res, err
		}
		defer cl.Close()
		raw, err := cl.Call(ctx, protocol.MethodUrgentTake, req)
		if err != nil {
			return res, err
		}
		err = json.Unmarshal(raw, &res)
		return res, err
	})
	return nil
}
