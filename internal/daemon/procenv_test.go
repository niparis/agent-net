package daemon

import (
	"sync"
	"testing"
)

func TestFakeProcessEnvironConcurrentRead(t *testing.T) {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = processEnvVar(999999, "AGENT_NET_IGNORE")
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()
	for i := 0; i < 20; i++ {
		t.Run("swap", func(t *testing.T) {
			fakeProcessEnviron(t, 999999, []string{"AGENT_NET_IGNORE=1"})
			if got := processEnvVar(999999, "AGENT_NET_IGNORE"); got != "1" {
				t.Fatalf("got %q, want 1", got)
			}
		})
	}
}
