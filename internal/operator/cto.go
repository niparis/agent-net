package operator

import (
	"context"
	"encoding/json"

	"github.com/niparis/agent-net/internal/protocol"
)

// CTOSettings reads the CTO's settings. The screen reads the name from them.
func (s *Client) CTOSettings(ctx context.Context) (protocol.CTOSettings, error) {
	var out protocol.CTOSettings
	b, err := s.action(ctx, protocol.OpCTOSettings, nil)
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(b, &out)
	return out, err
}
