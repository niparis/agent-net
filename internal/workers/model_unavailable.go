package workers

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// A model a machine could not run at launch ("Model unavailable", or a
// provider with no login) is kept out of that machine's candidates until its
// daemon reports a new harness inventory. The mark lives in memory: a gateway
// restart is followed by each daemon's hello, which carries its inventory.

// unavailableKey names one model of one harness, without the effort.
func unavailableKey(harness, model string) string {
	return harness + "\x00" + protocol.ParseModelSelection(harness, "", model, "").ModelID()
}

// markModelUnavailable records that a machine could not run a model.
func (s *Store) MarkModelUnavailable(nodeID, harness, model, failure string) {
	if nodeID == "" || harness == "" || model == "" {
		return
	}
	s.unavailableMu.Lock()
	defer s.unavailableMu.Unlock()
	if s.unavailable == nil {
		s.unavailable = map[string]map[string]string{}
	}
	if s.unavailable[nodeID] == nil {
		s.unavailable[nodeID] = map[string]string{}
	}
	s.unavailable[nodeID][unavailableKey(harness, model)] = failure
}

// modelUnavailable tells whether a machine could not run a model since its
// last harness inventory, and the harness's error.
func (s *Store) ModelUnavailable(nodeID, harness, model string) (string, bool) {
	s.unavailableMu.Lock()
	defer s.unavailableMu.Unlock()
	failure, ok := s.unavailable[nodeID][unavailableKey(harness, model)]
	return failure, ok
}

// clearModelsUnavailable forgets a machine's marks: its new harness
// inventory says again what it can run.
func (s *Store) ClearModelsUnavailable(nodeID string) {
	s.unavailableMu.Lock()
	defer s.unavailableMu.Unlock()
	delete(s.unavailable, nodeID)
}
