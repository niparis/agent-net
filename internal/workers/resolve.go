package workers

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// ResolveWorkerModel applies the machine's model inventory and ranking to an
// explicit name. quotas is the start's owner-wide reading.
func (c *Coordinator) ResolveWorkerModel(node *protocol.NodeView, hi *protocol.HarnessInfo, harness, model, modelNote string, quotas *protocol.Quotas, effortOverride ...string) (string, string, error) {
	resolved, note, _, err := c.resolveWorkerModel(node, hi, harness, model, modelNote, quotas, effortOverride...)
	return resolved, note, err
}

// resolveWorkerModel resolves model against hi. matched is false when the
// model was not found in the harness's inventory (or the harness has no list)
// and no worker profile named that harness.
func (c *Coordinator) resolveWorkerModel(node *protocol.NodeView, hi *protocol.HarnessInfo, harness, model, modelNote string, quotas *protocol.Quotas, effortOverride ...string) (string, string, bool, error) {
	profiles, err := c.store.WorkerProfiles()
	if err != nil {
		return "", "", false, err
	}
	profileMatched := false
	for _, profile := range profiles {
		override := ""
		if len(effortOverride) > 0 {
			override = effortOverride[0]
		}
		askedSelection := protocol.ParseModelSelection(harness, "", model, override)
		if !strings.EqualFold(profile.Name, askedSelection.Model) {
			continue
		}
		if profile.Harness != harness {
			return "", "", false, reject("worker profile %q requires %s, not %s", profile.Name, profile.Harness, harness)
		}
		effort := askedSelection.Effort
		if effort == "" {
			effort = profile.Effort
		}
		model = protocol.ParseModelSelection(profile.Harness, "", profile.Model, effort).LegacyModel()
		modelNote = appendModelNote(modelNote, fmt.Sprintf("worker profile %q: %s %s", profile.Name, harness, model))
		profileMatched = true
		break
	}
	if harness == "agy" {
		override := ""
		if len(effortOverride) > 0 {
			override = effortOverride[0]
		}
		selected := protocol.ParseModelSelection(harness, "", model, override)
		if selected.Effort != "" {
			var bases []string
			seen := map[string]bool{}
			for _, id := range hi.Models {
				base := protocol.ParseModelSelection(harness, "", id, "").Model
				if !seen[base] {
					bases = append(bases, base)
					seen[base] = true
				}
			}
			resolved, resolveErr := protocol.ResolveModel(selected.Model, bases, nil, nil)
			if resolveErr != nil {
				return "", "", false, reject("agy model: %v", resolveErr)
			}
			selected.Model = resolved
			if _, buildErr := selected.Arguments(hi.Models); buildErr != nil {
				return "", "", false, reject("%v", buildErr)
			}
			result := selected.LegacyModel()
			if result != model {
				modelNote = appendModelNote(modelNote, model+" -> "+result)
			}
			return result, modelNote, true, nil
		}
	}
	// Claude Code takes and checks its own model names, so the name goes to it as given.
	if model == "" || harness == "claude" {
		return model, modelNote, model == "" || profileMatched || isClaudeModelName(model), nil
	}
	if len(hi.Models) == 0 {
		return model, appendModelNote(modelNote, fmt.Sprintf("no %s model list is stored on %s; the start will test %s", harness, node.Hostname, model)), profileMatched, nil
	}
	{
		usage, err := c.deps.ModelUsage(node.NodeID, harness, time.Duration(protocol.ModelUsageDays)*24*time.Hour)
		if err != nil {
			return "", "", false, err
		}
		asked := model
		profileModel, profileEffort := protocol.SplitModelLevel(asked)
		for _, profile := range profiles {
			if profile.Harness != harness || profile.Model != profileModel {
				continue
			}
			resolved, ambiguous := protocol.ResolveWorkerProfileModel(profile.Selection().ModelID(), hi.Models)
			if len(ambiguous) > 0 {
				modelNote = appendModelNote(modelNote, fmt.Sprintf("worker profile %q model %s is ambiguous on %s (%s); the start will test the profile model", profile.Name, profile.Model, node.Hostname, strings.Join(ambiguous, ", ")))
			}
			if resolved != "" {
				if resolved != profile.Model {
					modelNote = appendModelNote(modelNote, fmt.Sprintf("%s: %s resolved to %s on %s", profile.Name, profile.Model, resolved, node.Hostname))
				}
				asked = resolved
				if profileEffort != "" {
					asked += ":" + profileEffort
				}
			}
			break
		}
		failedAt, err := c.deps.FailedModels(node.NodeID, harness)
		if err != nil {
			return "", "", false, err
		}
		succeededAt, err := c.deps.SucceededModels(node.NodeID, harness)
		if err != nil {
			return "", "", false, err
		}
		res, err := protocol.ResolveWorkerModelRankedQuota(harness, asked, hi.Models, usage, hi.ModelProviders, failedSet(failedAt), failedSet(succeededAt), quotas)
		if err != nil {
			var nm *protocol.NoModelMatchError
			var pu *protocol.PayPerUseModelError
			switch {
			case errors.As(err, &pu):
				return "", "", false, reject("%s model %v on %s", harness, err, node.Hostname)
			case errors.As(err, &nm):
				// The stored list is only a hint. A model the list does not
				// have may still be new: the start itself tests it when the
				// harness was named explicitly or by a profile.
				modelNote = appendModelNote(modelNote, fmt.Sprintf("%s is not in the last model list from %s; the start will test it", asked, node.Hostname))
				return model, modelNote, profileMatched, nil
			}
			return "", "", false, reject("model on %s: %v", node.Hostname, err)
		}
		resolved := res.Model
		if resolved != asked || len(res.Demoted) > 0 {
			modelNote = appendModelNote(modelNote, asked+" -> "+resolved)
		}
		if len(res.Demoted) > 0 {
			var parts []string
			for _, m := range res.Demoted {
				parts = append(parts, fmt.Sprintf("%s failed a worker at %s", m, failedAt[m].Format("15:04 on 2006-01-02")))
			}
			sort.Strings(parts)
			if failedAt[resolved].IsZero() {
				modelNote += " (" + strings.Join(parts, "; ") + ", so it ranks last for " + fmt.Sprint(protocol.ModelFailureHours) + " hours)"
			} else {
				modelNote += " (" + strings.Join(parts, "; ") + ": no other model matched)"
			}
		}
		model = resolved
	}
	return model, modelNote, true, nil
}

// WorkerHarnessOrder orders the harnesses for an explicit model when the
// caller named none. It resolves the model against every harness that
// reported a list and prefers a subscription-backed harness over a
// pay-per-use one (decision 0026, amendment). A bare name that only matches a
// pay-per-use provider is refused with the full id to use. Each entry carries
// the harness's resolved model, so the gate can refuse an exhausted harness
// and take the next one. quotas is the start's owner-wide reading.
func (c *Coordinator) WorkerHarnessOrder(node *protocol.NodeView, model string, quotas *protocol.Quotas) ([]protocol.WorkerModelCandidate, map[string]string, error) {
	type candidate struct {
		harness      string
		model        string
		signedIn     bool
		subscription bool
		exact        bool
		listed       bool
		order        int
	}
	profiles, err := c.store.WorkerProfiles()
	if err != nil {
		return nil, nil, err
	}
	notes := map[string]string{}
	profileHarness := ""
	for _, p := range profiles {
		name, _ := protocol.SplitModelLevel(model)
		if strings.EqualFold(p.Name, name) {
			profileHarness = p.Harness
			break
		}
	}
	var cands []candidate
	var checked []string
	var payErr, opencodeErr, firstErr error
	for i := range node.Harnesses {
		h := &node.Harnesses[i]
		if !protocol.WorkerHarnessSupported(h.Name) || h.SignedIn == "no" || profileHarness != "" && profileHarness != h.Name {
			continue
		}
		checked = append(checked, h.Name)
		resolved, note, matched, err := c.resolveWorkerModel(node, h, h.Name, model, "", quotas)
		if err != nil {
			var pe *protocol.PayPerUseModelError
			if errors.As(err, &pe) && payErr == nil {
				payErr = err
			}
			if h.Name == "opencode" {
				opencodeErr = err
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !matched {
			continue
		}
		if note != "" {
			notes[h.Name+"\x00"+resolved] = note
		}
		blocked, err := c.deps.ModelAuthBlocked(node.NodeID, h.Name, resolved)
		if err != nil {
			return nil, nil, err
		}
		if blocked {
			continue
		}
		cands = append(cands, candidate{
			harness:      h.Name,
			model:        resolved,
			signedIn:     h.SignedIn == "yes",
			subscription: protocol.SubscriptionProvider(h.Name, resolved, quotas),
			exact:        protocol.ModelIDWrittenInFull(model, resolved),
			listed:       len(h.Models) > 0,
			order:        i,
		})
	}
	if len(cands) == 0 {
		switch {
		case payErr != nil:
			return nil, nil, payErr
		case opencodeErr != nil:
			return nil, nil, opencodeErr
		case firstErr != nil:
			return nil, nil, firstErr
		}
		if len(checked) > 0 {
			sort.Strings(checked)
			return nil, nil, reject("no harness on %s lists %q (checked: %s)", node.Hostname, model, strings.Join(checked, ", "))
		}
		return nil, nil, reject("no harness on %s lists %q", node.Hostname, model)
	}
	// A harness with no stored list is a fallback only: it must not hide a
	// harness that actually lists the model, nor a pay-per-use refusal from a
	// listed harness.
	var listed, unlisted []candidate
	for _, c := range cands {
		if c.listed {
			listed = append(listed, c)
		} else {
			unlisted = append(unlisted, c)
		}
	}
	if len(listed) > 0 {
		cands = listed
	} else {
		switch {
		case payErr != nil:
			return nil, nil, payErr
		case opencodeErr != nil:
			return nil, nil, opencodeErr
		}
		cands = unlisted
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].listed != cands[j].listed {
			return cands[i].listed
		}
		if cands[i].signedIn != cands[j].signedIn {
			return cands[i].signedIn
		}
		if cands[i].subscription != cands[j].subscription {
			return cands[i].subscription
		}
		if cands[i].exact != cands[j].exact {
			return cands[i].exact
		}
		return cands[i].order < cands[j].order
	})
	out := make([]protocol.WorkerModelCandidate, len(cands))
	for i, c := range cands {
		out[i] = protocol.WorkerModelCandidate{Name: c.harness, Harness: c.harness, Model: c.model}
	}
	return out, notes, nil
}

// isClaudeModelName reports whether model is a Claude Code model ID
// ("claude-...") or one of the aliases Claude Code accepts (opus, sonnet,
// haiku, fable, and their [1m] forms).
func isClaudeModelName(model string) bool {
	base, _ := protocol.SplitModelLevel(strings.TrimSpace(model))
	name := strings.ToLower(base)
	if strings.Contains(name, "/") {
		return false
	}
	if strings.HasPrefix(name, "claude-") && len(name) > len("claude-") {
		return true
	}
	switch strings.TrimSuffix(name, "[1m]") {
	case "opus", "sonnet", "haiku", "fable":
		return true
	}
	return false
}

// failedSet is the model IDs of a FailedModels result, as the ranked
// resolvers take them.
func failedSet(m map[string]time.Time) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}
