package org

import (
	"context"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// CharterChanged sends FrameCharterChanged to every connected daemon. Each one
// drops its cached policy and graph answers, so the next turn of every session
// reads the new charter at once and a turn costs no extra call. It runs under
// the caller's background context, so the gateway's Close stops it.
func (c *Coordinator) CharterChanged(ctx context.Context) {
	nodes := c.connectedNodes()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, node := range nodes {
		if ctx.Err() != nil {
			return
		}
		if frame, err := protocol.EncodeRequest(protocol.FrameCharterChanged, protocol.NewID("d"), nil); err == nil {
			// One machine that cannot be written to must not stop the rest.
			c.writeNode(ctx, node, frame)
		}
	}
}
