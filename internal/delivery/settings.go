package delivery

import (
	"encoding/json"
	"fmt"

	"github.com/niparis/agent-net/internal/settings"
)

func DeliveryValue(snap settings.Snapshot, key, repo string) (string, error) {
	e, err := snap.Resolve(key, settings.Where{Repo: repo})
	if err != nil {
		return "", err
	}
	var result string
	if err = json.Unmarshal(e.Value, &result); err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	return result, nil
}
