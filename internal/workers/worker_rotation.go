package workers

import (
	"encoding/json"

	"github.com/niparis/agent-net/internal/protocol"
)

const WorkerRotationKey = "worker_rotation"

// WorkerRotation reads the rotating worker model picks. It is gateway state,
// so a restart keeps the spread across starts.
func (s *Store) WorkerRotation() (protocol.WorkerRotation, error) {
	var out protocol.WorkerRotation
	_, err := stateJSON(s.db, WorkerRotationKey, &out)
	return out, err
}

func (s *Store) SaveWorkerRotation(rotation protocol.WorkerRotation) error {
	raw, err := json.Marshal(rotation)
	if err != nil {
		return err
	}
	return stateSet(s.db, WorkerRotationKey, string(raw), s.now().UnixNano())
}
