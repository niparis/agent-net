package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
	"github.com/niparis/agent-net/internal/protocol"
)

// SetNodeHello records what a daemon said in its hello: host name and version.
func (s *Store) SetNodeHello(nodeID, hostname, version string) error {
	if err := s.SetNodeHostname(nodeID, hostname); err != nil {
		return err
	}
	return dbnodes.On(s.db).SetNodeVersionSeen(stmtCtx, dbnodes.SetNodeVersionSeenParams{Version: version, SeenAt: s.now().UnixNano(), ID: nodeID})
}

// SetNodeOS records the operating system reported by a node.
func (s *Store) SetNodeOS(nodeID, osName string) error {
	return dbnodes.SetNodeOS(s.db, nodeID, osName)
}

// SetNodeSeen records the last frame the gateway got from a node, of any kind.
// It only moves forward, so a late write from an old link cannot make a
// machine that has already returned look quiet. The write is queued in memory
// and batched by the write-behind flusher so callers never wait on disk.
func (s *Store) SetNodeSeen(nodeID string, t time.Time) error {
	s.enqueueWB(true, nodeID, t.UnixNano(), 0, 0)
	return nil
}

// ErrNodeName is a display name the owner may not use.
type ErrNodeName struct{ Reason string }

func (e ErrNodeName) Error() string { return e.Reason }

// SetNodeDisplayName gives a node the owner's display name, or clears it with
// an empty name (decision 0015). It returns the name now listed for the node.
// The name is checked (protocol.CleanNodeName) and must not be the name of
// another node, in any letter case. The reported host name stays stored.
func (s *Store) SetNodeDisplayName(nodeID, name string) (protocol.NodeRenameResult, error) {
	var res protocol.NodeRenameResult
	clean, reported, err := s.checkNodeDisplayName(nodeID, name)
	if err != nil {
		return res, err
	}
	shown := clean
	if shown == "" {
		shown = reported
	}
	if err := dbnodes.On(s.db).SetNodeDisplayName(stmtCtx, dbnodes.SetNodeDisplayNameParams{DisplayName: clean, Hostname: shown, ID: nodeID}); err != nil {
		return res, err
	}
	s.Event("node.renamed", nodeID, "", "", shown)
	s.logf("node.renamed", "node", nodeID, "name", clean, "reported", reported)
	return protocol.NodeRenameResult{NodeID: nodeID, Hostname: shown, DisplayName: clean, Reported: reported}, nil
}

func (s *Store) checkNodeDisplayName(nodeID, name string) (string, string, error) {
	clean, err := protocol.CleanNodeName(name)
	if err != nil {
		return "", "", ErrNodeName{err.Error()}
	}
	q := dbnodes.On(s.db)
	reported, err := q.NodeReportedHostname(stmtCtx, nodeID)
	if err != nil {
		return "", "", ErrNodeName{"unknown machine " + nodeID}
	}
	if clean != "" {
		if _, err := q.OtherNodeNamed(stmtCtx, dbnodes.OtherNodeNamedParams{ID: nodeID, Name: clean}); err == nil {
			return "", "", ErrNodeName{"another machine is already called " + clean}
		}
	}
	return clean, reported, nil
}

// SetNodeLaunch records whether a node accepts workers. Nil is "not reported"
// and changes nothing.
func (s *Store) SetNodeLaunch(nodeID string, launch *bool) error {
	if launch == nil {
		return nil
	}
	v := int64(0)
	if *launch {
		v = 1
	}
	return dbnodes.On(s.db).SetNodeLaunch(stmtCtx, dbnodes.SetNodeLaunchParams{Launch: v, ID: nodeID})
}

func launchValue(v int) *bool {
	if v < 0 {
		return nil
	}
	b := v == 1
	return &b
}

// NodeVersion returns the version a node last reported.
func (s *Store) NodeVersion(nodeID string) (string, error) {
	return dbnodes.On(s.db).NodeVersion(stmtCtx, nodeID)
}

// SetNodeTimeZone records the machine's IANA time zone from its hello. An
// empty zone (an older daemon) changes nothing.
func (s *Store) SetNodeTimeZone(nodeID, zone string) error {
	zone = strings.TrimSpace(zone)
	if zone == "" {
		return nil
	}
	return dbnodes.On(s.db).SetNodeTimeZone(stmtCtx, dbnodes.SetNodeTimeZoneParams{TimeZone: zone, TimeZoneUpdatedAt: s.now().UnixNano(), ID: nodeID})
}

// SetNodeTailscaleIP records the Tailscale address from a machine's hello. An
// empty or malformed address clears the stored one: the machine has no
// Tailscale now, or runs a daemon that does not report it, and a sender then
// uses the gateway for files.
func (s *Store) SetNodeTailscaleIP(nodeID, ip string) error {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return dbnodes.On(s.db).ClearNodeTailscale(stmtCtx, nodeID)
	}
	return dbnodes.On(s.db).SetNodeTailscale(stmtCtx, dbnodes.SetNodeTailscaleParams{TailscaleIp: addr.String(), TailscaleUpdatedAt: s.now().UnixNano(), ID: nodeID})
}

// Nodes lists every node that has connected at least once. Online is left
// false; the gateway fills it from its live connections.
func (s *Store) Nodes() ([]protocol.NodeView, error) {
	return s.nodesCtx(context.Background())
}

func (s *Store) nodesCtx(ctx context.Context) ([]protocol.NodeView, error) {
	v, err := s.readRecorded(ctx, "nodes", false, func(ctx context.Context) (any, error) {
		return s.nodesReadCtx(ctx)
	})
	if err != nil {
		return nil, err
	}
	out := copyOf(v.([]protocol.NodeView))
	s.applyHeartbeatOverlay(nil, out)
	return out, nil
}

func (s *Store) nodesReadCtx(ctx context.Context) ([]protocol.NodeView, error) {
	rows, err := dbnodes.On(storedb.ForRead(ctx, s.db)).ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []protocol.NodeView
	for _, r := range rows {
		n := protocol.NodeView{NodeID: r.ID, Hostname: r.Hostname, OS: r.Os, Version: r.Version, DisplayName: r.DisplayName,
			Reported: r.ReportedHostname, TimeZone: r.TimeZone, TailscaleIP: r.TailscaleIp}
		n.Launch = launchValue(int(r.Launch))
		n.Harnesses = decodeHarnesses(r.Harnesses)
		n.LastSeen = r.SeenAt / 1e9
		n.DownState, n.DownSince = downState(r.SilenceDroppedAt, r.SilenceAsleepFrom, r.SilenceAsleepTo, r.SilenceSilentAt)
		out = append(out, n)
	}
	return out, nil
}

func (s *Store) nodeKnownLive(id string) bool {
	nodes, err := s.Nodes()
	return err == nil && slices.ContainsFunc(nodes, func(n protocol.NodeView) bool { return n.NodeID == id })
}

// decodeHarnesses reads the stored inventory. "null" (never reported) gives nil.
func decodeHarnesses(raw string) []protocol.HarnessInfo {
	var hs []protocol.HarnessInfo
	if json.Unmarshal([]byte(raw), &hs) != nil {
		return nil
	}
	return hs
}

// SetNodeHarnesses stores the inventory a daemon reported. It writes an event
// and a log line when the inventory differs from the stored one, and returns
// the change in words ("" when nothing changed). A nil list is "not reported"
// and changes nothing.
func (s *Store) SetNodeHarnesses(nodeID string, hs []protocol.HarnessInfo) (string, error) {
	if hs == nil {
		return "", nil
	}
	q := dbnodes.On(s.db)
	stored, err := q.NodeHarnesses(stmtCtx, nodeID)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(hs)
	if err != nil {
		return "", err
	}
	if err := q.SetNodeHarnesses(stmtCtx, dbnodes.SetNodeHarnessesParams{Harnesses: string(raw), HarnessesAt: s.now().UnixNano(), ID: nodeID}); err != nil {
		return "", err
	}
	var prev []protocol.HarnessInfo
	if stored.HarnessesAt > 0 {
		prev = decodeHarnesses(stored.Harnesses)
	}
	change := DescribeHarnessChange(prev, hs)
	if change == "" && stored.HarnessesAt > 0 {
		return "", nil
	}
	if change == "" {
		change = "none installed"
	}
	s.Event("node.harnesses", nodeID, "", "", change)
	s.logf("node.harnesses", "node", nodeID, "host", s.hostname(nodeID), "change", change, "installed", HarnessNames(hs))
	return change, nil
}

// HarnessNames lists the harness names, comma separated.
func HarnessNames(hs []protocol.HarnessInfo) string {
	var n []string
	for _, h := range hs {
		n = append(n, h.Name)
	}
	return strings.Join(n, ",")
}

// DescribeHarnessChange says what changed between two inventories, like
// "+codex,-pi,opencode:v1->v2,claude:path,opencode:models 100->120". It is ""
// when they are the same.
func DescribeHarnessChange(old, cur []protocol.HarnessInfo) string {
	byName := func(hs []protocol.HarnessInfo) map[string]protocol.HarnessInfo {
		m := map[string]protocol.HarnessInfo{}
		for _, h := range hs {
			m[h.Name] = h
		}
		return m
	}
	o, c := byName(old), byName(cur)
	var names []string
	for n := range o {
		names = append(names, n)
	}
	for n := range c {
		if _, ok := o[n]; !ok {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	var parts []string
	for _, n := range names {
		oh, hadOld := o[n]
		ch, hasNew := c[n]
		switch {
		case !hadOld:
			parts = append(parts, "+"+n)
		case !hasNew:
			parts = append(parts, "-"+n)
		default:
			if oh.Version != ch.Version {
				parts = append(parts, n+":"+orDash(oh.Version)+"->"+orDash(ch.Version))
			}
			if oh.Path != ch.Path {
				parts = append(parts, n+":path")
			}
			if len(oh.Others) != len(ch.Others) {
				parts = append(parts, n+":installs "+strconv.Itoa(1+len(oh.Others))+"->"+strconv.Itoa(1+len(ch.Others)))
			}
			if len(oh.Models) != len(ch.Models) {
				parts = append(parts, n+":models "+strconv.Itoa(len(oh.Models))+"->"+strconv.Itoa(len(ch.Models)))
			} else if strings.Join(oh.Models, "\n") != strings.Join(ch.Models, "\n") {
				parts = append(parts, n+":models changed")
			}
		}
	}
	return strings.Join(parts, ",")
}

func orDash(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

// SetNodeHealth replaces the last report, including clearing it when an older
// daemon connects, so stale data cannot be mistaken for the current process.
func (s *Store) SetNodeHealth(nodeID string, h *protocol.MachineHealth) error {
	if h == nil {
		return dbnodes.On(s.db).ClearNodeHealth(stmtCtx, nodeID)
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return dbnodes.On(s.db).SetNodeHealth(stmtCtx, dbnodes.SetNodeHealthParams{HealthReport: string(raw), HealthReportedAt: s.now().Unix(), ID: nodeID})
}

func (s *Store) nodeHealth(nodeID string, online bool) (protocol.MachineHealth, error) {
	h := protocol.MachineHealth{Status: "not reported"}
	row, err := dbnodes.On(s.db).NodeHealth(stmtCtx, nodeID)
	if err == sql.ErrNoRows {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal([]byte(row.HealthReport), &h); err != nil {
		return protocol.MachineHealth{}, err
	}
	h.Status = "reported"
	h.ReportedAt = time.Unix(row.HealthReportedAt, 0).UTC().Format(time.RFC3339)
	if start, err := time.Parse(time.RFC3339, h.RestartTime); err == nil {
		end := time.Unix(row.HealthReportedAt, 0)
		if online {
			end = s.now()
		}
		seconds := int64(end.Sub(start).Seconds())
		if seconds < 0 {
			seconds = 0
		}
		h.UptimeSeconds = &seconds
	}
	return h, nil
}
