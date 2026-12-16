package workers

import (
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// machineCapability is one machine's Wave 3B settings: the tags it carries and
// whether the owner reserved it for starts that name it or ask for its tags.
type machineCapability struct {
	Tags     []string
	Reserved bool
}

// machineCapabilities reads machines.tags and machines.reserved once for the
// machines the start can use.
func (c *Coordinator) machineCapabilities(cands []protocol.ProjectView) (map[string]machineCapability, error) {
	snap, err := c.store.deps.Settings()
	if err != nil {
		return nil, err
	}
	out := map[string]machineCapability{}
	for _, v := range cands {
		if _, ok := out[v.NodeID]; ok {
			continue
		}
		where := settings.Where{Machine: v.NodeID}
		out[v.NodeID] = machineCapability{
			Tags:     snap.Strings("machines.tags", where),
			Reserved: snap.Bool("machines.reserved", where),
		}
	}
	return out, nil
}

// requiredTags normalizes the capability tags a start asks for: trimmed, lower
// case, with no empty entries.
func requiredTags(list []string) []string {
	var out []string
	for _, tag := range list {
		if tag = strings.ToLower(strings.TrimSpace(tag)); tag != "" {
			out = append(out, tag)
		}
	}
	return out
}

// hasEveryTag reports whether tags carries every tag in required, ignoring
// case and surrounding space.
func hasEveryTag(tags, required []string) bool {
	have := map[string]bool{}
	for _, tag := range tags {
		have[strings.ToLower(strings.TrimSpace(tag))] = true
	}
	for _, tag := range required {
		if !have[tag] {
			return false
		}
	}
	return true
}

// tagsWord names a machine's tags in a refusal.
func tagsWord(tags []string) string {
	var list []string
	for _, tag := range tags {
		if tag = strings.TrimSpace(tag); tag != "" {
			list = append(list, tag)
		}
	}
	switch len(list) {
	case 0:
		return "none"
	case 1:
		return list[0]
	}
	return strings.Join(list, ", ")
}

// filterMachineCapabilities enforces machines.reserved and machines.tags on
// the machines that hold the project. A reserved machine runs only a start that
// names it or requires one of its tags. A start that requires tags keeps only
// the machines that carry all of them. When nothing is left, the refusal names
// the tags or the reservation that removed every machine.
func (c *Coordinator) filterMachineCapabilities(project string, cands []protocol.ProjectView, p protocol.WorkerStartFrame) ([]protocol.ProjectView, error) {
	caps, err := c.machineCapabilities(cands)
	if err != nil {
		return nil, err
	}
	requires := requiredTags(p.Requires)
	var keep []protocol.ProjectView
	var tagNotes, reservedNotes []string
	noted := map[string]bool{}
	for _, v := range cands {
		cap := caps[v.NodeID]
		first := !noted[v.NodeID]
		noted[v.NodeID] = true
		if len(requires) > 0 && !hasEveryTag(cap.Tags, requires) {
			if first {
				tagNotes = append(tagNotes, v.Hostname+" has "+tagsWord(cap.Tags))
			}
			continue
		}
		if cap.Reserved && p.Machine == "" && len(requires) == 0 {
			if first {
				reservedNotes = append(reservedNotes, v.Hostname)
			}
			continue
		}
		keep = append(keep, v)
	}
	if len(keep) > 0 {
		return keep, nil
	}
	if len(requires) > 0 {
		return nil, reject("no machine that holds project %q has every required tag (%s): %s",
			project, strings.Join(requires, ", "), strings.Join(tagNotes, "; "))
	}
	if len(reservedNotes) > 0 {
		return nil, reject("every machine that holds project %q is reserved (%s): name one as machine, or clear machines.reserved",
			project, strings.Join(reservedNotes, ", "))
	}
	return cands, nil
}
