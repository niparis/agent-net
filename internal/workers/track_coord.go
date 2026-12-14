package workers

import (
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// TrackNotes is the track record the gateway tells a caller when it picks a
// harness and model. It is present even before the first run.
func (c *Coordinator) TrackNotes(nodeID, harness, model string) (*protocol.TrackRecord, error) {
	track, ok, err := c.store.TrackRecord(nodeID, harness, model, protocol.TrackRecordDays*24*time.Hour)
	if err != nil {
		return nil, err
	}
	if !ok {
		track = &protocol.TrackRecord{Harness: harness, Model: model, Resumable: protocol.HarnessCanResume(harness)}
	}
	return track, nil
}
