package workers

import (
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/model"
	"github.com/niparis/agent-net/internal/protocol"
)

// workerDifficultyLead begins every start note with the judge result that set
// the level. A failed judge says why the start used normal.
func workerDifficultyLead(a *protocol.WorkerAssessment, level string) string {
	if a != nil && a.Error != "" {
		return "difficulty: no assessment (" + a.Error + "); started at " + level
	}
	if a != nil && a.Label != "" && protocol.WorkerLevel(a) == a.Label {
		return "difficulty " + a.DifficultyLine()
	}
	if a != nil && a.Label != "" {
		return "difficulty: no assessment (the judge confidence is low); started at " + level
	}
	return "difficulty: no assessment (no judge result); started at " + level
}

// workerDifficultyWhy is the first part of the short why line when the judge
// gave no assessment. It stays short on purpose: the full judge error is in the
// start note. Empty means the judge scored the task, so the usual
// "difficulty <level> (D x.xx)" is true.
func workerDifficultyWhy(a *protocol.WorkerAssessment, level string) string {
	switch {
	case a == nil:
		return "difficulty: not judged (no judge result), started at " + level
	case a.Error != "":
		return "difficulty: not judged (judge failed), started at " + level
	case a.Label != "" && protocol.WorkerLevel(a) != a.Label:
		return "difficulty: not judged (the judge confidence is low), started at " + level
	}
	return ""
}

// WorkerChoiceNote leaves the parenthesis open for resolution and protection notes.
//
// A pick by cell record says which bucket it read, the chosen cell, the best
// cell and what was left out (decision 0105). A row recorded before the level
// rule was removed says so first and then gives that rule's own note.
func WorkerChoiceNote(level string, choice protocol.WorkerModelChoice, candidates []protocol.WorkerModelCandidate, scores []protocol.ModelScore, minimums map[string]float64) string {
	if choice.PickNote != "" && !choice.Fallback {
		note := choice.PickNote
		if choice.QuotaNote != "" {
			note += "; " + choice.QuotaNote
		}
		if choice.Weight > 0 {
			note += fmt.Sprintf("; rotation weight %.2f", choice.Weight)
		}
		if choice.ShareNote != "" {
			note += "; " + choice.ShareNote
		}
		return note
	}
	note := fmt.Sprintf("%g, good enough", choice.Score)
	if choice.Fallback {
		note = choice.PickNote + "; " + note
	}
	if choice.QuotaNote != "" {
		note += "; " + choice.QuotaNote
	} else {
		note += "; no quota pace reading"
	}
	if choice.Weight > 0 {
		note += fmt.Sprintf("; rotation weight %.2f", choice.Weight)
	}
	if choice.ShareNote != "" {
		note += "; " + choice.ShareNote
	}
	for _, c := range candidates {
		n := c.Track.Complete + c.Track.Partial + c.Track.Failed
		if c.Model != choice.Model && n >= 5 && 2*c.Track.Complete < n {
			note += "; " + c.Model + " has a poor track record"
			break
		}
	}
	for _, c := range candidates {
		score, fit, eligible, ok := protocol.WorkerCandidateFit(c, level, scores, minimums)
		if ok && eligible && score > choice.Score {
			name := c.Name
			if name == "" {
				name = c.Model
			}
			note += "; " + name + " kept for harder work"
		}
		if !ok || eligible || fit != "good" && fit != "excellent" {
			continue
		}
		name := c.Name
		if name == "" {
			name = c.Harness + " " + c.Model
		}
		note += "; " + name + " excluded: its max is " + protocol.WorkerMaximumLevel(score, minimums) + " (automatic picks may be at most one level below their max)"
	}
	return note
}

// WorkerModelCandidates builds the roster shared by starts and previews.
func (c *Coordinator) WorkerModelCandidates(node *protocol.NodeView, profiles []protocol.WorkerProfile, providers protocol.WorkerProviders, quotas *protocol.Quotas, harness string) ([]protocol.WorkerModelCandidate, []string, map[string]string, error) {
	return c.WorkerModelCandidatesWith(&CandidateFacts{}, nil, node, profiles, providers, quotas, harness)
}

// CandidateFacts holds what the roster reads about one machine. A caller that
// has already read some of it fills those fields in, and the roster does not
// read them again. What is left empty is read from the store when needed.
type CandidateFacts struct {
	Tracks     []protocol.TrackRecord
	HaveTracks bool
	Failures   map[string]map[string]bool
	Successes  map[string]map[string]time.Time
	// Auth answers, per harness, whether a model's provider failed to sign in.
	Auth map[string]func(model string) bool
}

// authChecks is a copy for one Choose call, which adds to the map it gets.
func (f *CandidateFacts) authChecks() map[string]func(model string) bool {
	return maps.Clone(f.Auth)
}

func (f *CandidateFacts) trackRecords(s *Store, node string) ([]protocol.TrackRecord, error) {
	if !f.HaveTracks {
		tracks, err := s.TrackRecords(node, 0)
		if err != nil {
			return nil, err
		}
		f.Tracks, f.HaveTracks = tracks, true
	}
	return f.Tracks, nil
}

func (f *CandidateFacts) recentFailures(s *Store, node, harness string) (map[string]bool, error) {
	if m, ok := f.Failures[harness]; ok {
		return m, nil
	}
	m, err := s.RecentWorkerFailures(node, harness)
	if err != nil {
		return nil, err
	}
	if f.Failures == nil {
		f.Failures = map[string]map[string]bool{}
	}
	f.Failures[harness] = m
	return m, nil
}

func (f *CandidateFacts) succeededModels(c *Coordinator, node, harness string) (map[string]time.Time, error) {
	if m, ok := f.Successes[harness]; ok {
		return m, nil
	}
	m, err := c.deps.SucceededModels(node, harness)
	if err != nil {
		return nil, err
	}
	if f.Successes == nil {
		f.Successes = map[string]map[string]time.Time{}
	}
	f.Successes[harness] = m
	return m, nil
}

func (f *CandidateFacts) authBlocked(c *Coordinator, node, harness, model string) (bool, error) {
	check, ok := f.Auth[harness]
	if !ok {
		if c.deps.ModelAuthChecker != nil {
			var err error
			if check, err = c.deps.ModelAuthChecker(node, harness); err != nil {
				return false, err
			}
		}
		if f.Auth == nil {
			f.Auth = map[string]func(model string) bool{}
		}
		f.Auth[harness] = check
	}
	return check != nil && check(model), nil
}

// WorkerModelCandidatesWith is workerModelCandidates with the reads the caller
// already has. A non-nil roster records why each profile was left out, at the
// place this build drops it.
func (c *Coordinator) WorkerModelCandidatesWith(facts *CandidateFacts, roster *NotStartedRoster, node *protocol.NodeView, profiles []protocol.WorkerProfile, providers protocol.WorkerProviders, quotas *protocol.Quotas, harness string) ([]protocol.WorkerModelCandidate, []string, map[string]string, error) {
	tracks, err := facts.trackRecords(c.store, node.NodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	earlyLevels, err := c.store.RecentEarlyQuitLevels(node.NodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	trackByModel := make(map[string]protocol.TrackRecord, len(tracks))
	for _, track := range tracks {
		trackByModel[track.Harness+"\x00"+track.Model] = track
	}
	var candidates []protocol.WorkerModelCandidate
	var skippedProfiles []string
	// notListed are the profiles whose model the machine cannot run.
	var notListed []string
	resolutionNotes := map[string]string{}
	// harnessReason is why a whole harness was left out; the roster reports it
	// once for each of its profiles.
	harnessReason := map[string]string{}
	for _, h := range node.Harnesses {
		switch {
		case h.SignedIn == "no":
			harnessReason[h.Name] = "not signed in on " + node.Hostname
			skippedProfiles = append(skippedProfiles, fmt.Sprintf("%s skipped on %s: not signed in", h.Name, node.Hostname))
			continue
		case !protocol.WorkerHarnessSupported(h.Name):
			harnessReason[h.Name] = "harness " + h.Name + " is not supported"
			continue
		case harness != "" && harness != h.Name:
			harnessReason[h.Name] = "harness " + h.Name + " was not asked for"
			continue
		}
		failures, err := facts.recentFailures(c.store, node.NodeID, h.Name)
		if err != nil {
			return nil, nil, nil, err
		}
		successes, err := facts.succeededModels(c, node.NodeID, h.Name)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, profile := range profiles {
			if profile.Harness != h.Name {
				continue
			}
			resolved, ambiguous := protocol.ResolveWorkerProfileModel(profile.Selection().ModelID(), h.Models)
			if resolved == "" && len(ambiguous) == 0 && protocol.HarnessListsModels(h.Name) {
				// The harness lists what it can run here, and this model is
				// not in the list: a start would fail at launch.
				if roster != nil {
					roster.add(profileRosterName(profile), notAvailableOn+node.Hostname, rosterUnavailable)
				}
				notListed = append(notListed, profile.Name)
				continue
			}
			if resolved == "" {
				// Claude's fixed table and a name several providers share
				// are hints only. The profile model is tried on the machine
				// and the start reports the harness's own answer.
				resolved = profile.Selection().ModelID()
				if len(ambiguous) > 0 {
					resolutionNotes[h.Name+"\x00"+protocol.ParseModelSelection(profile.Harness, "", resolved, profile.Effort).LegacyModel()] =
						fmt.Sprintf("%s: model %s is ambiguous on %s (%s); the start will test it", profile.Name, profile.Model, node.Hostname, strings.Join(ambiguous, ", "))
				}
			}
			if failure, ok := c.store.ModelUnavailable(node.NodeID, h.Name, resolved); ok {
				// It failed at launch here since the last inventory.
				if roster != nil {
					roster.add(profileRosterName(profile), notAvailableOn+node.Hostname+": "+failure, rosterUnavailable)
				}
				notListed = append(notListed, profile.Name)
				continue
			}
			blocked, err := facts.authBlocked(c, node.NodeID, h.Name, resolved)
			if err != nil {
				return nil, nil, nil, err
			}
			if blocked {
				if roster != nil {
					roster.add(profileRosterName(profile), "provider authentication failed", rosterUnavailable)
				}
				skippedProfiles = append(skippedProfiles, fmt.Sprintf("%s skipped on %s: provider authentication failed", profile.Name, node.Hostname))
				continue
			}
			if !protocol.WorkerProviderAllowed(h.Name, resolved, providers.Providers, quotas) {
				if roster != nil {
					roster.add(profileRosterName(profile), "provider "+protocol.ProfileProvider(h.Name, resolved)+" is not in your worker providers", rosterUnavailable)
				}
				continue
			}
			model := resolved
			model = protocol.ParseModelSelection(profile.Harness, "", model, profile.Effort).LegacyModel()
			candidates = append(candidates, protocol.WorkerModelCandidate{Name: profile.Name, Harness: h.Name, Model: model, DefaultEffort: h.ModelDefaultEfforts[resolved], EarlyQuitLevels: earlyLevels[h.Name+"\x00"+model], Failed: failures[model], Succeeded: !successes[model].IsZero(), Track: trackByModel[h.Name+"\x00"+model]})
			if resolved != profile.Model {
				resolutionNotes[h.Name+"\x00"+model] = fmt.Sprintf("%s: %s resolved to %s on %s", profile.Name, profile.Model, resolved, node.Hostname)
			}
		}
	}
	if len(notListed) > 0 {
		skippedProfiles = append(skippedProfiles, notAvailableOn+node.Hostname+": "+strings.Join(notListed, ", "))
	}
	if roster != nil {
		// Profiles that never reached the loop above: their harness is not
		// installed on this machine, or the harness was skipped as a whole.
		for _, c := range candidates {
			roster.mark(rosterName(c.Name, c.Harness, c.Model))
		}
		for _, profile := range profiles {
			if roster.marked(profileRosterName(profile)) {
				continue
			}
			reason, ok := harnessReason[profile.Harness]
			if !ok {
				reason = "harness " + profile.Harness + " is not installed on " + node.Hostname
			}
			roster.add(profileRosterName(profile), reason, rosterUnavailable)
		}
	}

	return candidates, skippedProfiles, resolutionNotes, nil
}

// notAvailableOn opens the note of a profile whose model a machine cannot run.
const notAvailableOn = "left out, not available on "

// FilterWorkerFamilies removes excluded makers before scoring and rotation. A
// non-nil roster records each removed candidate with the family that removed it.
func FilterWorkerFamilies(candidates []protocol.WorkerModelCandidate, excluded []string, roster *NotStartedRoster) ([]protocol.WorkerModelCandidate, string, error) {
	if len(excluded) == 0 {
		return candidates, "", nil
	}
	deny := map[string]bool{}
	for _, family := range excluded {
		if f := strings.ToLower(strings.TrimSpace(family)); f != "" {
			deny[f] = true
		}
	}
	var kept []protocol.WorkerModelCandidate
	var skipped []string
	families := map[string]bool{}
	for _, c := range candidates {
		family := protocol.ModelFamily(c.Harness, c.Model)
		if family == "" {
			family = "unknown"
		}
		families[family] = true
		if deny[family] {
			skipped = append(skipped, c.Harness+" "+c.Model+" ("+family+")")
			if roster != nil {
				roster.add(rosterName(c.Name, c.Harness, c.Model), "removed by family filter ("+family+")", rosterFamily)
			}
		} else {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 && len(candidates) > 0 {
		var denied, available []string
		for f := range deny {
			denied = append(denied, f)
		}
		for f := range families {
			available = append(available, f)
		}
		sort.Strings(denied)
		sort.Strings(available)
		return nil, "", fmt.Errorf("no models remain after excluding families %s; available families: %s", strings.Join(denied, ", "), strings.Join(available, ", "))
	}
	if len(skipped) == 0 {
		return kept, "", nil
	}
	return kept, "skipped for family rule: " + strings.Join(skipped, ", "), nil
}

// Roster ranks order the lines from closest to qualifying to furthest away. The
// picker's own ranks cover the candidates it scored; the build stages before
// the chooser sort after them.
const (
	rosterFloor       = protocol.LeftOutNoScore + 1
	rosterFamily      = protocol.LeftOutNoScore + 2
	rosterUnavailable = protocol.LeftOutNoScore + 3
)

// rosterItem is one registered profile the build left out, with the reason it
// recorded and a rank for the print order.
type rosterItem struct {
	name   string
	reason string
	rank   int
}

// NotStartedRoster collects the reason each registered profile was left out.
// The candidate build records each reason where it drops the profile; this type
// only sorts and prints them, so there is one place that decides.
type NotStartedRoster struct {
	items []rosterItem
	seen  map[string]bool
}

func NewNotStartedRoster() *NotStartedRoster {
	return &NotStartedRoster{seen: map[string]bool{}}
}

// add records one profile and its reason. Lower ranks print first.
func (r *NotStartedRoster) add(name, reason string, rank int) {
	r.mark(name)
	r.items = append(r.items, rosterItem{name: name, reason: reason, rank: rank})
}

// mark says a profile was considered without being left out (it is a candidate).
func (r *NotStartedRoster) mark(name string) {
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	r.seen[name] = true
}

func (r *NotStartedRoster) marked(name string) bool { return r.seen[name] }

// Format prints one line per profile, closest to qualifying first. It never
// decides why a profile was left out.
func (r *NotStartedRoster) Format() string {
	items := append([]rosterItem(nil), r.items...)
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].rank != items[j].rank {
			return items[i].rank < items[j].rank
		}
		return items[i].name < items[j].name
	})
	lines := make([]string, 0, len(items))
	for _, it := range items {
		lines = append(lines, "  "+it.name+": "+it.reason)
	}
	if len(lines) == 0 {
		return "  (no registered profile was checked)"
	}
	return strings.Join(lines, "\n")
}

// rosterName is the name a profile or candidate is reported under.
func rosterName(name, harness, model string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	return harness + " " + model
}

func profileRosterName(p protocol.WorkerProfile) string {
	return rosterName(p.Name, p.Harness, p.Model)
}

// notStartedReason is the refusal when the picker found no model: every
// registered profile with the reason the candidate build recorded for it.
func notStartedReason(difficulty string, roster *NotStartedRoster) string {
	return fmt.Sprintf("no model qualifies for %s; registered profiles:\n%s\nregister a profile for %s, or pass model explicitly", difficulty, roster.Format(), difficulty)
}

// rosterRankForSkip orders gate skips in the refusal roster.
func rosterRankForSkip(check string) int {
	switch check {
	case "floor":
		return rosterFloor
	case "installed", "signed-in", "auth":
		return rosterUnavailable
	}
	return protocol.LeftOutQuota
}

// appendGateSkips adds the gate's refusals to the roster a start shows when
// no candidate is left.
func appendGateSkips(roster *NotStartedRoster, skips []model.Skip) {
	for _, skip := range skips {
		if skip.Candidate.Name == "" && skip.Candidate.Harness == "" {
			continue
		}
		roster.add(skip.Candidate.Label(), "skipped: "+skip.Reason, rosterRankForSkip(skip.Check))
	}
}
