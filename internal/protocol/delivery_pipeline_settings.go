package protocol

import (
	"fmt"

	"github.com/niparis/agent-net/internal/settings"
)

// PipelineFromSettings returns the one fixed pipeline with the repo's graph
// assignments overlaid on each step's owner. A setting cannot change the steps
// or their rules.
func PipelineFromSettings(snap settings.Snapshot, repo string) (Pipeline, error) {
	p := PipelineToday()
	for i := range p.Steps {
		var chosen string
		for _, a := range snap.DeliveryAssignments {
			if a.Project != repo || a.Step != p.Steps[i].Step || a.AfterMerge != p.Steps[i].AfterMerge {
				continue
			}
			chosen = a.Node
		}
		// Tests use the same owner in both phases unless the project assigns
		// an after-merge test owner explicitly.
		if chosen == "" && p.Steps[i].Step == StepTest && p.Steps[i].AfterMerge {
			for _, a := range snap.DeliveryAssignments {
				if a.Project == repo && a.Step == StepTest && !a.AfterMerge {
					chosen = a.Node
				}
			}
		}
		if chosen != "" {
			p.Steps[i].Owner = DeliveryOwnerFromSource(chosen)
		}
	}
	if err := p.Validate(); err != nil {
		return Pipeline{}, fmt.Errorf("delivery pipeline: %w", err)
	}
	return p, nil
}
