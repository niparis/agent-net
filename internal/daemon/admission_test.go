package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

func TestAdmitUsesFiveMinuteCPUAgainstTarget(t *testing.T) {
	set := WorkerSettings{}.filled()
	now := time.Now()
	long := now.Add(-time.Hour)
	cost := defaultWorkerCostWith(settings.Snapshot{})

	t.Run("high CPU5 blocks even when CPU1 has dropped", func(t *testing.T) {
		load := roomyLoad()
		load.CPU5 = 82
		load.CPU1 = 10
		got := admitWithHot(set, load, cost, nil, 0, long, now, 95)
		if got.OK || got.Room != protocol.RoomCPU {
			t.Fatalf("got %+v, want refused with %s", got, protocol.RoomCPU)
		}
		if !strings.Contains(got.Reason, "CPU 5-min average 82%") || !strings.Contains(got.Reason, "target 75%") {
			t.Errorf("reason = %q, want 5-min average and target", got.Reason)
		}
		if got.Headroom > 0 {
			t.Errorf("headroom = %v, want <= 0 when CPU5 is over target", got.Headroom)
		}
	})

	t.Run("brief CPU1 blip over target does not block when CPU5 is below target", func(t *testing.T) {
		load := roomyLoad()
		load.CPU5 = 40
		load.CPU1 = 85
		got := admitWithHot(set, load, cost, nil, 0, long, now, 95)
		if !got.OK || got.Room != protocol.RoomOK {
			t.Fatalf("got %+v, want admitted (CPU5=40 < 75, CPU1=85 < 95)", got)
		}
	})

	t.Run("CPU1 hot limit still blocks a 1-minute spike", func(t *testing.T) {
		load := roomyLoad()
		load.CPU5 = 40
		load.CPU1 = 96
		got := admitWithHot(set, load, cost, nil, 0, long, now, 95)
		if got.OK || got.Room != protocol.RoomCPU {
			t.Fatalf("got %+v, want refused by hot limit", got)
		}
		if !strings.Contains(got.Reason, "CPU 1-min average 96% (limit 95%)") {
			t.Errorf("reason = %q, want 1-min hot limit message", got.Reason)
		}
	})

	t.Run("pending worker CPU adds to CPU5 for target and headroom", func(t *testing.T) {
		// 2 pending cores on 8 cores = 25%: CPU5 60 + 25 = 85 >= 75.
		load := roomyLoad()
		load.CPU5 = 60
		load.CPU1 = 10
		two := []WorkerCost{{Cores: 2, RAM: 100 << 20, Learned: true}}
		got := admitWithHot(set, load, cost, two, 0, long, now, 95)
		if got.OK || got.Room != protocol.RoomCPU {
			t.Fatalf("got %+v, want refused by CPU5 + pending", got)
		}
		if !strings.Contains(got.Reason, "CPU 5-min average 85%") || !strings.Contains(got.Reason, "from workers that started in the last") {
			t.Errorf("reason = %q, want 5-min average with pending share", got.Reason)
		}
	})

	t.Run("headroom uses CPU5 rather than CPU1", func(t *testing.T) {
		lowFive := roomyLoad()
		lowFive.CPU5 = 20
		lowFive.CPU1 = 80
		highFive := roomyLoad()
		highFive.CPU5 = 60
		highFive.CPU1 = 10
		a := admitWithHot(set, lowFive, cost, nil, 0, long, now, 95)
		b := admitWithHot(set, highFive, cost, nil, 0, long, now, 95)
		if !(a.Headroom > b.Headroom && b.Headroom > 0) {
			t.Errorf("headroom: lowFive=%v highFive=%v, want lowFive > highFive > 0", a.Headroom, b.Headroom)
		}
	})
}
