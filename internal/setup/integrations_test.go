package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/integrations"
)

// integrationAnswers stores the owner's answers on the gateway, as a first
// setup run with a terminal does.
func setNetworkIntegrations(t *testing.T, f *fixture, on bool) {
	t.Helper()
	var in integrations.Answers
	if on {
		in = integrations.AllOn()
	}
	if err := f.gw.Store().SetIntegrations(in, "owner"); err != nil {
		t.Fatal(err)
	}
}

func TestSetupOneQuestionAllOn(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	answer(t, "y\n")
	out := runAskingAll(t, Options{Join: f.newJoin(t)})
	for _, want := range []string{
		"Connect your agents fully? Recommended:",
		"Claude: accept messages from your other agents",
		"Codex: call agent-net tools without asking",
		"Quota: read your subscription quotas with quota-axi",
		"Details: docs/setup.md#integrations",
		"Turn all on? [Y/n/c]",
		"integrations: 6 of 6 on",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	got, ok, err := f.gw.Store().Integrations()
	if err != nil || !ok || got.CountOn() != 6 {
		t.Fatalf("network answers: %+v ok=%v err=%v", got, ok, err)
	}
	// The one question replaces the old questions.
	if strings.Contains(out, "Add the hook?") || strings.Contains(out, "Accept agent-net messages") {
		t.Errorf("an old question is still asked:\n%s", out)
	}
}

func TestQuotaAXIIsOnByDefaultWhenInstalled(t *testing.T) {
	f := newFixture(t)
	bin := t.TempDir()
	fakeNode(t, bin, "22.19.0")
	t.Setenv("PATH", bin)
	shell := filepath.Join(t.TempDir(), "shell")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\nprintf '%s\\0' '"+bin+"' '' '' '' '' '' '' '' ''\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	local := filepath.Join(f.home, ".local", "bin")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "quota-axi"), []byte("#!/bin/sh\necho 0.1.66\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	in := (&runner{Options: Options{}}).currentIntegrations()
	if !in.QuotaAXI {
		t.Fatal("an installed quota-axi was not on by default")
	}
	if err := os.Remove(filepath.Join(local, "quota-axi")); err != nil {
		t.Fatal(err)
	}
	in = (&runner{Options: Options{}}).currentIntegrations()
	if in.QuotaAXI {
		t.Fatal("quota-axi was on without being installed")
	}
}

func TestSetupOneQuestionNone(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	answer(t, "n\n")
	out := runAskingAll(t, Options{Join: f.newJoin(t)})
	if !strings.Contains(out, "integrations: 0 of 6 on") {
		t.Errorf("output:\n%s", out)
	}
	got, ok, err := f.gw.Store().Integrations()
	if err != nil || !ok || got.CountOn() != 0 {
		t.Fatalf("network answers: %+v ok=%v err=%v", got, ok, err)
	}
}

func TestSetupOneQuestionCustom(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	// c, then yes, no, yes, no, yes, no.
	answer(t, "c\ny\nn\ny\nn\ny\nn\n")
	out := runAskingAll(t, Options{Join: f.newJoin(t)})
	if !strings.Contains(out, "Claude: show your workers above the prompt? [Y/n]") {
		t.Errorf("custom question lines missing:\n%s", out)
	}
	got, ok, err := f.gw.Store().Integrations()
	if err != nil || !ok {
		t.Fatalf("network answers: %+v ok=%v err=%v", got, ok, err)
	}
	for i, spec := range integrations.Specs() {
		want := i%2 == 0
		if got.Get(spec.ID) != want {
			t.Errorf("%s = %v, want %v", spec.ID, got.Get(spec.ID), want)
		}
	}
}

func TestSetupIntegrationFlagsSkipTheQuestion(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	answer(t, "")
	out := runAskingAll(t, Options{Join: f.newJoin(t), All: AllNo})
	if strings.Contains(out, "Turn all on?") {
		t.Errorf("--none still asked:\n%s", out)
	}
	if !strings.Contains(out, "integrations: 0 of 6 on") {
		t.Errorf("output:\n%s", out)
	}
	if _, ok, _ := f.gw.Store().Integrations(); !ok {
		t.Error("--none did not store the answers")
	}
}

func TestSetupUsesNetworkAnswersWithoutAsking(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	setNetworkIntegrations(t, f, true)
	out := runAskingAll(t, Options{Join: f.newJoin(t)})
	if strings.Contains(out, "Turn all on?") {
		t.Errorf("asked although the network has answers:\n%s", out)
	}
	if !strings.Contains(out, "integrations: 6 of 6 on (your network settings)") {
		t.Errorf("output:\n%s", out)
	}
	if !strings.Contains(out, "claude policy hook on") {
		t.Errorf("network answer not applied:\n%s", out)
	}
}

func TestSetupWithoutAnswersKeepsWhatIsInstalled(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	runAskingAll(t, Options{Join: f.newJoin(t), PolicyHook: PolicyHookYes})
	before := readSettingsFile(t, f)
	if !strings.Contains(before, "policy-hook") {
		t.Fatalf("setup did not install the hook:\n%s", before)
	}
	// An upgrade: no terminal, no network answers, no flags.
	out := runAskingAll(t, Options{})
	if strings.Contains(out, "Turn all on?") {
		t.Errorf("an upgrade asked:\n%s", out)
	}
	if got := readSettingsFile(t, f); got != before {
		t.Errorf("an upgrade without an answer changed the integrations:\n%s", got)
	}
}

func TestApplyIntegrationsKeepsTheLocalOptOut(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	var local integrations.Local
	local.Set(integrations.PolicyHook, false)
	if err := integrations.SaveLocal(filepath.Join(f.home, "cfg"), local); err != nil {
		t.Fatal(err)
	}
	if err := ApplyIntegrations(integrations.AllOn(), nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	got := readSettingsFile(t, f)
	if strings.Contains(got, "policy-hook\"") || !strings.Contains(got, "needs-hook\"") {
		t.Errorf("settings after apply:\n%s", got)
	}
	applied, ok := integrations.LoadApplied(filepath.Join(f.home, "cfg"))
	if !ok || applied.PolicyHook || !applied.NeedsHook {
		t.Errorf("applied record: %+v ok=%v", applied, ok)
	}
	// The same answers again change nothing, even when the file was edited.
	before := readSettingsFile(t, f)
	if err := ApplyIntegrations(integrations.AllOn(), nil); err != nil {
		t.Fatal(err)
	}
	if readSettingsFile(t, f) != before {
		t.Error("a second apply rewrote the settings")
	}
}

func TestSetupLocalOptOutWinsOverNetwork(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	setNetworkIntegrations(t, f, true)
	out := runAskingAll(t, Options{Join: f.newJoin(t), PolicyHook: PolicyHookNo})
	if !strings.Contains(out, "claude policy hook off") {
		t.Errorf("opt out not applied:\n%s", out)
	}
	local := integrations.LoadLocal(filepath.Join(f.home, "cfg"))
	if on, ok := local.Items[integrations.PolicyHook]; !ok || on {
		t.Fatalf("local override: %+v", local)
	}
	// A later run without the flag keeps the local opt-out.
	out = runAskingAll(t, Options{Join: f.newJoin(t)})
	if !strings.Contains(out, "claude policy hook off") {
		t.Errorf("local opt out lost:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(f.home, ".claude", "settings.json")); strings.Contains(string(b), "policy-hook") {
		t.Errorf("policy hook installed despite the local opt out:\n%s", b)
	}
}

// An upgrade can add a hook event (decision 0057 added PostToolUse and
// PostToolUseFailure to the needs hook). The daemon applies the same answers
// at start, which used to do nothing, so a machine set up before kept the old
// hooks. Now the hooks of an integration that is on are brought up to date,
// and left alone when current.
func TestApplyIntegrationsUpdatesTheNeedsHookOfAnOlderVersion(t *testing.T) {
	f := newFixture(t)
	fakeClaude(t, f.home)
	old := refreshExecutable
	refreshExecutable = func() (string, error) { return "/opt/test/agent-net", nil }
	t.Cleanup(func() { refreshExecutable = old })
	// What an older agent-net wrote: the same command on four events, no
	// PostToolUse, and the record that it added them.
	writeSettings(t, f, otherKeys)
	doc, err := readSettings(settingsFile(f))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := withHooks(doc, needsCommand("/opt/test/agent-net"), isNeedsCommand, needsEvents[:4], needsTimeoutSeconds); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(settingsFile(f), doc.encode(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveNeedsState(needsState{Asked: true, Installed: true, Settings: settingsFile(f)}); err != nil {
		t.Fatal(err)
	}
	var answers integrations.Answers
	answers.NeedsHook = true
	if err := integrations.SaveApplied(filepath.Join(f.home, "cfg"), answers); err != nil {
		t.Fatal(err)
	}

	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	if err := ApplyIntegrations(answers, logf); err != nil {
		t.Fatal(err)
	}
	h := hooksOfFile(t, f)
	for _, event := range []string{"PostToolUse", "PostToolUseFailure"} {
		if g := h[event]; len(g) != 1 || g[0].Matcher != "AskUserQuestion|ExitPlanMode" || g[0].Hooks[0].Command != "/opt/test/agent-net needs-hook" {
			t.Fatalf("%s after the upgrade apply: %+v", event, g)
		}
	}
	if n := strings.Count(readSettingsFile(t, f), "needs-hook"); n != 6 {
		t.Fatalf("want 6 needs hooks, got %d:\n%s", n, readSettingsFile(t, f))
	}
	if !strings.Contains(readSettingsFile(t, f), `"Bash(ls)"`) {
		t.Fatal("the owner's settings were lost")
	}
	// The same apply also gives a machine set up before the tool-decide hook
	// and the urgent hook those hooks.
	if len(logs) != 3 || !strings.Contains(logs[0], "claude needs hook: updated") || !strings.Contains(logs[1], "claude tool-decide hook: updated") || !strings.Contains(logs[2], "claude urgent hook: updated") {
		t.Fatalf("logs: %q", logs)
	}
	// Current hooks: nothing is written and nothing is logged.
	before := readSettingsFile(t, f)
	logs = nil
	if err := ApplyIntegrations(answers, logf); err != nil {
		t.Fatal(err)
	}
	if readSettingsFile(t, f) != before || len(logs) != 0 {
		t.Fatalf("a current install was rewritten or logged: %q", logs)
	}
}
