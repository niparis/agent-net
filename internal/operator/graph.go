package operator

import (
	"context"

	"github.com/niparis/agent-net/internal/protocol"
)

// SetNodeAutonomy changes whether agent-net may wake the node's agent when it
// still has work. It is an owner-only node setting.
func (s *Client) SetNodeAutonomy(ctx context.Context, node, value string) error {
	_, err := s.action(ctx, protocol.OpNodeSettingsSet, protocol.NodeSettingsSetRequest{
		Node: node, Setting: protocol.SettingAutonomy, Value: value,
	})
	return err
}

// SetNodeLoop sets the node's standing loop interval, such as 4h. An empty
// value turns the loop off.
func (s *Client) SetNodeLoop(ctx context.Context, node, every string) error {
	_, err := s.action(ctx, protocol.OpNodeSettingsSet, protocol.NodeSettingsSetRequest{
		Node: node, Setting: protocol.SettingLoopEvery, Value: every,
	})
	return err
}

// ArchiveGraphNode removes a lasting graph identity through the existing
// owner-only lifecycle calls. Records and their history remain archived.
func (s *Client) ArchiveGraphNode(ctx context.Context, ref protocol.GraphRef) error {
	method := protocol.OpRepoArchive
	if ref.Kind == "agent" {
		method = protocol.OpAgentTombstone
	}
	_, err := s.action(ctx, method, protocol.GraphLifecycleRequest{Ref: &ref})
	return err
}
