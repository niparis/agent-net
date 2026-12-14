package workers

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// RecordPickRunEnd adds the end of a run to the pick that chose its model: the
// run's tokens by kind, as the run row holds them, and its provider's windows
// as read now. The pick is the session's latest one that has no end yet, so a
// later run of the same session (a resume) does not overwrite the first.
func (c *Coordinator) RecordPickRunEnd(nodeID string, run protocol.WorkerRun) {
	if run.SessionID == "" {
		return
	}
	end := protocol.PickRunEnd{EndedAt: run.EndedAt, Provider: protocol.QuotaProviderForStart(run.Harness, run.Model)}
	if end.Provider != "" {
		if p, ok := c.ownerQuotas(nodeID).Provider(end.Provider); ok {
			after := protocol.PickQuotaProviderOf(p)
			end.After = &after
		}
	}
	if err := c.store.RecordPickRunEnd(run.SessionID, end); err != nil {
		c.logf("error", "where", "pick run end", "session", run.SessionID, "err", err)
	}
}
