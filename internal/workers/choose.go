package workers

import (
	"fmt"
	"sort"
	"time"

	"github.com/niparis/agent-net/internal/model"
	"github.com/niparis/agent-net/internal/protocol"
)

// ChooseRequest is one start's question: which candidate may run now. It
// carries the ranker's inputs and the machine's reading, so Choose can build
// one facts snapshot and decide once.
type ChooseRequest struct {
	Purpose    model.Purpose
	Node       *protocol.NodeView
	Candidates []protocol.WorkerModelCandidate
	Difficulty string
	// D is the judge's difficulty score when it has one.
	D float64
	// DifficultyNote opens the why line when the judge gave no score.
	DifficultyNote string
	Scores         []protocol.ModelScore
	Minimums       map[string]float64
	// Quotas is the one reading for the start: ownerQuotas with burn.
	Quotas    *protocol.Quotas
	Running   map[string]int
	Protected protocol.ProtectedProviders
	Floors    protocol.WorkerFloors
	// Auth answers whether one model of a harness is blocked, per harness the
	// caller already read. A harness left out is read through the coordinator's
	// checker.
	Auth map[string]func(model string) bool
	// Persist saves the rotation state after a real start. A preview passes
	// false, and DecideOnly forces it false.
	Persist bool
	// Rotation is a snapshot to decide on instead of the stored one: a preview
	// passes its own copy, so its pick matches a start without moving the
	// rotation the gateway will use next.
	Rotation *protocol.WorkerRotation
	// Facts is one snapshot a caller that decides many times already built
	// (a preview for each level, a backtest for each task). Nil builds it here.
	Facts *model.Facts
	// Prefer is the key of a candidate to try first without re-ranking it
	// away: a queued start asks the gate again for the model it already chose.
	Prefer string
	// OwnerNamed is true when the owner named the model of this start
	// himself. A model he paused (an owner score of 0) still runs then;
	// otherwise it is left out (decision 0188).
	OwnerNamed bool
}

// ChooseResult is the gate's answer and the note that explains it.
type ChooseResult struct {
	Choice protocol.WorkerModelChoice
	Note   string
	Skips  []model.Skip
	// Granted is the gate's value for the chosen candidate. Only Gate makes
	// one, so a route cannot launch a model this answer did not grant.
	Granted model.Granted
	// LeftOut names each candidate the ranker left out, with its reason.
	LeftOut []protocol.WorkerLeftOut
	// Pick is the pick's row for each candidate, with the gate's reason on each
	// candidate the gate skipped. Nil for a ranker that makes no pick.
	Pick []protocol.PickCandidate
	// list and facts stay with the answer, so a launch that fails can ask the
	// gate for the next candidate in the same list.
	list   []protocol.WorkerModelChoice
	facts  model.Facts
	checks model.Checks
	level  string
	// paused are the skips of the models the owner paused, so the answer
	// for the next candidate still names them.
	paused []model.Skip
}

// Next asks the gate for the next candidate in the same list, after the one
// it granted failed to launch. It reports false when the list has no further
// candidate that can run now.
func (r ChooseResult) Next() (ChooseResult, bool) {
	if r.Granted.IsZero() || len(r.list) == 0 {
		return ChooseResult{}, false
	}
	key := r.Granted.Candidate().Key()
	at := -1
	for i, c := range r.list {
		if c.Key() == key {
			at = i
			break
		}
	}
	if at < 0 || at+1 >= len(r.list) {
		return ChooseResult{}, false
	}
	rest := r.list[at+1:]
	granted, skips, err := model.Gate(orderCandidates(rest), r.checks, r.facts)
	if err != nil {
		return ChooseResult{}, false
	}
	skips = append(append([]model.Skip(nil), r.paused...), skips...)
	chosenKey := granted.Candidate().Key()
	index := -1
	for i, c := range rest {
		if c.Key() == chosenKey {
			index = i
			break
		}
	}
	if index < 0 {
		return ChooseResult{}, false
	}
	choice := rest[index]
	if index != 0 {
		choice.PickNote, choice.Weight, choice.ShareNote = "", 0, ""
		if choice.Why == "" {
			choice.Why = protocol.WhyLine(r.level, choice)
		}
	}
	return ChooseResult{Choice: choice, Note: joinModelNote(skipNotes(skips)), Skips: skips, Granted: granted, list: rest, facts: r.facts, checks: r.checks, level: r.level, paused: r.paused}, true
}

// joinModelNote joins note lines with the separator every model note uses.
func joinModelNote(lines []string) string {
	out := ""
	for _, line := range lines {
		if line == "" {
			continue
		}
		out = appendModelNote(out, line)
	}
	return out
}

// appendModelNote adds one note line to another.
func appendModelNote(note, more string) string {
	switch {
	case more == "":
		return note
	case note == "":
		return more
	}
	return note + "; " + more
}

// Choose is the one path an automatic worker start uses to pick a model
// (decision 0162): build the facts snapshot, rank the candidates, reorder
// them, then let the gate return the first that can run now. The ranker removes
// no candidate; every check that can refuse one is in the gate. The one
// exception is a model the owner paused: it is left out before the ranker, so
// no rule, draw or exploration can choose it (decision 0188).
func (c *Coordinator) Choose(req ChooseRequest) (ChooseResult, error) {
	policy := model.PolicyFor(req.Purpose)
	candidates, paused, pausedSkips := req.Candidates, []protocol.WorkerModelCandidate(nil), []model.Skip(nil)
	if !req.OwnerNamed && protocol.PausesAny(req.Scores) {
		candidates = make([]protocol.WorkerModelCandidate, 0, len(req.Candidates))
		for _, c := range req.Candidates {
			if protocol.WorkerModelPaused(c, req.Scores) {
				paused = append(paused, c)
				pausedSkips = append(pausedSkips, model.Skip{Candidate: c, Check: checkPaused, Reason: protocol.PausedByOwner})
				continue
			}
			candidates = append(candidates, c)
		}
	}
	// refuse is an answer with no candidate that still names the paused ones,
	// so the caller's refusal says why they were not used.
	refuse := func(err error) (ChooseResult, error) {
		return ChooseResult{Skips: pausedSkips, Note: joinModelNote(skipNotes(pausedSkips))}, err
	}
	if len(candidates) == 0 && len(paused) > 0 {
		return refuse(fmt.Errorf("no candidate can run now: %s", joinModelNote(skipNotes(pausedSkips))))
	}
	var facts model.Facts
	var err error
	if req.Facts != nil {
		facts = *req.Facts
	} else {
		facts, err = c.chooseFacts(req.Node, candidates, req.Quotas, req.Floors, req.Auth)
		if err != nil {
			return refuse(err)
		}
	}
	level := req.Difficulty
	if level == "" {
		level = "normal"
	}
	var order []protocol.WorkerModelChoice
	var resultLeftOut []protocol.WorkerLeftOut
	switch policy.Ranker {
	case model.RankCost:
		rotation := protocol.WorkerRotation{}
		persist := req.Persist && !policy.DecideOnly
		if req.Rotation != nil {
			rotation = req.Rotation.Clone()
		} else {
			c.rotationMu.Lock()
			var readErr error
			rotation, readErr = c.store.WorkerRotation()
			c.rotationMu.Unlock()
			if readErr != nil {
				return refuse(readErr)
			}
		}
		pick := &protocol.PickerInput{D: req.D, DifficultyNote: req.DifficultyNote, Table: c.pickerTable(), Prices: c.store.PriceBook()}
		var leftOut []protocol.WorkerLeftOut
		order, leftOut, err = protocol.WorkerPickOrder(candidates, req.Difficulty, req.Scores, req.Minimums, req.Quotas, req.Running, &rotation, pick)
		if err == nil {
			resultLeftOut = leftOut
		}
		if err == nil && persist {
			c.rotationMu.Lock()
			err = c.store.SaveWorkerRotation(rotation)
			c.rotationMu.Unlock()
		}
		if err != nil {
			return refuse(err)
		}
	case model.RankFixed, model.RankSame:
		order = make([]protocol.WorkerModelChoice, len(candidates))
		for i, c := range candidates {
			score, fit, _, _ := protocol.WorkerCandidateFit(c, level, req.Scores, req.Minimums)
			order[i] = protocol.WorkerModelChoice{WorkerModelCandidate: c, Score: score, Fit: fit}
			order[i].Why = protocol.WhyLine(level, order[i])
		}
		if policy.Pace {
			order = paceOrder(order, req.Quotas)
		}
	default:
		return refuse(fmt.Errorf("purpose %q has no ranker", req.Purpose))
	}
	if len(order) == 0 {
		return refuse(fmt.Errorf("no model qualifies for %s; register a profile for %s, or pass model explicitly", level, level))
	}
	// The ranker's note explains the whole pick: the bucket, the cells and the
	// cost terms. Keep it when the gate moves to another candidate.
	rankerNote := order[0].PickNote
	rankerRows := order[0].PickRows
	if policy.ProtectedLast {
		order = c.protectedLastOrder(order, req.Protected)
	}
	if req.Prefer != "" {
		order = preferFirst(order, req.Prefer)
	}
	granted, skips, gateErr := model.Gate(orderCandidates(order), policy.Checks, facts)
	pickRows := protocol.PausedPickRows(markPickSkips(rankerRows, skips), paused)
	skips = append(append([]model.Skip(nil), pausedSkips...), skips...)
	result := ChooseResult{Skips: skips, LeftOut: resultLeftOut, Pick: pickRows, facts: facts, checks: policy.Checks, list: order, level: level, paused: pausedSkips}
	if gateErr != nil {
		result.Note = joinModelNote(skipNotes(skips))
		return result, gateErr
	}
	key := granted.Candidate().Key()
	index := -1
	for i, c := range order {
		if c.Key() == key {
			index = i
			break
		}
	}
	if index < 0 {
		return result, fmt.Errorf("the gate granted a candidate outside the list")
	}
	result.Granted = granted
	result.Choice = order[index]
	if index != 0 {
		result.Choice.PickNote = rankerNote
		result.Choice.Fallback = order[0].Fallback
		result.Choice.Weight, result.Choice.ShareNote = 0, ""
		if result.Choice.Why == "" {
			result.Choice.Why = protocol.WhyLine(level, result.Choice)
		}
	}
	var notes []string
	notes = append(notes, c.protectionNotes(order, result.Choice, level, req.Scores, req.Minimums, req.Protected)...)
	if result.Granted.FloorUnread() {
		notes = append(notes, "no quota reading, floor not applied")
	}
	notes = append(notes, skipNotes(skips)...)
	result.Note = joinModelNote(notes)
	return result, nil
}

// QuotaRead is what the pick read of the quota windows, for its rows: the
// start's one reading and floors, and the gate step that held each candidate
// back. It is built only by a start that records the pick, so a preview or a
// check pays nothing for it. Nil when the pick made no rows.
func (r ChooseResult) QuotaRead(at time.Time) *protocol.PickQuota {
	if len(r.Pick) == 0 {
		return nil
	}
	checks := map[int]string{}
	for _, s := range r.Skips {
		for pos, row := range r.Pick {
			if _, done := checks[pos]; !done && sameRowCandidate(row, s.Candidate) {
				checks[pos] = s.Check
			}
		}
	}
	return protocol.PickQuotaRead(r.facts.Quotas, r.facts.Floors, r.Pick, checks, at.Unix())
}

// markPickSkips copies the rows of a pick and writes the gate's reason on each
// candidate the gate skipped. The rows describe the pick; the skips describe the
// gate that ran after it. The first reason for a candidate is kept.
func markPickSkips(rows []protocol.PickCandidate, skips []model.Skip) []protocol.PickCandidate {
	if len(rows) == 0 {
		return nil
	}
	out := append([]protocol.PickCandidate(nil), rows...)
	for _, s := range skips {
		for i := range out {
			if out[i].SkippedReason == "" && sameRowCandidate(out[i], s.Candidate) {
				out[i].SkippedReason = s.Reason
			}
		}
	}
	return out
}

// sameRowCandidate tells whether a row is the candidate: its harness, provider,
// model and effort.
func sameRowCandidate(r protocol.PickCandidate, c protocol.Candidate) bool {
	return r.Harness == c.Harness && r.Provider == c.Provider && r.Model == c.Model && r.Effort == c.Effort
}

// preferFirst moves one candidate to the front of the order and keeps the
// rest in place. It is how a queued start asks the gate again for the model it
// already chose, instead of taking a fresh rotation step.
func preferFirst(order []protocol.WorkerModelChoice, key string) []protocol.WorkerModelChoice {
	for i, c := range order {
		if c.Key() != key {
			continue
		}
		if i == 0 {
			return order
		}
		out := make([]protocol.WorkerModelChoice, 0, len(order))
		out = append(out, c)
		out = append(out, order[:i]...)
		out = append(out, order[i+1:]...)
		return out
	}
	return order
}

// skipNotes writes one line for each candidate the gate skipped.
func skipNotes(skips []model.Skip) []string {
	out := make([]string, 0, len(skips))
	for _, skip := range skips {
		out = append(out, "skipped "+skip.Candidate.Label()+": "+skip.Reason)
	}
	return out
}

// paceOrder reorders a fixed list by quota pace: a provider behind its pace
// comes first. It is a modifier, so it never removes a candidate.
func paceOrder(order []protocol.WorkerModelChoice, quotas *protocol.Quotas) []protocol.WorkerModelChoice {
	if len(order) < 2 {
		return order
	}
	type paced struct {
		choice protocol.WorkerModelChoice
		room   float64
		note   string
	}
	list := make([]paced, len(order))
	for i, c := range order {
		room, note, _ := protocol.WorkerQuotaPace(quotas, c.Provider, c.Model)
		list[i] = paced{choice: c, room: room, note: note}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].note == "" || list[j].note == "" {
			return false
		}
		return list[i].room > list[j].room
	})
	out := make([]protocol.WorkerModelChoice, len(order))
	for i, p := range list {
		out[i] = p.choice
	}
	return out
}

// orderCandidates is the gate's candidate list from a ranker's order.
func orderCandidates(order []protocol.WorkerModelChoice) []model.Candidate {
	list := make([]model.Candidate, len(order))
	for i := range order {
		list[i] = order[i].WorkerModelCandidate
	}
	return list
}

// protectionNotes is the protected-provider note: a protected candidate that
// was skipped for an ordinary one, or the note that only a protected one was
// left. It is a modifier note, not a check.
func (c *Coordinator) protectionNotes(order []protocol.WorkerModelChoice, choice protocol.WorkerModelChoice, level string, scores []protocol.ModelScore, minimums map[string]float64, setting protocol.ProtectedProviders) []string {
	if len(setting.Providers) == 0 {
		return nil
	}
	if c.isProtected(choice.Harness, choice.Model, setting) {
		reason := setting.Reason
		if reason == "" {
			reason = "your orchestrator's provider"
		}
		return []string{fmt.Sprintf("used %s %s (protected: %s) because no other profile meets %s, or the others are out of quota", choice.Harness, choice.Model, reason, level)}
	}
	var notes []string
	for _, candidate := range order {
		if !c.isProtected(candidate.Harness, candidate.Model, setting) {
			continue
		}
		if _, _, eligible, _ := protocol.WorkerCandidateFit(candidate.WorkerModelCandidate, level, scores, minimums); eligible {
			notes = append(notes, fmt.Sprintf("skipped %s: protected provider (%s), saved for your orchestrator", candidate.Name, protocol.ProfileProvider(candidate.Harness, candidate.Model)))
		}
	}
	return notes
}

// protectedLastOrder moves protected providers after the others without
// changing the order inside either group. It reorders, never removes.
func (c *Coordinator) protectedLastOrder(order []protocol.WorkerModelChoice, setting protocol.ProtectedProviders) []protocol.WorkerModelChoice {
	if len(setting.Providers) == 0 {
		return order
	}
	out := make([]protocol.WorkerModelChoice, 0, len(order))
	for _, candidate := range order {
		if !c.isProtected(candidate.Harness, candidate.Model, setting) {
			out = append(out, candidate)
		}
	}
	for _, candidate := range order {
		if c.isProtected(candidate.Harness, candidate.Model, setting) {
			out = append(out, candidate)
		}
	}
	return out
}

// providerLimit is the latest limit a live session reported for one provider.
type providerLimit struct {
	until  int64
	reason string
}

// ProviderLimits reads the provider limits that live sessions reported, by
// quota provider. A limit in the past is ignored.
func (s *Store) ProviderLimits(now time.Time) (map[string]providerLimit, error) {
	rows, err := s.db.Query(`SELECT harness, model, limited_until, limited_reason FROM sessions
 WHERE limited_until > ? AND archived_at = 0`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]providerLimit{}
	for rows.Next() {
		var harness, modelName, reason string
		var until int64
		if err := rows.Scan(&harness, &modelName, &until, &reason); err != nil {
			return nil, err
		}
		provider := protocol.QuotaProviderForStart(harness, modelName)
		if provider == "" {
			continue
		}
		if current, ok := out[provider]; !ok || until > current.until {
			out[provider] = providerLimit{until: until, reason: reason}
		}
	}
	return out, rows.Err()
}

// chooseFacts is the one snapshot a start decides on. It reads the machine's
// harnesses, the auth of each candidate, and the provider limits that live
// sessions reported.
func (c *Coordinator) chooseFacts(node *protocol.NodeView, candidates []protocol.WorkerModelCandidate, quotas *protocol.Quotas, floors protocol.WorkerFloors, auth map[string]func(model string) bool) (model.Facts, error) {
	now := c.now()
	facts := model.Facts{
		Now:         now,
		Quotas:      quotas,
		Floors:      floors,
		Harnesses:   map[string]model.HarnessFact{},
		AuthBlocked: map[string]bool{},
	}
	if node != nil {
		facts.Hostname = node.Hostname
		for _, h := range node.Harnesses {
			facts.Harnesses[h.Name] = model.HarnessFact{Hostname: node.Hostname, Installed: true, SignedIn: h.SignedIn}
		}
	}
	limits, err := c.store.ProviderLimits(now)
	if err != nil {
		return model.Facts{}, err
	}
	facts.Limits = make(map[string]model.Limit, len(limits))
	for provider, limit := range limits {
		facts.Limits[provider] = model.Limit{Until: limit.until, Reason: limit.reason}
	}
	if auth == nil {
		auth = map[string]func(string) bool{}
	}
	for _, cand := range candidates {
		key := cand.Key()
		if node != nil {
			check, ok := auth[cand.Harness]
			if !ok {
				if c.deps.ModelAuthChecker != nil {
					check, err = c.deps.ModelAuthChecker(node.NodeID, cand.Harness)
					if err != nil {
						return model.Facts{}, err
					}
				}
				auth[cand.Harness] = check
			}
			if check != nil && check(cand.Model) {
				facts.AuthBlocked[key] = true
			}
		}
	}
	return facts, nil
}

// ChooseFacts is chooseFacts for a caller that already read the auth of some
// harnesses, such as a start's candidate build.
func (c *Coordinator) ChooseFacts(node *protocol.NodeView, candidates []protocol.WorkerModelCandidate, quotas *protocol.Quotas, floors protocol.WorkerFloors, auth map[string]func(model string) bool) (model.Facts, error) {
	return c.chooseFacts(node, candidates, quotas, floors, auth)
}

// checkPaused names the skip of a model the owner paused (decision 0188).
const checkPaused = "paused"

// PausedCheck is the gate check name of a model the owner paused.
const PausedCheck = checkPaused

// MarkPickSkips writes the gate's reason on each row of a pick it skipped.
func MarkPickSkips(rows []protocol.PickCandidate, skips []model.Skip) []protocol.PickCandidate {
	return markPickSkips(rows, skips)
}

// SameRowCandidate tells whether a pick row is the candidate.
func SameRowCandidate(r protocol.PickCandidate, c protocol.Candidate) bool {
	return sameRowCandidate(r, c)
}

// JoinModelNote joins note lines with the separator every model note uses.
func JoinModelNote(lines []string) string { return joinModelNote(lines) }

// SkipNotes writes one line for each candidate the gate skipped.
func SkipNotes(skips []model.Skip) []string { return skipNotes(skips) }
