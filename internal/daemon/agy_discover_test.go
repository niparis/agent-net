package daemon

import (
	"sync/atomic"
	"testing"
)

func TestAgyRecoveryReadsArgsOnlyForAgyProcesses(t *testing.T) {
	oldName, oldArgs := agyProcessName, agyProcessArgs
	oldProcesses := *agyProcesses.Load()
	t.Cleanup(func() {
		agyProcessName, agyProcessArgs = oldName, oldArgs
		agyProcesses.Store(&oldProcesses)
	})

	ids := make([]int, 201)
	for i := range ids {
		ids[i] = i + 1
	}
	list := func() []int { return ids }
	agyProcesses.Store(&list)
	agyProcessName = func(pid int) string {
		if pid == 201 {
			return "agy"
		}
		return "worker"
	}
	var reads atomic.Int32
	agyProcessArgs = func(int) []string {
		reads.Add(1)
		return []string{"agy"}
	}

	(&agyAdapter{}).recoverNamed(nil)
	if got := reads.Load(); got != 1 {
		t.Fatalf("command line reads = %d, want 1 for 200 non-agy processes and one agy process", got)
	}
}
