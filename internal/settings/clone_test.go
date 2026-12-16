package settings_test

import (
	"testing"

	"github.com/niparis/agent-net/internal/clonetest"
	"github.com/niparis/agent-net/internal/settings"
)

func TestSnapshotCloneIsDeep(t *testing.T) { clonetest.Check[settings.Snapshot](t) }
