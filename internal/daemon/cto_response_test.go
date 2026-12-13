package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestCTOPages(t *testing.T) {
	items := []string{"a", "b", "c", "d"}
	page, next := ctoPage(items, 2, "", func(v string) string { return v })
	if strings.Join(page, ",") != "d,c" || next != "c" {
		t.Fatalf("first: %v %q", page, next)
	}
	page, next = ctoPage(items, 2, next, func(v string) string { return v })
	if strings.Join(page, ",") != "b,a" || next != "" {
		t.Fatalf("second: %v %q", page, next)
	}
}

func TestCTODefaultPagesStaySmall(t *testing.T) {
	var projects []protocol.ProjectView
	var workers []protocol.WorkerView
	var events []protocol.FeedEvent
	for i := 0; i < 50; i++ {
		projects = append(projects, protocol.ProjectView{Name: fmt.Sprintf("project-%d", i), Hostname: "box", Path: "/src/project"})
		workers = append(workers, protocol.WorkerView{SessionID: fmt.Sprintf("s-%d", i), Hostname: "box", Project: "project", Task: "work"})
		events = append(events, protocol.FeedEvent{Event: protocol.Event{ID: int64(i + 1), Kind: "session.new", Detail: "started"}})
	}
	for name, v := range map[string]any{"projects": projects, "workers": workers, "feed": events} {
		b, _ := json.Marshal(v)
		t.Logf("%s before: %d bytes", name, len(b))
	}
	ps, _ := ctoPage(projects, 0, "", func(v protocol.ProjectView) string { return v.Name })
	ws, _ := ctoPage(workers, 0, "", func(v protocol.WorkerView) string { return v.SessionID })
	for name, v := range map[string]any{"projects": ps, "workers": ws, "feed": events[:ctoLimit(0)]} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %d bytes", name, len(b))
		if len(b) >= 20000 {
			t.Errorf("%s: %d bytes", name, len(b))
		}
	}
}
