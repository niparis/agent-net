package workers

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// WithQuotaBurn adds the measured burn of each provider to a start's quota
// reading. Only a provider that has a worker running now can be held, so the
// store is read only when one does. The reading itself is not changed: the
// result is a copy.
func (c *Coordinator) WithQuotaBurn(q *protocol.Quotas, agents []protocol.AgentView) *protocol.Quotas {
	return applyQuotaBurn(q, c.readQuotaBurnOrLog(agents))
}

func (c *Coordinator) readQuotaBurnOrLog(agents []protocol.AgentView) *protocol.QuotaBurnSet {
	set, err := c.readQuotaBurn(agents)
	if err != nil {
		c.logf("quota.burn_error", "error", err)
		return nil
	}
	return set
}

func (c *Coordinator) readQuotaBurn(agents []protocol.AgentView) (*protocol.QuotaBurnSet, error) {
	now := c.store.now()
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
		return nil, nil
	}
	finished, err := c.store.FinishedBurnRuns(now.Add(-protocol.QuotaBurnLookback()))
	if err != nil {
		return nil, err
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
		if burn.Budgets, err = c.store.QuotaBudgets(provider); err != nil {
			return nil, err
		}
		set.ByProvider[provider] = burn
	}
	return set, nil
}

func applyQuotaBurn(q *protocol.Quotas, set *protocol.QuotaBurnSet) *protocol.Quotas {
	if set == nil {
		return q
	}
	out := &protocol.Quotas{}
	if q != nil {
		*out = *q
	}
	out.Burn = set
	return out
}
