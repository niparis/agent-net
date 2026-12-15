package toolcatalog

import (
	"strings"
	"testing"
)

func TestWorkerStartHasNoPreferenceRestriction(t *testing.T) {
	for _, tool := range Tools {
		if tool.Name == "agent_worker_start" {
			if strings.Contains(strings.ToLower(tool.Description), "only if") {
				t.Fatalf("worker start description restricts delegation: %s", tool.Description)
			}
			return
		}
	}
	t.Fatal("worker start is missing")
}
