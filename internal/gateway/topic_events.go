package gateway

import (
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// nodeColumns are the nodes columns the node list reads. A health or inventory
// report is not in it, so it does not refresh the topics that list machines.
var nodeColumns = []string{"nodes.id", "nodes.hostname", "nodes.os", "nodes.version", "nodes.seen_at", "nodes.removed", "nodes.state",
	"nodes.harnesses", "nodes.launch", "nodes.display_name", "nodes.reported_hostname",
	"nodes.time_zone", "nodes.tailscale_ip", "nodes.silence_dropped_at", "nodes.silence_asleep_from", "nodes.silence_asleep_to", "nodes.silence_silent_at"}

// graphReads are the tables and columns the graph reads: the nodes, the
// charters and their levels, the settings, the loops and the edges.
var graphReads = []string{"agent_loops", "agents.created_at", "agents.id", "agents.role", "agents.tombstone",
	"charter_values", "graph_edges", "projects", "repos.created_at", "repos.id", "repos.lead_agent_id",
	"sessions.archived_at", "sessions.graph_excluded", "sessions.repo_project", "sessions.repo_root", "setting_values"}

// topicTables are what each screen topic depends on: the tables of its reads
// and the other reads the screen makes. A write to a key a topic does not name
// leaves the topic alone. Column keys keep session activity from moving graph.
//
// No screen topic follows gateway_state, even if a read depends on it. A value
// there that a screen does show moves its topics through bumpStateTopics
// instead, because most keys of gateway_state are markers that no screen shows.
var topicTables = map[string][]string{
	protocol.TopicAgents: slices.Concat(graphReads, nodeColumns,
		[]string{"agents", "apps", "messages", "node_scopes", "repos", "sessions", "worker_assessments"}),
	protocol.TopicNodes: slices.Concat(nodeColumns,
		[]string{"delivery_changes", "delivery_evidence", "model_prices", "nodes.health_report", "nodes.health_reported_at",
			"quota_blocks", "setting_values", "worker_assessments", "worker_defects", "worker_runs"}),
	protocol.TopicWorkers: {"agents", "apps", "delivery_changes", "delivery_evidence", "graph_edges", "messages", "model_prices",
		"node_scopes", "nodes.hostname", "nodes.id", "quota_blocks", "repos", "sessions", "setting_values",
		"worker_assessments", "worker_defects", "worker_runs", "worker_starts"},
	protocol.TopicGraph:   graphReads,
	protocol.TopicChanges: {"delivery_changes", "delivery_revisions", "delivery_evidence", "delivery_step_tasks", "events", "messages"},
	protocol.TopicProjects: slices.Concat(graphReads,
		[]string{"nodes.hostname", "nodes.id", "repos", "sessions"}),
	protocol.TopicUsage: slices.Concat(nodeColumns, []string{"quota_blocks", "sessions"}),
}

func (s *Store) topicVersions() map[string]uint64 {
	versions := make(map[string]uint64, len(topicTables))
	for topic, tables := range topicTables {
		versions[topic] = s.readStamp(tables)
	}
	s.stateTopicBumps.Range(func(topic, n any) bool {
		versions[topic.(string)] += n.(*atomic.Uint64).Load()
		return true
	})
	return versions
}

// bumpStateTopics moves the topics of the screens that show a gateway_state
// value the caller just wrote. Call it after the write. A caller inside a
// transaction may bump before its commit: a rolled back transaction then moves
// a topic for nothing, which costs a refresh, never a missed change. The count
// is in memory: the gateway that writes the value also samples the topics, and
// a restart makes every subscriber subscribe again.
func (s *Store) bumpStateTopics(topics ...string) {
	for _, topic := range topics {
		n, _ := s.stateTopicBumps.LoadOrStore(topic, new(atomic.Uint64))
		n.(*atomic.Uint64).Add(1)
	}
}

func (g *Gateway) topicVersions() map[string]uint64 {
	v := g.store.topicVersions()
	v[protocol.TopicUsage] += g.usage.version.Load()
	v[protocol.TopicNodes] += g.usage.quotaVersion.Load()
	// Nodes, agent views, worker profile availability and project layouts use
	// live connections. MCP and inventory readers also watch the nodes topic.
	connections := g.connVersion.Load()
	for _, topic := range []string{protocol.TopicNodes, protocol.TopicAgents, protocol.TopicWorkers, protocol.TopicProjects} {
		v[topic] += connections
	}
	return v
}

// One sampler per subscribed node connection sends only the latest version of
// each changed topic. The counters themselves are shared by all subscribers.
func (g *Gateway) subscribeTopics(ctx context.Context, nc *nodeConn) map[string]uint64 {
	v := g.topicVersions()
	if nc.topicSubscribed.CompareAndSwap(false, true) {
		go func(v map[string]uint64) {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-nc.dead:
					return
				case <-ticker.C:
					next := g.topicVersions()
					for _, topic := range protocol.Topics {
						if next[topic] == v[topic] {
							continue
						}
						frame, _ := json.Marshal(struct {
							Type string `json:"type"`
							protocol.TopicEvent
						}{protocol.FrameTopicChanged, protocol.TopicEvent{Topic: topic, Version: next[topic]}})
						if nc.write(ctx, frame) != nil {
							return
						}
					}
					v = next
				}
			}
		}(v)
	}
	return v
}
