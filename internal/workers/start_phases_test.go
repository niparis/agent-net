package workers

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The worker.started line splits the gateway's share of a start into judge,
// brief_repo, picker and launch, so a day of logs shows where start time goes.
func TestWorkerStartedLogHasStartPhases(t *testing.T) {
	t.Parallel()
	o := openOrchestration(t)
	o.profiles(t, "gpt-6.1-terra")
	o.c.deps.SkipBriefChecks = func() bool { return false }
	var line string
	o.c.deps.Logf = func(event string, kv ...any) {
		if event != "worker.started" {
			return
		}
		var pairs []string
		for i := 0; i+1 < len(kv); i += 2 {
			pairs = append(pairs, fmt.Sprint(kv[i])+"="+fmt.Sprint(kv[i+1]))
		}
		line = strings.Join(pairs, " ")
	}
	o.answer = func(method string, payload any) (any, error) {
		switch method {
		case "worker.brief_repo":
			return protocol.WorkerBriefRepo{Root: "/repo/demo"}, nil
		case "worker.launch":
			return protocol.WorkerLaunched{SessionID: "s_new", WorkerID: "w1"}, nil
		}
		return nil, nil
	}
	frame := protocol.WorkerStartFrame{Owner: "s_owner", Level: "normal",
		Assessment: &protocol.WorkerAssessment{Label: "normal", PickerLabel: "normal", ElapsedMS: 1234}}
	frame.Project, frame.Task = "demo", "do it"
	if _, err := o.c.StartFrame(t.Context(), "n1", frame); err != nil {
		t.Fatalf("start: %v", err)
	}
	if line == "" {
		t.Fatal("no worker.started line")
	}
	for _, key := range []string{"judge_ms", "brief_repo_ms", "picker_ms", "launch_ms"} {
		if _, ok := logValue(line, key); !ok {
			t.Fatalf("the worker.started line has no %s: %s", key, line)
		}
	}
	if got, _ := logValue(line, "judge_ms"); got != "1234" {
		t.Fatalf("judge_ms = %s, want the judge's 1234: %s", got, line)
	}
}

// logValue returns the value of key in a key=value log line.
func logValue(line, key string) (string, bool) {
	for _, field := range strings.Fields(line) {
		if v, ok := strings.CutPrefix(field, key+"="); ok {
			if _, err := strconv.ParseInt(v, 10, 64); err != nil {
				return "", false
			}
			return v, true
		}
	}
	return "", false
}
