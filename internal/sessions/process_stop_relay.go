package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// HandleProcessStopRelay serves "session.stop_process": the owner's request to
// stop processes on another machine (decision 0102). Like a folder trust, the
// gateway checks that the caller is the owner session of its machine and asks
// the machine that runs the processes, which checks the owner flag again and
// applies its own refusals. The gateway keeps an event with the process IDs
// and the outcomes, not the command lines.
func (c *Coordinator) HandleProcessStopRelay(ctx context.Context, nodeID string, raw []byte) (any, error) {
	var relay protocol.SessionProcessStopRelay
	if json.Unmarshal(raw, &relay) != nil {
		return nil, reject("bad %s", protocol.FrameSessionStopProcess)
	}
	if relay.Owner == "" {
		return nil, reject("a session relay needs the owner session")
	}
	owner, ok, err := c.store.agent(relay.Owner)
	if err != nil {
		return nil, err
	}
	if !ok || owner.NodeID != nodeID || !protocol.IsOwner(owner.Harness) || owner.Worker != nil {
		return nil, reject("only the owner session of this machine may stop processes")
	}
	selected := strings.TrimSpace(relay.NodeID)
	if selected == "" {
		return nil, reject("stopping a process needs the machine that runs it")
	}
	if len(relay.PIDs) == 0 {
		return nil, reject("stopping a process needs at least one pid")
	}
	if selected, err = c.SessionRelayNode(selected); err != nil {
		return nil, err
	}
	host := c.hostname(selected)
	if online, _ := c.nodeOnline(selected); !online {
		return nil, reject("machine %s is offline", org.FirstNonEmpty(host, selected))
	}
	frame := protocol.SessionOwnerProcessStop{Owner: relay.Owner, FromNode: nodeID, ProcessStopRequest: relay.ProcessStopRequest}
	frame.NodeID = selected
	cctx, cancel := context.WithTimeout(ctx, c.sessionRelayWait())
	defer cancel()
	data, err := c.callNode(cctx, selected, protocol.FrameSessionOwnerStopProcess, frame)
	if err != nil {
		where := org.FirstNonEmpty(host, selected)
		switch {
		case errors.Is(err, ErrNodeGone), errors.Is(err, ErrNodeOffline), errors.Is(err, context.DeadlineExceeded):
			return nil, reject("machine %s did not answer the process stop: %v", where, err)
		case strings.Contains(err.Error(), "unknown frame type"):
			return nil, reject("machine %s runs an older agent-net: upgrade it there", where)
		}
		return nil, reject("machine %s refused the process stop: %v", where, err)
	}
	var res protocol.ProcessStopResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, reject("machine %s answered without a result", org.FirstNonEmpty(host, selected))
	}
	res.NodeID, res.Hostname = selected, org.FirstNonEmpty(host, selected)
	var outcomes []string
	for _, p := range res.Processes {
		outcomes = append(outcomes, strconv.Itoa(p.PID)+"="+p.Outcome)
	}
	c.logLine("session.process_stop", "node", selected, "host", res.Hostname, "owner", relay.Owner, "from_node", nodeID, "processes", strings.Join(outcomes, ","))
	c.store.event("session.process_stop", selected, "", "", strings.TrimPrefix(c.store.formatPairs("owner", relay.Owner, "from_node", nodeID, "processes", strings.Join(outcomes, ",")), " "))
	return res, nil
}
