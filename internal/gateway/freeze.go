package gateway

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	freezeDefaultAfter    = 10 * time.Second
	freezeDefaultCooldown = 10 * time.Minute
	freezeDefaultPoll     = time.Second
	freezeMaxFiles        = 5
)

type activeWork struct {
	name    string
	start   time.Time
	trigger bool
}

type freezeSnapshot struct {
	oldestName string
	oldestAge  time.Duration
	waiting    int
	writerHeld bool
	writerPCs  []uintptr
	writerAge  time.Duration
	self       freezeSelfDelta
}

type freezePressureTotal struct {
	hasSome  bool
	someUsec uint64
	hasFull  bool
	fullUsec uint64
}

type freezeSelfStats struct {
	hasMajflt    bool
	majflt       uint64
	hasSwap      bool
	swapBytes    uint64
	hasReadBytes bool
	readBytes    uint64
	io           freezePressureTotal
	mem          freezePressureTotal
	cpu          freezePressureTotal
}

type freezePressureDelta struct {
	hasSome bool
	someMS  int64
	hasFull bool
	fullMS  int64
}

type freezeSelfDelta struct {
	ok             bool
	sampleMS       int64
	hasMajflt      bool
	majfltDelta    uint64
	hasSwap        bool
	swapBytes      uint64
	hasSwapDelta   bool
	swapDelta      int64
	hasReadBytes   bool
	readBytesDelta uint64
	io             freezePressureDelta
	mem            freezePressureDelta
	cpu            freezePressureDelta
}

func subClamped(cur, prev uint64) uint64 {
	if cur < prev {
		return 0
	}
	return cur - prev
}

func computePressureDelta(prev, cur freezePressureTotal) freezePressureDelta {
	var d freezePressureDelta
	if prev.hasSome && cur.hasSome {
		d.hasSome = true
		d.someMS = int64(subClamped(cur.someUsec, prev.someUsec) / 1000)
	}
	if prev.hasFull && cur.hasFull {
		d.hasFull = true
		d.fullMS = int64(subClamped(cur.fullUsec, prev.fullUsec) / 1000)
	}
	return d
}

func computeFreezeSelfDelta(prev, cur freezeSelfStats, elapsed time.Duration) freezeSelfDelta {
	ms := elapsed.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	d := freezeSelfDelta{
		ok:       true,
		sampleMS: ms,
		io:       computePressureDelta(prev.io, cur.io),
		mem:      computePressureDelta(prev.mem, cur.mem),
		cpu:      computePressureDelta(prev.cpu, cur.cpu),
	}
	if prev.hasMajflt && cur.hasMajflt {
		d.hasMajflt = true
		d.majfltDelta = subClamped(cur.majflt, prev.majflt)
	}
	if prev.hasReadBytes && cur.hasReadBytes {
		d.hasReadBytes = true
		d.readBytesDelta = subClamped(cur.readBytes, prev.readBytes)
	}
	if cur.hasSwap {
		d.hasSwap = true
		d.swapBytes = cur.swapBytes
		if prev.hasSwap {
			d.hasSwapDelta = true
			d.swapDelta = int64(cur.swapBytes) - int64(prev.swapBytes)
		}
	}
	return d
}

func (d freezeSelfDelta) kv() []any {
	var kv []any
	if d.ok {
		kv = append(kv, "sample_ms", d.sampleMS)
	}
	if d.hasMajflt {
		kv = append(kv, "majflt", d.majfltDelta)
	}
	if d.hasSwap {
		kv = append(kv, "swap_bytes", d.swapBytes)
		if d.hasSwapDelta {
			kv = append(kv, "swap_delta", d.swapDelta)
		}
	}
	if d.hasReadBytes {
		kv = append(kv, "read_bytes", d.readBytesDelta)
	}
	if d.io.hasSome {
		kv = append(kv, "cg_io_some_ms", d.io.someMS)
	}
	if d.io.hasFull {
		kv = append(kv, "cg_io_full_ms", d.io.fullMS)
	}
	if d.mem.hasSome {
		kv = append(kv, "cg_mem_some_ms", d.mem.someMS)
	}
	if d.mem.hasFull {
		kv = append(kv, "cg_mem_full_ms", d.mem.fullMS)
	}
	if d.cpu.hasSome {
		kv = append(kv, "cg_cpu_some_ms", d.cpu.someMS)
	}
	if d.cpu.hasFull {
		kv = append(kv, "cg_cpu_full_ms", d.cpu.fullMS)
	}
	return kv
}

type freezeTracker struct {
	after        time.Duration
	cooldown     time.Duration
	poll         time.Duration
	writeProfile func(path string, data []byte) error

	mu       sync.Mutex
	nextID   uint64
	active   map[uint64]activeWork
	wDepth   int
	wPCs     [32]uintptr
	wPCsLen  int
	wSince   time.Time
	inFreeze bool
	lastDump time.Time
}

func newFreezeTracker(opts Options) *freezeTracker {
	after := opts.FreezeAfter
	if after <= 0 {
		after = freezeDefaultAfter
	}
	cooldown := opts.FreezeCooldown
	if cooldown <= 0 {
		cooldown = freezeDefaultCooldown
	}
	poll := opts.FreezePollInterval
	if poll <= 0 {
		poll = freezeDefaultPoll
	}
	return &freezeTracker{
		after:    after,
		cooldown: cooldown,
		poll:     poll,
		active:   make(map[uint64]activeWork),
	}
}

func (f *freezeTracker) begin(name string, trigger bool) func() {
	now := time.Now()
	f.mu.Lock()
	f.nextID++
	id := f.nextID
	f.active[id] = activeWork{name: name, start: now, trigger: trigger}
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		delete(f.active, id)
		f.mu.Unlock()
	}
}

func (f *freezeTracker) acquireWriter() {
	now := time.Now()
	f.mu.Lock()
	if f.wDepth == 0 {
		f.wSince = now
		f.wPCsLen = runtime.Callers(2, f.wPCs[:])
	}
	f.wDepth++
	f.mu.Unlock()
}

func resolveWriterName(pcs []uintptr) string {
	if len(pcs) == 0 {
		return "unknown"
	}
	frames := runtime.CallersFrames(pcs)
	var writerFn, callerFn string
	for {
		f, more := frames.Next()
		if f.Function != "" {
			if writerFn == "" {
				if isGatewayWriterFrame(f.Function) {
					writerFn = shortFuncName(f.Function)
				}
			} else if isGatewayFrame(f.Function) {
				callerFn = shortFuncName(f.Function)
				break
			} else {
				break
			}
		}
		if !more {
			break
		}
	}
	if writerFn == "" {
		return "unknown"
	}
	if callerFn != "" {
		return writerFn + "<-" + callerFn
	}
	return writerFn
}

func isGatewayFrame(fn string) bool {
	return strings.Contains(fn, "/internal/gateway.")
}

func isGatewayWriterFrame(fn string) bool {
	return isGatewayFrame(fn) &&
		!strings.Contains(fn, "(*freezeTracker).")
}

func shortFuncName(fn string) string {
	if i := strings.Index(fn, "/internal/gateway."); i >= 0 {
		return fn[i+len("/internal/"):]
	}
	if i := strings.LastIndexByte(fn, '/'); i >= 0 {
		return fn[i+1:]
	}
	return fn
}

func (f *freezeTracker) releaseWriter() {
	f.mu.Lock()
	if f.wDepth > 0 {
		f.wDepth--
	}
	if f.wDepth == 0 {
		f.wPCsLen = 0
		f.wSince = time.Time{}
	}
	f.mu.Unlock()
}

type freezeStatsState struct {
	base   freezeSelfStats
	baseOK bool
	baseAt time.Time
	prev   freezeSelfStats
	prevOK bool
	prevAt time.Time
}

func (s *freezeStatsState) init(cur freezeSelfStats, ok bool, now time.Time) {
	s.base, s.baseOK, s.baseAt = cur, ok, now
	s.prev, s.prevOK, s.prevAt = cur, ok, now
}

// step updates the stats baseline or computes the delta for a freeze dump.
// It keeps the baseline from before the oldest triggering call began: when no
// triggering call is older than poll it advances base to the previous tick's
// sample, and keeps base pinned while a triggering call stays active.
func (s *freezeStatsState) step(cur freezeSelfStats, curOK bool, now time.Time, dump bool, oldestTriggerStart time.Time, poll time.Duration) freezeSelfDelta {
	if dump {
		var d freezeSelfDelta
		if s.baseOK && curOK {
			d = computeFreezeSelfDelta(s.base, cur, now.Sub(s.baseAt))
		} else if curOK {
			d = freezeSelfDelta{
				hasSwap:   cur.hasSwap,
				swapBytes: cur.swapBytes,
			}
		}
		s.init(cur, curOK, now)
		return d
	}
	if oldestTriggerStart.IsZero() {
		s.base, s.baseOK, s.baseAt = s.prev, s.prevOK, s.prevAt
		s.prev, s.prevOK, s.prevAt = cur, curOK, now
		return freezeSelfDelta{}
	}
	if now.Sub(oldestTriggerStart) <= poll {
		if !s.prevAt.After(oldestTriggerStart) {
			s.base, s.baseOK, s.baseAt = s.prev, s.prevOK, s.prevAt
		}
		if s.baseAt.Before(oldestTriggerStart) && !s.prevAt.Before(oldestTriggerStart) {
			return freezeSelfDelta{}
		}
		s.prev, s.prevOK, s.prevAt = cur, curOK, now
	}
	return freezeSelfDelta{}
}

// check inspects active calls and returns a snapshot if a new freeze dump
// should be written now. Only triggering work (answered frames and loops) can
// start a dump or use the cooldown.
func (f *freezeTracker) check(now time.Time) (freezeSnapshot, bool) {
	snap, dump, _ := f.checkWithTrigger(now)
	return snap, dump
}

func (f *freezeTracker) checkWithTrigger(now time.Time) (freezeSnapshot, bool, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var oldestName string
	var oldestStart time.Time
	var oldestTriggerStart time.Time
	for _, w := range f.active {
		if oldestStart.IsZero() || w.start.Before(oldestStart) {
			oldestStart = w.start
			oldestName = w.name
		}
		if w.trigger && (oldestTriggerStart.IsZero() || w.start.Before(oldestTriggerStart)) {
			oldestTriggerStart = w.start
		}
	}
	if oldestTriggerStart.IsZero() || now.Sub(oldestTriggerStart) <= f.after {
		f.inFreeze = false
		return freezeSnapshot{}, false, oldestTriggerStart
	}
	if f.inFreeze {
		return freezeSnapshot{}, false, oldestTriggerStart
	}
	if !f.lastDump.IsZero() && now.Sub(f.lastDump) < f.cooldown {
		return freezeSnapshot{}, false, oldestTriggerStart
	}
	f.inFreeze = true
	f.lastDump = now

	var writerHeld bool
	var writerPCs []uintptr
	var writerAge time.Duration
	if f.wDepth > 0 && !f.wSince.IsZero() {
		writerHeld = true
		writerAge = now.Sub(f.wSince)
		if f.wPCsLen > 0 {
			writerPCs = make([]uintptr, f.wPCsLen)
			copy(writerPCs, f.wPCs[:f.wPCsLen])
		}
	}
	return freezeSnapshot{
		oldestName: oldestName,
		oldestAge:  now.Sub(oldestStart),
		waiting:    len(f.active),
		writerHeld: writerHeld,
		writerPCs:  writerPCs,
		writerAge:  writerAge,
	}, true, oldestTriggerStart
}

func (g *Gateway) startRequest(method, _ string) func() {
	if g.freeze == nil {
		return func() {}
	}
	return g.freeze.begin(method, true)
}

func (g *Gateway) startWait(method, _ string) func() {
	if g.freeze == nil {
		return func() {}
	}
	return g.freeze.begin(method, false)
}

// startLoop times one pass of a background loop. A loop made of several steps
// passes them in, and its slow line names the slowest.
func (g *Gateway) startLoop(name string, steps ...*slowSteps) func() {
	start := time.Now()
	if g.freeze == nil {
		return func() { g.slowLoop(name, start, steps...) }
	}
	end := g.freeze.begin(name, true)
	return func() {
		end()
		g.slowLoop(name, start, steps...)
	}
}

func (g *Gateway) startFreezeMonitor() {
	if g.freeze == nil || g.freezeStop == nil {
		return
	}
	g.freezeWG.Add(1)
	go func() {
		defer g.freezeWG.Done()
		var stats freezeStatsState
		initCur, initOK := freezeSelfStatsSnapshot()
		stats.init(initCur, initOK, time.Now())
		t := time.NewTicker(g.freeze.poll)
		defer t.Stop()
		for {
			select {
			case <-g.freezeStop:
				return
			case <-t.C:
				now := time.Now()
				snap, dump, triggerStart := g.freeze.checkWithTrigger(now)
				if !dump && !triggerStart.IsZero() && now.Sub(triggerStart) > g.freeze.poll {
					continue
				}
				cur, curOK := freezeSelfStatsSnapshot()
				delta := stats.step(cur, curOK, now, dump, triggerStart, g.freeze.poll)
				if dump {
					snap.self = delta
					g.writeFreezeDump(snap)
				}
			}
		}
	}()
}

func (g *Gateway) stopFreezeMonitor() {
	if g.freezeStop != nil {
		g.freezeStopOnce.Do(func() { close(g.freezeStop) })
	}
	g.freezeWG.Wait()
}

func (g *Gateway) writeFreezeDump(snap freezeSnapshot) {
	var buf bytes.Buffer
	if p := pprof.Lookup("goroutine"); p != nil {
		_ = p.WriteTo(&buf, 2)
	}
	var walBytes int64
	if g.store != nil {
		walBytes = walSizeBytes(g.store.path)
	}
	ioPressure, memPressure := freezeSystemStats()
	profPath := ""
	if g.opts.DataDir != "" {
		dir := filepath.Join(g.opts.DataDir, "freeze-profiles")
		name := fmt.Sprintf("freeze-%s.txt", g.store.now().UTC().Format("20060102-150405.000"))
		profPath = filepath.Join(dir, name)
	}
	writer := "none"
	if snap.writerHeld {
		writer = resolveWriterName(snap.writerPCs)
	}
	kv := []any{
		"oldest", snap.oldestName,
		"oldest_ms", snap.oldestAge.Milliseconds(),
		"waiting", snap.waiting,
		"writer", writer,
		"writer_ms", snap.writerAge.Milliseconds(),
		"wal_bytes", walBytes,
		"io_pressure", ioPressure,
		"mem", memPressure,
	}
	kv = append(kv, snap.self.kv()...)
	kv = append(kv, "profile", profPath)
	g.logLine("freeze", kv...)
	if profPath != "" {
		writeFn := writeFreezeProfileFile
		if g.freeze != nil && g.freeze.writeProfile != nil {
			writeFn = g.freeze.writeProfile
		}
		_ = writeFn(profPath, buf.Bytes())
	}
}

func writeFreezeProfileFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	_ = pruneFreezeProfiles(dir, freezeMaxFiles)
	return nil
}

func walSizeBytes(dbPath string) int64 {
	if dbPath == "" {
		return 0
	}
	info, err := os.Stat(dbPath + "-wal")
	if err != nil {
		return 0
	}
	return info.Size()
}

func pruneFreezeProfiles(dir string, keep int) error {
	files, err := filepath.Glob(filepath.Join(dir, "freeze-*.txt"))
	if err != nil {
		return err
	}
	if len(files) <= keep {
		return nil
	}
	sort.Strings(files)
	for _, f := range files[:len(files)-keep] {
		_ = os.Remove(f)
	}
	return nil
}
