package gateway

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// handleTestRun stores one suite that a machine's test-run finished. A run is
// kept only for a session of the sending machine that holds a claim on a test
// step; any other run is dropped because no change can own it.
func (g *Gateway) handleTestRun(nc *nodeConn, typ string, raw []byte) (data any, ok bool, err error) {
	if typ != protocol.FrameNodeTestRun {
		return nil, false, nil
	}
	rec, err := decode[protocol.TestRun](raw)
	if err != nil || rec.SessionID == "" || rec.Command == "" {
		return nil, true, reject("bad node.test_run")
	}
	result, err := g.store.RecordTestRun(nc.id, rec)
	if err != nil {
		return nil, true, err
	}
	return result, true, nil
}

// RecordTestRun stores a run with the change whose test step the session has
// claimed. A session of another machine, or one with no test claim, records
