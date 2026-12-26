package gateway

import (
	"database/sql"
	"fmt"
	"strconv"
	"time"

	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
)

// silentAfter is how long a machine may stay offline without a sleep report
// before the gateway calls the outage possibly hung. One notice follows.
const silentAfter = 15 * time.Minute

// sleepTolerance is how far a sleep report may sit from the moment the link
// dropped and still explain that outage. A daemon's ticker and the link's own
// keepalive can differ by a few seconds.
const sleepTolerance = 2 * time.Minute

// NodeSilence is the row of one outage: when the link dropped, what the
// daemon said about sleeping, and whether the gateway marked it silent.
type NodeSilence struct {
	NodeID     string
	DroppedAt  time.Time
	AsleepFrom time.Time
	AsleepTo   time.Time // zero while the sleep is still ongoing
	SilentAt   time.Time
}

// Asleep reports whether a sleep report explains this outage.
func (n NodeSilence) Asleep() bool {
	return !n.AsleepFrom.IsZero() && (n.AsleepTo.IsZero() || !n.AsleepTo.Before(n.DroppedAt.Add(-sleepTolerance)))
}

// downState names why an offline machine is away: "asleep" when a sleep
// report covers the drop, "silent" when the gateway marked the gap. An empty
// state means the machine is online or the drop is newer than silentAfter.
func downState(dropped, asleepFrom, asleepTo, silentAt int64) (string, int64) {
	if dropped <= 0 {
		return "", 0
	}
	if asleepFrom > 0 && (asleepTo == 0 || asleepTo >= dropped-int64(sleepTolerance)) {
		return "asleep", asleepFrom / 1e9
	}
	if silentAt > 0 {
		return "silent", dropped / 1e9
	}
	return "", 0
}

// machineState is the one place a machine's state is decided, so the nodes
// list, agent_machines_find, agent_machines_find and the TUI agree. A live link
// makes a machine online, and it stays online while frames of any kind arrive
// on that link, including keepalive pings. Only a link that is open but has
// carried no frame for silentAfter reads "silent". With no link, the recorded
// outage names the state: asleep when a sleep report covers the drop, silent
// once the gateway marked the gap, else offline. since is when the state began,
// in Unix seconds, and is 0 for a machine that is online.
func machineState(online bool, lastFrame, now time.Time, downState string, downSince int64) (string, int64) {
	if online {
		if !lastFrame.IsZero() && now.Sub(lastFrame) >= silentAfter {
			return "silent", lastFrame.Unix()
		}
		return "online", 0
	}
	if downState != "" {
		return downState, downSince
	}
	return "offline", 0
}

// NodeLinkDown records that a machine's link dropped at t. A drop older than
// the last frame the gateway saw from that machine is not an outage: the link
// came back after it, and the late cleanup of a replaced connection must not
// undo the return that already happened. A new outage starts with the rest: an
// older sleep span explains nothing about it. A sleep the daemon announced
// before it dropped (an ongoing span) is kept when it covers t.
func (s *Store) NodeLinkDown(nodeID string, t time.Time) error {
	s.linkMu.Lock()
	defer s.linkMu.Unlock()
	overlaySeen := s.nodeSeenOverlay(nodeID)
	if overlaySeen > t.UnixNano() {
		return nil
	}
	q := dbnodes.On(s.db)
	switch seen, err := q.NodeSeenAt(stmtCtx, nodeID); err {
	case nil:
		if seen > t.UnixNano() {
			return nil
		}
	case sql.ErrNoRows:
	default:
		return err
	}
	span, err := q.NodeSleepSpan(stmtCtx, nodeID)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	keep := span.SilenceAsleepFrom > 0
	if keep && span.SilenceAsleepTo > 0 {
		keep = sleepExplains(t.UnixNano(), time.Unix(0, span.SilenceAsleepFrom), time.Unix(0, span.SilenceAsleepTo))
	}
	if keep {
		return q.OpenOutageKeepingSleep(stmtCtx, dbnodes.OpenOutageKeepingSleepParams{SilenceDroppedAt: t.UnixNano(), ID: nodeID})
	}
	return q.OpenOutage(stmtCtx, dbnodes.OpenOutageParams{SilenceDroppedAt: t.UnixNano(), ID: nodeID})
}

// NodeLinkUp records that a machine returned and forgets the outage row.
func (s *Store) NodeLinkUp(nodeID string) error {
	s.linkMu.Lock()
	defer s.linkMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := dbnodes.On(tx)
	if _, err := q.NodeSilence(stmtCtx, nodeID); err == sql.ErrNoRows {
		return tx.Commit()
	} else if err != nil {
		return err
	}
	if err := q.ClearOutage(stmtCtx, nodeID); err != nil {
		return err
	}
	return tx.Commit()
}

// NodeSlept records a sleep span a daemon reported. It returns true when the
// span explains the machine's open outage; the outage then reads "asleep".
func (s *Store) NodeSlept(nodeID string, from, to time.Time) (bool, error) {
	if from.IsZero() {
		return false, nil
	}
	s.linkMu.Lock()
	defer s.linkMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	q := dbnodes.On(tx)
	row, err := q.NodeSilence(stmtCtx, nodeID)
	if err == sql.ErrNoRows {
		return false, tx.Commit()
	}
	if err != nil {
		return false, err
	}
	if row == (dbnodes.NodeSilenceRow{}) {
		// No outage is open. An announced sleep that is still ongoing is kept,
		// and the drop that follows it keeps the span (NodeLinkDown).
		if to.IsZero() {
			if err := q.SetOngoingSleep(stmtCtx, dbnodes.SetOngoingSleepParams{SilenceAsleepFrom: from.UnixNano(), ID: nodeID}); err != nil {
				return false, err
			}
		}
		return false, tx.Commit()
	}
	if !sleepExplains(row.SilenceDroppedAt, from, to) {
		return false, tx.Commit()
	}
	var toNanos int64
	if !to.IsZero() {
		toNanos = to.UnixNano()
	}
	if err := q.SetSleepSpan(stmtCtx, dbnodes.SetSleepSpanParams{SilenceAsleepFrom: from.UnixNano(), SilenceAsleepTo: toNanos, ID: nodeID}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// sleepExplains says whether a sleep span covers a link drop. The tolerance
// lets a report made a few seconds before or after the drop count.
func sleepExplains(dropped int64, from, to time.Time) bool {
	if dropped <= 0 || from.IsZero() {
		return false
	}
	tolerance := int64(sleepTolerance)
	if from.UnixNano() > dropped+tolerance {
		return false
	}
	if to.IsZero() {
		// The sleep is still ongoing, and it began at or before the drop.
		return true
	}
	return to.UnixNano() >= dropped-tolerance
}

// markSilentMachines logs every outage that stayed unexplained for silentAfter.
// MarkSilentNodes writes the silent mark and one idempotent notice. The maintenance loop calls this once a minute.
func (g *Gateway) markSilentMachines(now time.Time) {
	marked, err := g.store.MarkSilentNodes(now)
	if err != nil {
		g.logLine("error", "where", "machine silence", "err", err)
		return
	}
	for _, m := range marked {
		host := g.store.hostname(m.NodeID)
		since := m.DroppedAt.UTC().Format(time.RFC3339)
		g.logLine("node.silent", "node", m.NodeID, "host", host, "since", since)
		g.store.Event("node.silent", m.NodeID, "", "", since)
	}
}

// MarkSilentNodes marks every outage older than silentAfter that no sleep
// report explains, and sends one idempotent notice to the CTO for each. It
// returns the rows it marked. Calling it again changes nothing until the
// machine drops again.
func (s *Store) MarkSilentNodes(now time.Time) ([]NodeSilence, error) {
	cutoff := now.Add(-silentAfter).UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q := dbnodes.On(tx)
	rows, err := q.UnmarkedOutages(stmtCtx, cutoff)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		row  NodeSilence
		host string
	}
	var list []candidate
	for _, r := range rows {
		c := candidate{row: NodeSilence{NodeID: r.ID, DroppedAt: time.Unix(0, r.SilenceDroppedAt)}, host: r.Host}
		if r.SilenceAsleepFrom > 0 {
			c.row.AsleepFrom = time.Unix(0, r.SilenceAsleepFrom)
		}
		if r.SilenceAsleepTo > 0 {
			c.row.AsleepTo = time.Unix(0, r.SilenceAsleepTo)
		}
		if r.SilenceSilentAt > 0 {
			c.row.SilentAt = time.Unix(0, r.SilenceSilentAt)
		}
		if c.row.Asleep() {
			continue
		}
		list = append(list, c)
	}
	var marked []NodeSilence
	for _, c := range list {
		n, err := q.MarkSilent(stmtCtx, dbnodes.MarkSilentParams{SilenceSilentAt: now.UnixNano(), ID: c.row.NodeID})
		if err != nil {
			return nil, err
		}
		if n == 0 {
			continue
		}
		c.row.SilentAt = now
		since := c.row.DroppedAt.UTC().Format(time.RFC3339)
		body := fmt.Sprintf("Machine %s (%s) has been offline without a sleep report since %s.", c.host, c.row.NodeID, since)
		if _, _, err := s.sendToLeadOrCTO(tx, "", "", "machine_silent:"+c.row.NodeID+":"+strconv.FormatInt(c.row.DroppedAt.Unix(), 10), body); err != nil {
			return nil, err
		}
		marked = append(marked, c.row)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return marked, nil
}
