package workers

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// ProfileTargets picks the machines a new profile is checked on: the ones it
// is configured for, or every online machine with the harness when it names
// none.
func (c *Coordinator) ProfileTargets(nodes []protocol.NodeView, harness string, machines []string) ([]protocol.NodeView, error) {
	byName := map[string]protocol.NodeView{}
	for _, node := range nodes {
		byName[strings.ToLower(node.Hostname)] = node
		byName[strings.ToLower(node.NodeID)] = node
	}
	var targets []protocol.NodeView
	if len(machines) > 0 {
		seen := map[string]bool{}
		for _, name := range machines {
			node, ok := byName[strings.ToLower(name)]
			if !ok {
				return nil, reject("unknown machine %q", name)
			}
			if seen[node.NodeID] {
				continue
			}
			seen[node.NodeID] = true
			has := false
			for _, h := range node.Harnesses {
				if h.Name == harness {
					has = true
				}
			}
			if !has {
				return nil, reject("%s is not installed on %s", harness, node.Hostname)
			}
			if c.deps.NodeOnline != nil && !c.deps.NodeOnline(node.NodeID) {
				return nil, reject("machine %s is offline, cannot check the model live", node.Hostname)
			}
			targets = append(targets, node)
		}
		return targets, nil
	}
	for _, node := range nodes {
		if c.deps.NodeOnline != nil && !c.deps.NodeOnline(node.NodeID) {
			continue
		}
		for _, h := range node.Harnesses {
			if h.Name == harness {
				targets = append(targets, node)
				break
			}
		}
	}
	if len(targets) == 0 {
		return nil, reject("no online machine has %s, so the model cannot be checked live", harness)
	}
	return targets, nil
}

// WithWorkerProfileAvailability fills each profile's machines and availability
// from the live node list.
func WithWorkerProfileAvailability(profiles []protocol.WorkerProfile, nodes []protocol.NodeView, scores []protocol.ModelScore, history ...map[string]map[string]bool) []protocol.WorkerProfile {
	histories := map[string]map[string]bool{}
	if len(history) > 0 && history[0] != nil {
		histories = history[0]
	}
	out := append([]protocol.WorkerProfile(nil), profiles...)
	for i := range out {
		var checked []string
		var closest []string
		var machineAvailability []protocol.WorkerProfileMachineAvailability
		seenMachines := map[string]bool{}
		seenClosest := map[string]bool{}
		available := false
		known := false
		configured := map[string]bool{}
		for _, name := range out[i].Machines {
			configured[strings.ToLower(name)] = true
		}
		history := histories[out[i].Name]
		for _, node := range nodes {
			for _, harness := range node.Harnesses {
				if harness.Name != out[i].Harness {
					continue
				}
				machine := node.Hostname
				if machine == "" {
					machine = node.NodeID
				}
				if machine != "" && seenMachines[machine] {
					continue
				}
				inHistory := history[node.NodeID] || history[machine]
				if len(configured) > 0 && !configured[strings.ToLower(machine)] && !configured[strings.ToLower(node.NodeID)] && !inHistory {
					continue
				}
				known = true
				if machine != "" {
					checked = append(checked, machine)
					seenMachines[machine] = true
				}
				resolved, ambiguous := protocol.ResolveWorkerProfileModel(out[i].Selection().ModelID(), harness.Models)
				status := protocol.WorkerProfileMachineAvailability{Machine: machine}
				canRun := node.Online && harness.SignedIn != "no"
				if len(harness.Models) > 0 && protocol.HarnessListsModels(out[i].Harness) && resolved == "" {
					canRun = false
				}
				loginModel := resolved
				if loginModel == "" {
					loginModel = out[i].Selection().ModelID()
				}
				if harness.LoginMissing(loginModel) {
					canRun = false
				}
				if canRun {
					status.Available = true
					available = true
				}
				if resolved != "" && resolved != out[i].Model {
					status.ResolvedModel = resolved
				} else if resolved == "" {
					status.Ambiguous = ambiguous
					if len(ambiguous) > 0 {
						status.Closest = append([]string(nil), ambiguous...)
					} else {
						status.Closest = protocol.ClosestModels(out[i].Model, harness.Models, 3)
					}
					if len(status.Closest) > 3 {
						status.Closest = status.Closest[:3]
					}
					for _, model := range status.Closest {
						if !seenClosest[model] {
							closest = append(closest, model)
							seenClosest[model] = true
						}
					}
				}
				machineAvailability = append(machineAvailability, status)
			}
		}
		sort.Strings(checked)
		sort.Slice(machineAvailability, func(i, j int) bool {
			return machineAvailability[i].Machine < machineAvailability[j].Machine
		})
		sort.Strings(closest)
		if len(closest) > 3 {
			closest = closest[:3]
		}
		out[i].MachinesChecked = checked
		out[i].MachineAvailability = machineAvailability
		out[i].Available = nil
		out[i].Closest = nil
		if known {
			out[i].Available = &available
			if !available {
				out[i].Closest = closest
			}
		}
		if score, ok := protocol.LookupModelScoreWithDefaultEffort(out[i].Selection().LegacyModel(), out[i].Effort, scores); ok {
			value := score.Score
			out[i].Score = &value
			out[i].ScoreSource = score.Source
		}
	}
	return out
}

// profileCheckLimit is the bound of the live check. The gateway supplies it,
// and the package limit is the fallback when it supplies none.
func (c *Coordinator) profileCheckLimit() time.Duration {
	if c.deps.ProfileCheckLimit != nil {
		if limit := c.deps.ProfileCheckLimit(); limit > 0 {
			return limit
		}
	}
	return ProfileCheckTimeout
}

// ProfileAction verifies the requesting session and resolves new models
// against the live lists before changing the network roster. The live check is
// bounded by ProfileCheckLimit, so a caller never waits past its own bound.
func (c *Coordinator) ProfileAction(ctx context.Context, nodeID, action string, p protocol.WorkerProfileFrame, validate ...bool) (any, error) {
	// The roster is public, like charters: any caller but a worker may read
	// it, the CTO included. Changes also need a session on this machine.
	if action == "worker.profile.list" {
		if agent, ok, err := c.deps.AgentStored(p.Requester); err != nil {
			return nil, err
		} else if ok && agent.Worker != nil {
			return nil, reject("worker profiles require a non-worker session on this machine")
		}
		profiles, err := c.store.WorkerProfiles()
		if err != nil {
			return nil, err
		}
		nodes, err := c.deps.NodesWithState()
		if err != nil {
			return nil, err
		}
		scores, err := c.store.Scores()
		if err != nil {
			return nil, err
		}
		history := map[string]map[string]bool{}
		for _, profile := range profiles {
			nodesWithRuns, err := c.store.ProfileSuccessNodes(profile)
			if err != nil {
				return nil, err
			}
			history[profile.Name] = nodesWithRuns
		}
		return WithWorkerProfileAvailability(profiles, nodes, scores, history), nil
	}
	agent, ok, err := c.deps.AgentStored(p.Requester)
	if err != nil {
		return nil, err
	}
	if !ok || agent.NodeID != nodeID || agent.Worker != nil {
		return nil, reject("worker profiles require a non-worker session on this machine")
	}
	switch action {
	case "worker.profile.remove":
		if strings.TrimSpace(p.Name) == "" {
			return nil, reject("worker profile name is required")
		}
		if len(validate) > 0 && validate[0] {
			return nil, nil
		}
		if err := c.store.RemoveWorkerProfile(p.Name, WorkerProfileActor(p.Actor)); err != nil {
			return nil, err
		}
		c.event("worker_profile.remove", nodeID, p.Requester, "", p.Name)
		return map[string]bool{"removed": true}, nil
	case "worker.profile.add":
		harness := strings.ToLower(strings.TrimSpace(p.Harness))
		if !protocol.HarnessKnown(harness) {
			return nil, reject("unknown worker harness %q", harness)
		}
		model := strings.TrimSpace(p.Model)
		if model == "" || len(model) > 256 {
			return nil, reject("a model is required")
		}
		model, level := protocol.SplitModelLevel(model)
		effort := strings.ToLower(strings.TrimSpace(p.Effort))
		if level != "" && effort != "" && !strings.EqualFold(level, effort) {
			return nil, reject("conflicting model efforts")
		}
		if effort == "" {
			effort = strings.ToLower(level)
		}
		if effort != "" {
			_, valid := protocol.SplitModelLevel("model:" + effort)
			if valid == "" {
				return nil, reject("unknown effort %q", effort)
			}
		}
		if harness == "agy" {
			// agy writes the effort into the id ("gemini-4-hydrogen-high"), so
			// a dash suffix is the effort as well.
			sel := protocol.ParseModelSelection(harness, "", model, "")
			if sel.Effort != "" {
				if effort != "" && !strings.EqualFold(sel.Effort, effort) {
					return nil, reject("conflicting model efforts")
				}
				model, effort = sel.Model, strings.ToLower(sel.Effort)
			}
		}
		nodes, err := c.deps.Nodes()
		if err != nil {
			return nil, err
		}
		machines := CleanMachines(p.Machines)
		targets, err := c.ProfileTargets(nodes, harness, machines)
		if err != nil {
			return nil, err
		}
		var models, providers []string
		usage := map[string]int{}
		failed, succeeded := map[string]bool{}, map[string]bool{}
		providerSeen := map[string]bool{}
		seen := map[string]bool{}
		type liveList struct {
			node   protocol.NodeView
			models []string
		}
		var lists []liveList
		var failures []string
		machineName := func(node protocol.NodeView) string {
			if node.Hostname != "" {
				return node.Hostname
			}
			return node.NodeID
		}
		notListed := func(node protocol.NodeView, live []string, query string) string {
			msg := fmt.Sprintf("model %s is not listed by %s live", query, machineName(node))
			if closest := protocol.ClosestModels(query, live, 3); len(closest) > 0 {
				msg += "; closest: " + strings.Join(closest, ", ")
			}
			return msg
		}
		unknown := false
		checkCtx, cancel := context.WithCancel(ctx)
		if limit := c.profileCheckLimit(); limit > 0 {
			cancel()
			checkCtx, cancel = context.WithTimeout(ctx, limit)
		}
		defer cancel()
		checkErr := func(err error) error {
			limit := c.profileCheckLimit()
			if limit > 0 && checkCtx.Err() != nil {
				return reject("the model check did not finish within %s", limit)
			}
			return reject("%v", err)
		}
		for _, node := range targets {
			live, err := c.LiveModels(checkCtx, node, harness, "")
			if err != nil {
				if limit := c.profileCheckLimit(); limit > 0 && checkCtx.Err() != nil {
					return nil, checkErr(err)
				}
				if protocol.UnknownModelListText(err.Error()) {
					unknown = true
					continue
				}
				failures = append(failures, err.Error())
				continue
			}
			if len(live.Harnesses) == 0 {
				unknown = true
				continue
			}
			listed := live.Harnesses[0]
			if listed.Error != "" {
				if protocol.HarnessModelsUnknown(listed) {
					unknown = true
					continue
				}
				failures = append(failures, fmt.Sprintf("machine %s could not list %s models live: %s", machineName(node), harness, listed.Error))
				continue
			}
			if len(listed.Models) == 0 {
				unknown = true
				continue
			}
			lists = append(lists, liveList{node: node, models: listed.Models})
			used, err := c.deps.ModelUsage(node.NodeID, harness, protocol.ModelUsageDays*24*time.Hour)
			if err != nil {
				return nil, err
			}
			for id, n := range used {
				usage[id] += n
			}
			failures, err := c.deps.FailedModels(node.NodeID, harness)
			if err != nil {
				return nil, err
			}
			for id := range failures {
				failed[id] = true
			}
			successes, err := c.deps.SucceededModels(node.NodeID, harness)
			if err != nil {
				return nil, err
			}
			for id := range successes {
				succeeded[id] = true
			}
			for _, h := range node.Harnesses {
				if h.Name != harness {
					continue
				}
				for _, provider := range h.ModelProviders {
					if !providerSeen[provider] {
						providerSeen[provider] = true
						providers = append(providers, provider)
					}
				}
			}
			for _, m := range listed.Models {
				if !seen[m] {
					seen[m] = true
					models = append(models, m)
				}
			}
		}
		if len(models) == 0 {
			if !unknown {
				if len(failures) > 0 {
					return nil, reject("%s", strings.Join(failures, "; "))
				}
				return nil, reject("no online machine lists models for %s", harness)
			}
			// The live list is unknown on every target. Leave the exact
			// model as written instead of refusing the profile change.
		}
		var resolved string
		if len(models) == 0 {
			resolved = model
		} else if harness == "agy" && effort != "" {
			id, err := protocol.ResolveAgyEffortModel(model, effort, models)
			if err != nil {
				reasons := []string{fmt.Sprintf("model: %v", err)}
				for _, list := range lists {
					reasons = append(reasons, notListed(list.node, list.models, model))
				}
				reasons = append(reasons, failures...)
				return nil, reject("%s", strings.Join(reasons, "; "))
			}
			resolved = id
		} else {
			resolution, err := protocol.ResolveModelRanked(model, models, usage, providers, failed, succeeded)
			if err != nil {
				reasons := []string{fmt.Sprintf("model: %v", err)}
				for _, list := range lists {
					reasons = append(reasons, notListed(list.node, list.models, model))
				}
				reasons = append(reasons, failures...)
				return nil, reject("%s", strings.Join(reasons, "; "))
			}
			resolved = resolution.Model
		}
		var passing []protocol.NodeView
		for _, list := range lists {
			if found, _ := protocol.ResolveWorkerProfileModel(resolved, list.models); found != "" {
				passing = append(passing, list.node)
			} else {
				failures = append(failures, notListed(list.node, list.models, resolved))
			}
		}
		if len(lists) > 0 && len(passing) == 0 {
			return nil, reject("no machine can run %s: %s", resolved, strings.Join(failures, "; "))
		}
		if p.Test {
			testNode := targets[0]
			if len(passing) > 0 {
				testNode = passing[0]
			}
			tested, err := c.testModel(checkCtx, testNode, harness, resolved, effort)
			if err != nil {
				return nil, checkErr(err)
			}
			if !tested.OK {
				return nil, reject("test start on %s failed: %s", machineName(testNode), tested.Output)
			}
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = harness + " " + resolved
			if effort != "" {
				name += ":" + effort
			}
		}
		if len(name) > 300 || strings.ContainsAny(name, "\r\n\x00") {
			return nil, reject("bad profile name")
		}
		profile := protocol.WorkerProfile{Name: name, Harness: harness, Model: resolved, Effort: effort, Machines: machines, AddedBy: p.Requester, AddedAt: c.now().Unix()}
		if len(validate) > 0 && validate[0] {
			return nil, nil
		}
		if err := c.store.AddWorkerProfile(profile, WorkerProfileActor(p.Actor)); err != nil {
			return nil, err
		}
		c.event("worker_profile.add", nodeID, p.Requester, "", name)
		return profile, nil
	}
	return nil, reject("unknown worker profile action")
}

// event tells the gateway's event log about a roster change.
func (c *Coordinator) event(kind, nodeID, sessionID, messageID, detail string) {
	if c.deps.Event != nil {
		c.deps.Event(kind, nodeID, sessionID, messageID, detail)
	}
}
