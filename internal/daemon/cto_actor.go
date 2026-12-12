package daemon

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoActorKey carries who a CTO change acts as: "cto" for the CTO's own
// changes, protocol.CTOOwnerWordsActor for an owner-only action the owner's
// verified words approve. The owner's own calls carry none.
type ctoActorKey struct{}

// ctoRelayedStartKey marks a CTO session start that another machine relayed
// here. That machine tells the owner about the start, so this one does not.
type ctoRelayedStartKey struct{}

func ctoActor(ctx context.Context) string {
	s, _ := ctx.Value(ctoActorKey{}).(string)
	return s
}

// ctoSettingsActor is who a CTO settings change acts as. Words the owner typed
// make it the owner's change, which an owner-only setting needs.
func ctoSettingsActor(ctx context.Context) string {
	actor := ctoActor(ctx)
	if actor != "" && verifiedWords(ctx) != "" {
		return protocol.CTOOwnerWordsActor
	}
	return actor
}

// ownerValuesActor is who an owner-value write acts as: the owner on his own
// path, the CTO on a CTO change, and CTOOwnerWordsActor when the CTO quotes
// the owner. Every owner.* write carries it to the gateway, whose OwnerOnly
// check refuses a CTO change without the owner's words.
func ownerValuesActor(ctx context.Context) string {
	if actor := ctoSettingsActor(ctx); actor != "" {
		return actor
	}
	return "owner"
}

// ownerWriteHeader marks a daemon HTTP write with who it acts as, for the
// gateway's OwnerOnly check.
func ownerWriteHeader(req *http.Request, ctx context.Context) {
	req.Header.Set(protocol.OwnerActorHeader, ownerValuesActor(ctx))
}

// ctoProjectRemove translates the CTO's machine field to the registry API.
// The preview and the removal use the same request.
func ctoProjectRemove(raw json.RawMessage) (protocol.ProjectRemove, error) {
	var p struct {
		protocol.ProjectRemove
		NodeID string `json:"node_id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p.ProjectRemove, err
	}
	if p.NodeID != "" {
		p.On = p.NodeID
	}
	if p.Path != "" {
		var err error
		if p.Path, err = expandPath(p.Path); err != nil {
			return p.ProjectRemove, err
		}
	}
	return p.ProjectRemove, nil
}
