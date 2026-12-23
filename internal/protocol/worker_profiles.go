package protocol

import (
	"sort"
	"strings"
)

// WorkerProfile is a named model and harness in the network's worker roster.
type WorkerProfile struct {
	Name    string `json:"name"`
	Harness string `json:"harness"`
	Model   string `json:"model"`
	Effort  string `json:"effort,omitempty"`
	AddedBy string `json:"added_by"`
	AddedAt int64  `json:"added_at"`
	// Machines are the machines this profile is configured for. Empty means
	// any machine with the harness. Availability also counts machines where
	// the profile already started a worker successfully.
	Machines            []string                           `json:"machines,omitempty"`
	Available           *bool                              `json:"available,omitempty"`
	Closest             []string                           `json:"closest,omitempty"`
	MachinesChecked     []string                           `json:"machines_checked,omitempty"`
	MachineAvailability []WorkerProfileMachineAvailability `json:"machine_availability,omitempty"`
	// Score and ScoreSource are set by the profile list read when the profile's
	// model and effort match a score. They are not stored with the profile.
	Score       *float64 `json:"score,omitempty"`
	ScoreSource string   `json:"score_source,omitempty"`
}

// WorkerProfileMachineAvailability describes how one online machine can run a
// registered worker profile.
type WorkerProfileMachineAvailability struct {
	Machine       string   `json:"machine"`
	Available     bool     `json:"available"`
	ResolvedModel string   `json:"resolved_model,omitempty"`
	Closest       []string `json:"closest,omitempty"`
	Ambiguous     []string `json:"ambiguous,omitempty"`
}

// ResolveWorkerProfileModel resolves a registered profile against one
// machine's model list. It prefers an exact ID. If the profile and a listed
// ID have different providers but the same name after the first slash, that
// listed ID is used when it is the only match. A bare profile model resolves
// to the one provider-qualified ID with that exact model part. Ambiguous
// contains all listed IDs when more than one provider has that name.
func ResolveWorkerProfileModel(model string, models []string) (resolved string, ambiguous []string) {
	for _, candidate := range models {
		if candidate == model {
			return candidate, nil
		}
	}
	provider, name := "", model
	if separator := strings.IndexByte(model, '/'); separator > 0 {
		if separator == len(model)-1 {
			return "", nil
		}
		provider, name = model[:separator], model[separator+1:]
	}
	if name == "" {
		return "", nil
	}
	seen := map[string]bool{}
	for _, candidate := range models {
		i := strings.IndexByte(candidate, '/')
		if i <= 0 || i == len(candidate)-1 || candidate[i+1:] != name || seen[candidate] {
			continue
		}
		if provider != "" && candidate[:i] == provider {
			continue
		}
		seen[candidate] = true
		ambiguous = append(ambiguous, candidate)
	}
	sort.Strings(ambiguous)
	if len(ambiguous) == 1 {
		return ambiguous[0], nil
	}
	return "", ambiguous
}

type WorkerProfileRequest struct {
	Name    string `json:"name,omitempty"`
	Harness string `json:"harness,omitempty"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	// Machines limits the profile to these machines. Empty means any machine
	// with the harness.
	Machines []string `json:"machines,omitempty"`
	// Test asks for a short real start with the model before the profile is
	// saved.
	Test bool `json:"test,omitempty"`
}
type WorkerProfileFrame struct {
	WorkerProfileRequest
	Requester string `json:"requester"`
	// Actor says who the change acts as: owner, the CTO, or the CTO on the
	// owner's words. Empty means the owner.
	Actor string `json:"actor,omitempty"`
}

const (
	OpWorkerProfiles      = "worker_profiles"
	OpWorkerProfileAdd    = "worker_profile_add"
	OpWorkerProfileRemove = "worker_profile_remove"
)

// Selection maps both older inventory ids and separate effort fields to the
// same model selection used by worker starts.
func (p WorkerProfile) Selection() ModelSelection {
	return ParseModelSelection(p.Harness, "", p.Model, p.Effort)
}

// DifficultyJudgePick asks the gateway to rotate a normal-level worker profile
// on the requesting machine. ExcludeProvider is used for the backup judge.
type DifficultyJudgePick struct {
	ExcludeProvider string `json:"exclude_provider,omitempty"`
}

// DifficultyJudgeChoice is empty when no eligible profile is available.
type DifficultyJudgeChoice struct {
	Machine  string `json:"machine"`
	Harness  string `json:"harness,omitempty"`
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
}

const OpDifficultyJudgePick = "difficulty_judge_pick"
