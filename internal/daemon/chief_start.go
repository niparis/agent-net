package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// The chief of staff starts through the shared role session engine (decisions
// 0171 phase 2 and 0203). Nothing here is special to a harness: the model list
// is the chief.model setting, the gate is the one of decision 0162, and the
// started session is pinned with chief_set like a hand-started one.

// chiefFirstMessage is what a started chief reads first.
const chiefFirstMessage = `You are the owner's chief of staff, started by agent-net. Your memory is your gateway notes: save one with agent_note_write and read them with agent_notes_find. Read your notes first, then handle messages that arrive for you.`

// chiefStartRetry is how long a failed chief start waits before the loop
// tries again. The reason of the failure is logged once per try.
const chiefStartRetry = 10 * time.Minute

// chiefLoopEvery is how often the chief loop looks at the chief. One read of
// the chief's status, on the machine that runs the CTO only.
const chiefLoopEvery = time.Minute

// chiefClaudeSettings is the launch settings of a Claude chief. Its memory is
// the gateway notes, which the owner sees and deletes in the TUI, so Claude
// Code's auto memory is off for it (as for the CTO, owner decision 2026-11-13).
func chiefClaudeSettings() string {
	settings, _ := json.Marshal(map[string]any{"autoMemoryEnabled": false})
	return string(settings)
}

// chiefFolder is the folder a started chief runs in. It is its own folder, so
// no harness shares a project's memory or trust with it.
func (d *Daemon) chiefFolder() string { return filepath.Join(d.cfg.StateDir, "chief") }

// isChiefSession tells whether the gateway names id as the chief. A resume uses
// it to give the chief the same launch settings as its start. An error is no.
func (d *Daemon) isChiefSession(ctx context.Context, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := d.chiefStatus(ctx)
	return err == nil && id != "" && st.SessionID == id
}

func (d *Daemon) chiefStatus(ctx context.Context) (protocol.ChiefStatus, error) {
	var st protocol.ChiefStatus
	raw, err := d.call(ctx, "chief.get", struct{}{})
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(raw, &st)
}

// chiefRoleSpec declares the chief of staff on the shared role session engine
// (decision 0203). Only the machine that holds the CTO's identity runs its
// loop, so two machines never start two chiefs.
func (d *Daemon) chiefRoleSpec() roleSpec {
	return roleSpec{
		Name:          protocol.RoleChief,
		MCPProfile:    toolcatalog.RoleAgent,
		AutoMemoryOff: true,
		FullPower:     true,
		Folder:        d.chiefFolder,
		FirstMessage:  chiefFirstMessage,
		LoopEvery:     chiefLoopEvery,
		RetryAfter:    chiefStartRetry,
		ShouldRun:     func() bool { return d.ctoSessionID() != "" },
		Starting:      &d.chiefStarting,
		Status: func(ctx context.Context) (roleStatus, error) {
			st, err := d.chiefStatus(ctx)
			if err != nil {
				return roleStatus{}, err
			}
			return roleStatus{
				SessionID: st.SessionID,
				Online:    st.Online,
				Cleared:   st.ClearedAt != 0,
			}, nil
		},
		ConfigureStart: func(req *protocol.SessionStartRequest, _ protocol.RolePickResult) {
			req.Chief = true
		},
		Pin: func(ctx context.Context, sessionID string) error {
			_, err := d.call(ctx, "chief.set", struct {
				protocol.ChiefSetRequest
				By string `json:"by"`
			}{protocol.ChiefSetRequest{SessionID: sessionID}, "owner"})
			return err
		},
	}
}

// chiefLoop starts a chief when there is none that can run. Only the machine
// that holds the CTO's identity runs it, so two machines never start two
// chiefs. A failed start is tried again after chiefStartRetry.
func (d *Daemon) chiefLoop(ctx context.Context) {
	d.runRoleLoop(ctx, d.chiefRoleSpec())
}

// ensureChief starts the chief when no chief is pinned, or when the pinned
// chief is offline on a harness that cannot be woken. A chief that is online,
// or offline on a harness a message can wake, is left to the wake path. It
// starts on the first usable entry of chief.model, through the gate, and pins
// the session it started.
func (d *Daemon) ensureChief(ctx context.Context) error {
	return d.ensureRoleSession(ctx, d.chiefRoleSpec())
}
