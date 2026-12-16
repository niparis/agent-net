package protocol_test

import (
	"testing"

	"github.com/niparis/agent-net/internal/clonetest"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestGraphCloneIsDeep(t *testing.T) { clonetest.Check[protocol.Graph](t) }
