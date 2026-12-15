package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// The CTO starts and stops workers with the shared agent tools. It acts as
// itself, so a worker it starts records the CTO as its caller and the CTO can
// stop it again.

// ctoCaller is the CTO's own network session, the caller of its worker
// actions. A CTO that the gateway has not registered yet cannot name one.
func (d *Daemon) ctoCaller() (string, error) {
	if sid := d.ctoSessionID(); sid != "" {
		return sid, nil
	}
	return "", errors.New("CTO network session is not registered; retry after the gateway reconnects")
}

// ctoWorkerStart runs agent_worker_start or agent_worker_start_override for
// the CTO, with the same picker and owner-words checks as an agent's start.
// The CTO reaches the daemon without an agent's caller mark, so the override
// check is always on: no CTO start may skip the owner's words. The plain tool
// takes no selection fields: only the override tool may name a pick.
func (d *Daemon) ctoWorkerStart(ctx context.Context, name string, raw json.RawMessage) (*protocol.WorkerStartResult, error) {
	var p protocol.WorkerStartRequest
	if err := decodeCTOArgs(name, raw, &p); err != nil {
		return nil, err
	}
	if name == "agent_worker_start" {
		if fields := p.SelectionFields(); len(fields) > 0 {
			return nil, fmt.Errorf("agent_worker_start takes no selection fields (%s): use agent_worker_start_override", strings.Join(fieldNames(fields), ", "))
		}
	}
	sid, err := d.ctoCaller()
	if err != nil {
		return nil, err
	}
	return d.workerStartCall(ctx, sid, p, false, "", true)
}

// ctoWorkerStop stops a worker, or cancels a queued start, as the CTO.
func (d *Daemon) ctoWorkerStop(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.WorkerStopRequest
	if err := decodeCTOArgs("agent_worker_stop", raw, &p, "session"); err != nil {
		return nil, err
	}
	sid, err := d.ctoCaller()
	if err != nil {
		return nil, err
	}
	return d.stopWorkerCall(ctx, sid, p.Session)
}
