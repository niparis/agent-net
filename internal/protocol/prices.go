package protocol

// PricesView is the read-only "prices" view of agent_machines_find: what a
// start or a merge costs right now. It holds objective readings only: machine
// room and slot, provider quota and burn, merge queue waits, and the files that
// open changes touch. It decides nothing and changes nothing.
type PricesView struct {
	// GeneratedAt is Unix seconds when the gateway built the view.
	GeneratedAt int64             `json:"generated_at"`
	Machines    []MachinePrice    `json:"machines"`
	Providers   []ProviderPrice   `json:"providers"`
	MergeQueue  []MergeQueuePrice `json:"merge_queue"`
	// ActiveFiles lists the files that open changes touch, the ones with the
	// most changes first, and stops at MaxPricesFiles rows. ActiveFilesTotal
	// counts every such file.
	ActiveFiles      []ActiveFilesPrice `json:"active_files"`
	ActiveFilesTotal int                `json:"active_files_total"`
}

// MaxPricesFiles is the most file rows the prices view returns.
const MaxPricesFiles = 200

// MachinePrice is one machine's live capacity, test slot and tags.
type MachinePrice struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Online   bool     `json:"online"`
	Tags     []string `json:"tags"`
	Reserved bool     `json:"reserved"`
	// Live is true when the machine's usage report is fresh. The fields below
	// are the newest reading when it is false.
	Live bool `json:"live"`
	// Running, Room, Headroom and Reason are the machine's WorkerLoad. Room is
	// empty and Headroom is -1 when the machine reported no load.
	Running  int     `json:"running"`
	Room     string  `json:"room,omitempty"`
	Headroom float64 `json:"headroom"`
	Reason   string  `json:"reason,omitempty"`
	// SlotHeld says a suite holds the test slot, SlotClass is its class, and
	// SlotQueued counts the suites that wait. SlotDraining says a gate suite
	// holds or waits for the slot, so no new worker starts.
	SlotHeld     bool   `json:"slot_held"`
	SlotClass    string `json:"slot_class,omitempty"`
	SlotQueued   int    `json:"slot_queued"`
	SlotDraining bool   `json:"slot_draining"`
}

// ProviderWindowPrice is one quota window of a provider.
type ProviderWindowPrice struct {
	ID          string  `json:"id"`
	Label       string  `json:"label,omitempty"`
	PercentUsed float64 `json:"percent_used"`
	// Headroom is 100 minus PercentUsed, never below 0.
	Headroom  float64 `json:"headroom"`
	ResetsAt  int64   `json:"resets_at,omitempty"`
	Pace      string  `json:"pace,omitempty"`
	Exhausted bool    `json:"exhausted"`
}

// ProviderPrice is one provider's quota and what its running workers burn.
type ProviderPrice struct {
	Provider string                `json:"provider"`
	Plan     string                `json:"plan,omitempty"`
	Stale    bool                  `json:"stale,omitempty"`
	Error    string                `json:"error,omitempty"`
	Windows  []ProviderWindowPrice `json:"windows"`
	// Running counts the workers on this provider now.
	Running int `json:"running"`
	// BurnHold is the reason one more worker would run the quota out before
	// its reset, or empty when it would not.
	BurnHold string `json:"burn_hold,omitempty"`
}

// MergeQueuePrice is one project's merge queue: the steps of open changes that
// the merger owns. Waits are seconds since each step became ready.
type MergeQueuePrice struct {
	Project string `json:"project"`
	// Depth counts the steps nobody has claimed. Claimed counts the ones a
	// merger works on.
	Depth   int `json:"depth"`
	Claimed int `json:"claimed"`
	// OldestWaitS, P50WaitS and P90WaitS describe the waiting steps.
	OldestWaitS int64 `json:"oldest_wait_s"`
	P50WaitS    int64 `json:"p50_wait_s"`
	P90WaitS    int64 `json:"p90_wait_s"`
}

// ActiveFilesPrice is one file that open changes touch. Two or more changes on
// one file means their merges can conflict.
type ActiveFilesPrice struct {
	Project string   `json:"project"`
	Path    string   `json:"path"`
	Changes []string `json:"changes"`
}
