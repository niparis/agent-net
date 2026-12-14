package gateway

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// withQuotaBurn adds the measured burn of each provider to a start's quota
// reading. Only a provider that has a worker running now can be held, so the
// store is read only when one does. The reading itself is not changed: the
// result is a copy.
func (g *Gateway) withQuotaBurn(q *protocol.Quotas, agents []protocol.AgentView) *protocol.Quotas {
	now := g.store.now()
	running := map[string][]protocol.BurnRun{}
	runningSessions := map[string]bool{}
	for _, a := range agents {
		if a.Worker == nil {
			continue
		}
		provider := protocol.QuotaProviderForStart(a.Harness, a.Model)
		if provider == "" {
			continue
		}
		running[provider] = append(running[provider], protocol.BurnRun{StartedAt: a.Worker.StartedAt, Tokens: a.Worker.Tokens})
		runningSessions[a.SessionID] = true
	}
	if len(running) == 0 {
		return q
	}
	finished, err := g.store.finishedBurnRuns(now.Add(-protocol.QuotaBurnLookback()))
	if err != nil {
		g.logLine("quota.burn_error", "error", err)
		return q
	}
	set := &protocol.QuotaBurnSet{Now: now.Unix(), ByProvider: map[string]protocol.QuotaBurn{}}
	for provider, runs := range running {
		burn := protocol.QuotaBurn{}
		// A running session that ran before has a finished row too: the
		// running count replaces it, so its tokens count once.
		for _, r := range finished {
			if r.Provider == provider && !runningSessions[r.Session] {
				burn.Runs = append(burn.Runs, r.Run)
			}
		}
		burn.Runs = append(burn.Runs, runs...)
		if burn.Budgets, err = g.store.quotaBudgets(provider); err != nil {
			g.logLine("quota.burn_error", "error", err)
			return q
		}
		set.ByProvider[provider] = burn
	}
	out := &protocol.Quotas{}
	if q != nil {
		*out = *q
	}
	out.Burn = set
	return out
}
