package workers

import (
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// IsProtected tells whether a harness and model belong to a provider the owner
// keeps for his orchestrator.
func IsProtected(harness, model string, setting protocol.ProtectedProviders) bool {
	provider := protocol.ProfileProvider(harness, model)
	for _, p := range setting.Providers {
		if strings.EqualFold(p, provider) {
			return true
		}
	}
	return false
}
