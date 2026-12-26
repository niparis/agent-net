package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestWorkerFloorPickerCursorFloor(t *testing.T) {
	t.Parallel()
	g, node, owner, _, c := setupFloorGateway(t)
	nc := g.conns[node]

	// Add cursor harness with a fake live model list (no hardcoded model names).
	cursorModel := "fake-cursor-model"
	harnesses := []protocol.HarnessInfo{
		{Name: "claude", Models: []string{"claude-opus-5-5"}},
		{Name: "codex", Models: []string{"gpt-6.1-terra"}},
		{Name: "opencode", Models: []string{"deepseek/deepseek-v4.1-flash", "opencode-go/deepseek-v4.1-flash"}},
		{Name: "cursor", Path: "/usr/local/bin/cursor-agent", SignedIn: "yes", Models: []string{cursorModel}},
	}
	if _, err := g.store.SetNodeHarnesses(node, harnesses); err != nil {
		t.Fatalf("SetNodeHarnesses: %v", err)
	}

	// Register a cursor worker profile using the dynamic model from the fake list.
	profiles, err := g.store.WorkerProfiles()
	if err != nil {
		t.Fatal(err)
	}
	profiles = append(profiles, protocol.WorkerProfile{Name: "cursor-fake", Harness: "cursor", Model: cursorModel})
	if err := g.store.saveWorkerProfiles(profiles); err != nil {
		t.Fatal(err)
	}
	scoresJSON := `[{"match":"claude-opus-5-5","score":55},{"match":"gpt-6.1-terra","score":52},{"match":"deepseek/deepseek-v4.1-flash","score":45},{"match":"opencode-go/deepseek-v4.1-flash","score":45},{"match":"fake-cursor-model","score":50}]`
	if _, err := g.store.db.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES (?,'network','network','',?,0) ON CONFLICT (key,level,scope,item) DO UPDATE SET value=excluded.value`,
		scoresKey, scoresJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.db.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES (?,'network','network','',?,0) ON CONFLICT (key,level,scope,item) DO UPDATE SET value=excluded.value`,
		workerProvidersKey, `{"providers":["anthropic","openai","deepseek","opencode-go","cursor"]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.db.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES (?,'network','network','',?,0) ON CONFLICT (key,level,scope,item) DO UPDATE SET value=excluded.value`,
		workerFloorsKey, `{"floors":{"agy":2,"anthropic":20,"openai":20,"cursor":50}}`); err != nil {
		t.Fatal(err)
	}

	// 1. Cursor included_usage is 55% used (45% left < 50% floor). Must be refused.
	g.usage.set(node, c.now(), protocol.UsageReport{
		Workers: testRoom(),
		Quotas: &protocol.Quotas{
			GeneratedAt: c.now().Unix(),
			Providers: []protocol.QuotaProvider{
				{
					Provider: "cursor",
					Windows: []protocol.QuotaWindow{
						{ID: "included_usage", Kind: "weekly", PercentUsed: 55},
						{ID: "auto_usage", Kind: "weekly", PercentUsed: 28},
					},
				},
			},
		},
	})
	_, err = g.workerStart(context.Background(), nc, protocol.WorkerStartFrame{
		Owner:              owner,
		Level:              "normal",
		WorkerStartRequest: protocol.WorkerStartRequest{Project: "alpha", Task: "test", Harness: "cursor", Model: "auto"},
	}, true)
	if err == nil {
		t.Fatal("expected cursor pick to be refused below its 50% floor, got nil")
	}
	wantNote := "cursor has 45% left in its included_usage window, under your 50% worker floor"
	if !strings.Contains(err.Error(), wantNote) {
		t.Fatalf("error %q does not contain %q", err.Error(), wantNote)
	}

	// 2. Cursor windows both above 50% floor (28% used = 72% left). Must pass precheck.
	g.usage.set(node, c.now(), protocol.UsageReport{
		Workers: testRoom(),
		Quotas: &protocol.Quotas{
			GeneratedAt: c.now().Unix(),
			Providers: []protocol.QuotaProvider{
				{
					Provider: "cursor",
					Windows: []protocol.QuotaWindow{
						{ID: "included_usage", Kind: "weekly", PercentUsed: 28},
						{ID: "auto_usage", Kind: "weekly", PercentUsed: 20},
					},
				},
			},
		},
	})
	_, err = g.workerStart(context.Background(), nc, protocol.WorkerStartFrame{
		Owner:              owner,
		Level:              "normal",
		WorkerStartRequest: protocol.WorkerStartRequest{Project: "alpha", Task: "test", Harness: "cursor", Model: "auto"},
	}, true)
	if err != nil {
		t.Fatalf("expected cursor pick above 50%% floor to pass, got %v", err)
	}
}
