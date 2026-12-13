package daemon

import (
	"context"
	"fmt"
)

// A shared thread has no process of its own. Codex's archive operation shuts
// down its runtime while preserving the conversation for a later resume.
func (a *codexAdapter) archive(ctx context.Context, id string) error {
	a.mu.Lock()
	rpc := a.rpc
	a.mu.Unlock()
	if rpc == nil {
		return fmt.Errorf("the Codex thread is not open any more")
	}
	_, err := rpc.call(ctx, "thread/archive", map[string]any{"threadId": id})
	return err
}
