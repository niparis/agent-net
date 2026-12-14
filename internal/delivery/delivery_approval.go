package delivery

import (
	"fmt"

	"github.com/niparis/agent-net/internal/protocol"
)

func StepAboutPrefix(changeID string, revision int, ref protocol.StepRef) string {
	return fmt.Sprintf("%s:%d:%s:%s:%d:", changeID, revision, ref.Step, ref.For, boolInt(ref.AfterMerge))
}

func StepAboutID(changeID string, revision int, ref protocol.StepRef, commit string) string {
	return StepAboutPrefix(changeID, revision, ref) + commit
}
