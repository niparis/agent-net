package daemon

import (
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The costs of ended workers live in daemon.db, so a restart keeps them
// (decision 0018).

const costSchema = `
CREATE TABLE IF NOT EXISTS worker_costs (
	id INTEGER PRIMARY KEY AUTOINCREMENT, harness TEXT NOT NULL, model TEXT NOT NULL DEFAULT '',
	ended_at INTEGER NOT NULL, avg_cpu REAL NOT NULL, peak_cpu REAL NOT NULL, avg_rss REAL NOT NULL, peak_rss REAL NOT NULL)`

// workerCost is the measured cost of one ended worker.
type workerCost struct {
	Harness, Model  string
	AvgCPU, PeakCPU float64 // percent of one core
	AvgRSS, PeakRSS float64 // bytes
	EndedAt         time.Time
}

// addCost stores the cost of an ended worker and keeps the newest
// protocol.WorkerCostKeep of its harness and model.
func (s *state) addCost(c workerCost, limits ...int) error {
	keep := protocol.WorkerCostKeep
	if len(limits) > 0 && limits[0] > 0 {
		keep = limits[0]
	}
	if _, err := s.db.Exec(`INSERT INTO worker_costs (harness, model, ended_at, avg_cpu, peak_cpu, avg_rss, peak_rss)
		VALUES (?,?,?,?,?,?,?)`, c.Harness, c.Model, c.EndedAt.UnixNano(), c.AvgCPU, c.PeakCPU, c.AvgRSS, c.PeakRSS); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM worker_costs WHERE harness = ? AND model = ? AND id NOT IN
		(SELECT id FROM worker_costs WHERE harness = ? AND model = ? ORDER BY id DESC LIMIT ?)`,
		c.Harness, c.Model, c.Harness, c.Model, keep)
	return err
}

// costs lists the stored costs of a harness and model, or of all when both are
// empty.
func (s *state) costs(harness, model string) ([]workerCost, error) {
	q := `SELECT harness, model, ended_at, avg_cpu, peak_cpu, avg_rss, peak_rss FROM worker_costs`
	var args []any
	if harness != "" {
		q += ` WHERE harness = ? AND model = ?`
		args = append(args, harness, model)
	}
	rows, err := s.db.Query(q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []workerCost
	for rows.Next() {
		var c workerCost
		var at int64
		if err := rows.Scan(&c.Harness, &c.Model, &at, &c.AvgCPU, &c.PeakCPU, &c.AvgRSS, &c.PeakRSS); err != nil {
			return nil, err
		}
		c.EndedAt = time.Unix(0, at)
		out = append(out, c)
	}
	return out, rows.Err()
}
