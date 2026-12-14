package daemon

import (
	"context"

	"github.com/niparis/agent-net/internal/protocol"
)

// timeZoneSettings reads the owner's display time zone from the gateway, or
// writes it when change is not nil.
func (d *Daemon) timeZoneSettings(ctx context.Context, change *protocol.TimeZoneSettings) (protocol.TimeZoneSettings, error) {
	return gatewayJSON[protocol.TimeZoneSettings](ctx, d, "/v1/timezone-settings", optBody(change), false, 8192)
}
