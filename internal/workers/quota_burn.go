package workers

import (
	"strconv"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The gateway side of the quota burn check (decision 0144). It measures the
// workers of each provider, learns the size of a quota window from a quota
// failure, and hands both to the picker with the start's quota reading.

// BurnRunRow is one finished worker session: its provider and its run as the
// burn check reads it.
type BurnRunRow struct {
	Session  string
	Provider string
	Run      protocol.BurnRun
}

// finishedBurnRuns reads the worker sessions that ended since a time, one row
// per session. A session that was continued has several run rows and one
// token count (the session's total), so the rows merge: the session began at
// its first run and ended at its last. The tokens come from the session record.
func (s *Store) FinishedBurnRuns(since time.Time) ([]BurnRunRow, error) {
	rows, err := s.db.Query(`
		SELECT r.id, r.session_id, r.harness, r.model, r.started_at, r.ended_at,
			COALESCE(CAST(json_extract(CASE WHEN json_valid(s.worker) THEN s.worker ELSE '{}' END, '$.tokens') AS INTEGER), 0)
		FROM worker_runs r LEFT JOIN sessions s ON s.id = r.session_id
		WHERE r.ended_at >= ? ORDER BY r.ended_at, r.id`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BurnRunRow
	index := map[string]int{}
	for rows.Next() {
		var id int64
		var session, harness, model string
		var started, ended, tokens int64
		if err := rows.Scan(&id, &session, &harness, &model, &started, &ended, &tokens); err != nil {
			return nil, err
		}
		if tokens <= 0 || ended <= 0 {
			continue
		}
		if started <= 0 || started > ended {
			started = ended
		}
		provider := protocol.QuotaProviderForStart(harness, model)
		if provider == "" {
			continue
		}
		if i, ok := index[session]; ok && session != "" {
			r := &out[i].Run
			r.StartedAt = min(r.StartedAt, started)
			r.EndedAt = max(r.EndedAt, ended)
			r.Tokens = max(r.Tokens, tokens)
			out[i].Provider = provider
			continue
		}
		if session != "" {
			index[session] = len(out)
		}
		out = append(out, BurnRunRow{Session: session, Provider: provider, Run: protocol.BurnRun{StartedAt: started, EndedAt: ended, Tokens: tokens}})
	}
	return out, rows.Err()
}

// quotaBudgets reads the learned budgets of one provider. They are the rows of
// quota_blocks with no machine: a budget belongs to the provider's window, not
// to a machine, and it has no reset time.

func (s *Store) QuotaBudgets(provider string) ([]protocol.QuotaBudget, error) {
	rows, err := s.db.Query(`SELECT window_seconds, budget_tokens FROM quota_blocks WHERE node_id = '' AND provider = ? AND budget_tokens > 0`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.QuotaBudget
	for rows.Next() {
		var b protocol.QuotaBudget
		if err := rows.Scan(&b.WindowSeconds, &b.Tokens); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// learnQuotaBudget reads a quota failure of a provider: the tokens that its
// workers used in the window before it are the size of the window. The newest
// failure of a window length replaces the older one. A failure with no token
// to read teaches nothing.
func (s *Store) LearnQuotaBudget(provider string, failedAt, until time.Time) error {
	rows, err := s.FinishedBurnRuns(failedAt.Add(-protocol.QuotaBurnLookback()))
	if err != nil {
		return err
	}
	var runs []protocol.BurnRun
	for _, r := range rows {
		if r.Provider == provider {
			runs = append(runs, r.Run)
		}
	}
	budget, ok := protocol.LearnQuotaBudget(runs, failedAt, until)
	if !ok {
		return nil
	}
	_, err = s.db.Exec(`INSERT INTO quota_blocks (node_id, provider, window_id, resets_at, at, window_seconds, budget_tokens) VALUES ('', ?, ?, 0, ?, ?, ?)
		ON CONFLICT (node_id, provider, window_id) DO UPDATE SET budget_tokens = excluded.budget_tokens, at = excluded.at`,
		provider, "w"+strconv.FormatInt(budget.WindowSeconds, 10), failedAt.Unix(), budget.WindowSeconds, budget.Tokens)
	return err
}
