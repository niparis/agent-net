package gateway

import (
	"context"
	"time"
)

// RunTreeCheck runs the self-check once a minute until ctx ends. The first
// pass waits one interval, so the daemons have reconnected and their sessions
// are online again.
func (g *Gateway) RunTreeCheck(ctx context.Context) {
	t := time.NewTicker(treeCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-g.appsDone:
			return
		case <-t.C:
			func() {
				defer g.startLoop("tree_check")()
				if _, err := g.store.checkTree(); err != nil && ctx.Err() == nil {
					g.logLine("error", "where", "tree check", "err", err)
				}
			}()
		}
	}
}
