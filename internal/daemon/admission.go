package daemon

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
	"github.com/niparis/agent-net/internal/usage"
)

// Admission by machine load (decision 0018). A new worker starts only when
// the machine has room for it. The room comes from the CPU in use, the
// 1-minute load average and the memory available, all from the sampler the TUI
// already uses; the cost of a worker is learned from the workers that ended
// before it.

// MachineLoad is what admission needs to know about the machine. Known is
// false when the daemon cannot measure (no sampler): then only the hard cap
// applies.
type MachineLoad struct {
	Known bool
	Cores int
	// CPU1 is the whole-machine CPU busy percent (0-100) over the last minute:
	// the CPU in use now, averaged over 12 samples so one blip does not decide.
	// Admission holds it to cpu_target. CPU5 is the same over 5 minutes; the
	// test-run core budget reads it.
	CPU1, CPU5 float64
	// Load1 is the kernel's 1-minute load average: the processes that run or
	// wait for a core. It sees work that the CPU percent misses (a build's short
	// processes on a Mac), so admission holds it to cpu_target of the cores too.
	// The 5-minute load average is not read: it stays high for 10 to 15 minutes
	// after a spike. Zero when the platform gives none.
	Load1 float64
	// Avail5 is the memory available for a new process, averaged over 5
	// minutes, in bytes. Total is the machine's RAM.
	Avail5 float64
	Total  uint64
	// Samples is how many CPU samples the 5-minute figure covers.
	Samples int
}

// minLoadSamples is how many CPU samples (5 seconds each) the daemon needs
// before it trusts its averages.
const minLoadSamples = 2

// workerGapHoldMinAge is how long a worker must have run for its start to hold
// the start gap. A start that failed, or a worker that ended sooner, did not
// add load the averages could see, so the next start need not wait.
const workerGapHoldMinAge = 30 * time.Second

// pendingLoadWindow is how far back admission counts the expected cost of the
// workers that already started. The 5-minute memory average takes that long to
// show a worker, so until then its RAM is added to the projected load by hand.
// The CPU in use shows a worker within a minute; its CPU is counted for the same
// window anyway, which errs toward fewer starts. That lets starts go through
// together when there is room, instead of waiting for the averages to catch up.
const pendingLoadWindow = 5 * time.Minute

// pendingWindowMinutes is pendingLoadWindow in whole minutes, for the reasons
// the owner reads.
const pendingWindowMinutes = int(pendingLoadWindow / time.Minute)

// loadFromSampler reads the averages of a sampler. The sampler reports memory
// in use: on Linux that is MemTotal minus MemAvailable. On macOS it is app +
// wired + compressed memory (the way Activity Monitor counts it), so the file
// cache counts as available. Available memory here is total minus that.
func loadFromSampler(s *usage.Sampler) MachineLoad {
	if s == nil {
		return MachineLoad{}
	}
	a5 := s.Averages(5 * time.Minute)
	if a5.MemSamples == 0 || a5.MemTotal == 0 {
		return MachineLoad{Known: true}
	}
	a1 := s.Averages(time.Minute)
	l := MachineLoad{Known: true, Cores: a5.Cores, CPU5: a5.CPU, CPU1: a1.CPU, Load1: a5.Load1, Total: a5.MemTotal, Samples: a5.Samples}
	if a1.Samples == 0 {
		l.CPU1 = a5.CPU
	}
	if a5.MemUsed < float64(a5.MemTotal) {
		l.Avail5 = float64(a5.MemTotal) - a5.MemUsed
	}
	return l
}

// WorkerCost is the expected cost of one more worker.
type WorkerCost struct {
	RAM   uint64  // bytes
	Cores float64 // CPU cores, 1 = one full core
	// Learned is true when the figures come from ended workers.
	Learned bool
}

// defaultWorkerCost is the cost of a worker with no history.
func defaultWorkerCost() WorkerCost {
	return defaultWorkerCostWith(settings.Snapshot{})
}

func defaultWorkerCostWith(snap settings.Snapshot) WorkerCost {
	return WorkerCost{RAM: uint64(snap.Int("workers.cost_default_ram", settings.Where{})), Cores: snap.Float("workers.cost_default_cores", settings.Where{})}
}

// memReserve is the memory that stays free: the setting, or the larger of
// 1.5 GB and 10 percent of RAM.
func memReserve(set WorkerSettings, total uint64) float64 {
	if set.MemReserve > 0 {
		return float64(set.MemReserve)
	}
	return max(float64(protocol.DefaultMemReserveBytes), protocol.DefaultMemReserveShare*float64(total))
}

// Decision is the answer of admission.
type Decision struct {
	OK bool
	// Room is protocol.RoomOK, or the first rule that said no.
	Room string
	// Reason is a sentence for the rule that said no.
	Reason string
	// Headroom ranks machines: the smaller of the free memory share and the
	// free CPU share, -1 when unknown.
	Headroom float64
}

// admit applies the rules in order: the hard cap, memory, CPU, and the gap
// since the last start. The first rule that says no gives the reason.
//
// pending holds the expected cost of the workers that started in the last
// pendingLoadWindow. Their RAM is subtracted from the free memory and their
// CPU is added to the machine's averages: the averages lag, so without them a
// burst of starts would all see the same room and overfill the machine.
func admit(set WorkerSettings, load MachineLoad, cost WorkerCost, pending []WorkerCost, running int, lastStart, now time.Time) Decision {
	return admitWithHot(set, load, cost, pending, running, lastStart, now, protocol.WorkerCPUHot)
}
func admitWithHot(set WorkerSettings, load MachineLoad, cost WorkerCost, pending []WorkerCost, running int, lastStart, now time.Time, hot float64) Decision {
	d := Decision{OK: true, Room: protocol.RoomOK, Headroom: -1}
	var pendingRAM uint64
	var pendingCores float64
	for _, c := range pending {
		pendingRAM += c.RAM
		pendingCores += c.Cores
	}
	// The CPU in use is the 1-minute average plus the expected CPU of the
	// workers that just started. The load is the kernel's 1-minute load average
	// plus the expected cores of the same workers. The 5-minute load is not read:
	// a spike keeps it high for minutes after the work has ended.
	var share float64
	if load.Cores > 0 {
		// A worker's cost is in cores; the machine's figures are percent.
		share = pendingCores / float64(load.Cores) * 100
	}
	cpuNow := load.CPU1 + share
	loadNow := load.Load1 + pendingCores
	// The load allowed is cpu_target of the cores, in load units: 6 on 8 cores at 75.
	allowedLoad := set.CPUTarget / 100 * float64(load.Cores)
	if load.Known && load.Total > 0 {
		reserve := memReserve(set, load.Total)
		memFree := load.Avail5 - float64(cost.RAM) - float64(pendingRAM) - reserve
		// The busier of the CPU in use and the load sets the free CPU. Capped at
		// 100 so headroom stays above -1, which means unknown.
		busiest := cpuNow
		if load.Cores > 0 {
			busiest = max(busiest, loadNow/float64(load.Cores)*100)
		}
		cpuFree := set.CPUTarget - min(busiest, 100)
		d.Headroom = min(memFree/float64(load.Total), cpuFree/100)
	}
	no := func(room, format string, a ...any) Decision {
		d.OK, d.Room, d.Reason = false, room, fmt.Sprintf(format, a...)
		return d
	}
	if running >= set.Max {
		d.Headroom = min(d.Headroom, 0)
		return no(protocol.RoomCap, "this machine runs %d workers, which is its cap", running)
	}
	if !load.Known {
		return d // no way to measure: the cap is the only rule
	}
	if load.Samples < minLoadSamples || load.Total == 0 {
		return no(protocol.RoomMeasuring, "the machine load is still being measured")
	}
	reserve := memReserve(set, load.Total)
	if load.Avail5-float64(cost.RAM)-float64(pendingRAM)-reserve <= 0 {
		why := fmt.Sprintf("memory 5-min average available %s, a worker needs about %s and %s stay free",
			fmtBytes(load.Avail5), fmtBytes(float64(cost.RAM)), fmtBytes(reserve))
		if pendingRAM > 0 {
			why += fmt.Sprintf(" (RAM of workers that started in the last %d minutes: %s)", pendingWindowMinutes, fmtBytes(float64(pendingRAM)))
		}
		return no(protocol.RoomMem, "%s", why)
	}
	if cpuNow >= set.CPUTarget {
		why := fmt.Sprintf("CPU %.0f%% in use on %d cores (target %.0f%%)", cpuNow, load.Cores, set.CPUTarget)
		if pendingCores > 0 {
			why = fmt.Sprintf("CPU %.0f%% in use on %d cores (target %.0f%%, with %.0f%% from workers that started in the last %d minutes)",
				cpuNow, load.Cores, set.CPUTarget, share, pendingWindowMinutes)
		}
		return no(protocol.RoomCPU, "%s", why)
	}
	if load.Cores > 0 && loadNow >= allowedLoad {
		why := fmt.Sprintf("load %.1f in the last minute on %d cores (target %.0f%% allows %.1f)",
			load.Load1, load.Cores, set.CPUTarget, allowedLoad)
		if pendingCores > 0 {
			why = fmt.Sprintf("load %.1f in the last minute, plus %.1f cores from workers that started in the last %d minutes, on %d cores (target %.0f%% allows %.1f)",
				load.Load1, pendingCores, pendingWindowMinutes, load.Cores, set.CPUTarget, allowedLoad)
		}
		return no(protocol.RoomCPU, "%s", why)
	}
	if cpuNow >= hot {
		return no(protocol.RoomCPU, "CPU 1-min average %.0f%% (limit %.0f%%)", cpuNow, hot)
	}
	if gap := set.StartGap; gap > 0 && !lastStart.IsZero() && now.Sub(lastStart) < gap {
		return no(protocol.RoomGap, "a worker started %s ago; the next may start after %s so the averages can show it",
			now.Sub(lastStart).Round(time.Second), gap)
	}
	return d
}

// fmtBytes writes a byte count in MB or GB.
func fmtBytes(b float64) string {
	if b >= 1<<30 {
		return fmt.Sprintf("%.1f GB", b/(1<<30))
	}
	return fmt.Sprintf("%.0f MB", b/(1<<20))
}

// median is the middle of the values (the mean of the two middle ones when
// the count is even).
func median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	v := append([]float64(nil), vals...)
	sort.Float64s(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

// load returns the machine load: the configured probe, or the sampler.
func (d *Daemon) load() MachineLoad {
	if d.cfg.LoadProbe != nil {
		return d.cfg.LoadProbe()
	}
	return loadFromSampler(d.cfg.UsageSampler)
}

// lastWorkerStart is when a worker started last on this machine: the newest
// start of a worker that runs, or the last reserved start.
func (d *Daemon) lastWorkerStart() time.Time {
	last := d.lastStart
	d.wmu.Lock()
	defer d.wmu.Unlock()
	for _, w := range d.workers {
		if w.startedAt.After(last) {
			last = w.startedAt
		}
	}
	return last
}

// clearStartReservation drops the start time an admission just set, because
// the start failed before a worker ran. A worker that started since (under a
// disabled gap) keeps its own start time.
func (d *Daemon) clearStartReservation() {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	d.wmu.Lock()
	later := false
	for _, w := range d.workers {
		if !w.startedAt.Before(d.lastStart) {
			later = true
			break
		}
	}
	d.wmu.Unlock()
	if !later {
		d.lastStart = time.Time{}
	}
}

// clearGapAfterShortWorker drops the start time of a worker that ended too soon
// to hold the gap. A start that came after it (which the gap keeps at least a
// minute away) is left alone.
func (d *Daemon) clearGapAfterShortWorker(w *worker) {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	if !d.lastStart.IsZero() && w.startedAt.Sub(d.lastStart) < 5*time.Second && w.startedAt.Sub(d.lastStart) > -5*time.Second {
		d.lastStart = time.Time{}
	}
}

// admission decides whether a worker of this harness and model may start
// now. The caller holds d.qmu.
func (d *Daemon) admission(harness, model string) Decision {
	snap := d.SettingsSnapshot()
	return d.admissionWith(snap, d.expectedCostWithSnapshot(harness, model, d.load().Total, snap))
}

// admissionForTest decides whether a test suite may start now. It costs one
// core and the default worker RAM, so the same memory reserve and CPU target
// hold for it as for a worker. The caller holds d.qmu.
func (d *Daemon) admissionForTest() Decision {
	snap := d.SettingsSnapshot()
	cost := d.testAdmissionCost(snap)
	return d.admissionWith(snap, cost)
}

// admissionForTestNoGap is admissionForTest without the start gap, for an
// in-process suite that follows a run rather than starting one. Its slot
// still counts as load.
func (d *Daemon) admissionForTestNoGap() Decision {
	snap := d.SettingsSnapshot()
	cost := d.testAdmissionCost(snap)
	return d.admissionWithLastStart(snap, cost, time.Time{})
}

// admissionWith applies admission to a cost. A running test suite is load
// like a worker: it adds one to the running count and its granted cores to the
// pending cost, because the averages cannot show it yet.
func (d *Daemon) admissionWith(snap settings.Snapshot, cost WorkerCost) Decision {
	return d.admissionWithLastStart(snap, cost, d.lastWorkerStart())
}

func (d *Daemon) admissionWithLastStart(snap settings.Snapshot, cost WorkerCost, lastStart time.Time) Decision {
	now := time.Now()
	load := d.load()
	d.wmu.Lock()
	running := len(d.workers)
	type pendingWorker struct{ harness, model string }
	var recent []pendingWorker
	for _, w := range d.workers {
		if age := now.Sub(w.startedAt); age >= 0 && age < pendingLoadWindow {
			recent = append(recent, pendingWorker{w.harness, w.model})
		}
	}
	d.wmu.Unlock()
	pending := make([]WorkerCost, 0, len(recent)+1)
	for _, r := range recent {
		pending = append(pending, d.expectedCostWithSnapshot(r.harness, r.model, load.Total, snap))
	}
	if suite := d.runningTestSlot(); suite != nil {
		running++
		// Like a worker, its cost is pending only until the averages can show
		// it.
		if age := now.Sub(suite.startedAt); age >= 0 && age < pendingLoadWindow {
			pending = append(pending, suite.cost)
		}
	}
	set := d.workerSettingsWith(snap, "")
	if d.cfg.Workers.MemReserve == 0 {
		e, err := snap.Resolve("workers.memory_reserve", settings.Where{Host: settings.Host{RAMBytes: int64(load.Total)}})
		if err == nil {
			_ = json.Unmarshal(e.Value, &set.MemReserve)
		}
	}
	return admitWithHot(set, load, cost, pending, running, lastStart, now,
		snap.Float("workers.cpu_hot", settings.Where{}))
}

// workerLoad is the worker count and room of this machine, for the report to
// the gateway and for the owner's views.
func (d *Daemon) workerLoad() *protocol.WorkerLoad {
	d.qmu.Lock()
	dec := d.admission("", "")
	d.qmu.Unlock()
	d.wmu.Lock()
	running := len(d.workers)
	d.wmu.Unlock()
	return &protocol.WorkerLoad{Running: running, Room: dec.Room, Headroom: dec.Headroom, Reason: dec.Reason}
}

// admitStart reserves a start when the machine has room, else says why not.
// The gateway keeps the wait. A stop that has begun takes nothing: the next
// daemon could not look after a launch of this one.
func (d *Daemon) admitStart(harness, model, base string) (reason string, ok bool) {
	if d.stopping() {
		return "the daemon is stopping", false
	}
	d.qmu.Lock()
	defer d.qmu.Unlock()
	dec := d.admission(harness, model)
	if dec.OK {
		d.lastStart = time.Now()
		d.reserveWorkerBaseLocked(base)
	}
	return dec.Reason, dec.OK
}

// reserveWorkerBaseLocked keeps a branch used by an admitted start until its
// worktree checkout has finished. The caller holds qmu.
func (d *Daemon) reserveWorkerBaseLocked(base string) {
	if base == "" {
		return
	}
	if d.startingBases == nil {
		d.startingBases = make(map[string]int)
	}
	d.startingBases[base]++
}

func (d *Daemon) reserveWorkerBase(base string) {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	d.reserveWorkerBaseLocked(base)
}

func (d *Daemon) releaseWorkerBase(base string) {
	if base == "" {
		return
	}
	d.qmu.Lock()
	defer d.qmu.Unlock()
	if d.startingBases[base] <= 1 {
		delete(d.startingBases, base)
	} else {
		d.startingBases[base]--
	}
}
