package setup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/integrations"
	"github.com/niparis/agent-net/internal/quotaaxi"
)

func fakeNode(t *testing.T, dir, version string) {
	t.Helper()
	body := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo v" + version + "; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "node"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// quotaBin makes a temp folder with a supported Node and a fake quota-axi,
// and points PATH and the login shell at it.
func quotaBin(t *testing.T, version string) string {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("XDG_DATA_HOME", "")
	fakeNode(t, bin, "22.19.0")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo " + version + "; exit 0; fi\nprintf '%s\\n' '{\"providers\":[]}'\n"
	if err := os.WriteFile(filepath.Join(bin, "quota-axi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	shell := filepath.Join(t.TempDir(), "shell")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\nprintf '%s\\0' '"+bin+"' '' '' '' '' '' '' '' ''\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	return bin
}

func TestSetupFindsInstalledQuotaAXI(t *testing.T) {
	f := newFixture(t)
	quotaBin(t, "0.1.69")
	out := runAskingAll(t, Options{Join: f.newJoin(t), All: AllYes})
	if !strings.Contains(out, "quota-axi ok (0.1.69)") {
		t.Errorf("output:\n%s", out)
	}
}

// Setup never installs quota-axi. A machine with Node and npm but no
// quota-axi gets one line that says so and a hint to install it.
func TestSetupDoesNotInstallQuotaAXI(t *testing.T) {
	f := newFixture(t)
	bin := t.TempDir()
	t.Setenv("XDG_DATA_HOME", "")
	fakeNode(t, bin, "22.19.0")
	log := filepath.Join(t.TempDir(), "npm.log")
	npm := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(npm), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	shell := filepath.Join(t.TempDir(), "shell")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\nprintf '%s\\0' '"+bin+"' '' '' '' '' '' '' '' ''\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)

	out := runAskingAll(t, Options{Join: f.newJoin(t), All: AllYes})
	if !strings.Contains(out, "quota-axi not installed") {
		t.Errorf("output:\n%s", out)
	}
	if !strings.Contains(out, "npm i -g quota-axi") {
		t.Errorf("output lacks the install hint:\n%s", out)
	}
	if _, err := os.Stat(quotaaxi.Binary()); !os.IsNotExist(err) {
		t.Fatalf("setup installed a private copy: %v", err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("setup ran npm: %v", err)
	}
}

func TestSetupTurningQuotaOffRemovesThePrivateCopy(t *testing.T) {
	f := newFixture(t)
	removeQuotaAXI = quotaaxi.Remove
	if err := os.MkdirAll(filepath.Dir(quotaaxi.Binary()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(quotaaxi.Binary(), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := runAskingAll(t, Options{Join: f.newJoin(t), All: AllNo})
	if !strings.Contains(out, "quota-axi off (removed the private copy)") {
		t.Errorf("output:\n%s", out)
	}
	if _, err := os.Stat(quotaaxi.Prefix()); !os.IsNotExist(err) {
		t.Fatalf("private folder remained: %v", err)
	}
}

func TestUninstallRemovesThePrivateCopy(t *testing.T) {
	f := newFixture(t)
	removeQuotaAXI = quotaaxi.Remove
	t.Setenv("AGENT_NET_STATE_DIR", filepath.Join(f.home, "state"))
	oldStop := stopWorkers
	stopWorkers = func(string, time.Duration) (int, error) { return 0, nil }
	t.Cleanup(func() { stopWorkers = oldStop })
	if err := os.MkdirAll(filepath.Dir(quotaaxi.Binary()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(quotaaxi.Binary(), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Uninstall(Options{Out: &out, NoService: true, Exe: "/x"}); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(norm(out.String()), "quota-axi ok (removed)") {
		t.Errorf("output:\n%s", out.String())
	}
	if _, err := os.Stat(quotaaxi.Prefix()); !os.IsNotExist(err) {
		t.Fatalf("private folder remained: %v", err)
	}
}

func TestApplyIntegrationsOnlyRemovesThePrivateCopy(t *testing.T) {
	newFixture(t)
	var removed int
	removeQuotaAXI = func() (bool, error) { removed++; return false, nil }
	if err := ApplyIntegrations(integrations.AllOn(), nil); err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("turning the item on touched the private copy %d times", removed)
	}
	if err := ApplyIntegrations(integrations.AllOff(), nil); err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removals: %d", removed)
	}
}

func TestUninstallRemovesQuotaChoice(t *testing.T) {
	f := newFixture(t)
	choice := filepath.Join(daemon.ConfigDir(), "quota-axi-choice.json")
	if err := os.MkdirAll(daemon.ConfigDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(choice, []byte(`{"path":"/fake/quota-axi","version":"`+quotaaxi.Version+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	oldStop := stopWorkers
	stopWorkers = func(string, time.Duration) (int, error) { return 0, nil }
	t.Cleanup(func() { stopWorkers = oldStop })
	var out bytes.Buffer
	if err := Uninstall(Options{Out: &out, NoService: true, Exe: "/x"}); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if _, err := os.Stat(choice); !os.IsNotExist(err) {
		t.Fatalf("choice remains: %v", err)
	}
	_ = f
}

// Machines set up by earlier releases still have the auth file. Nothing reads
// it any more, but uninstall must still remove it.
func TestUninstallRemovesQuotaAuthFile(t *testing.T) {
	newFixture(t)
	authFile := filepath.Join(daemon.ConfigDir(), "quota-axi-auth.json")
	if err := os.MkdirAll(daemon.ConfigDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authFile, []byte(`{"providers":[{"provider":"claude","status":"found"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	oldStop := stopWorkers
	stopWorkers = func(string, time.Duration) (int, error) { return 0, nil }
	t.Cleanup(func() { stopWorkers = oldStop })
	var out bytes.Buffer
	if err := Uninstall(Options{Out: &out, NoService: true, Exe: "/x"}); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if _, err := os.Stat(authFile); !os.IsNotExist(err) {
		t.Fatalf("auth file remains: %v", err)
	}
}

func TestQuotaOnlyDoesNotRequireJoin(t *testing.T) {
	newFixture(t)
	quotaBin(t, "0.1.66")
	var out bytes.Buffer
	if err := Setup(context.Background(), Options{QuotaOnly: true, Out: &out}); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if !strings.Contains(out.String(), "quota-axi  ok (0.1.66)") {
		t.Fatalf("output: %s", out.String())
	}
}

func TestQuotaSetupUsesOwnerCopy(t *testing.T) {
	f := newFixture(t)
	bin := quotaBin(t, "0.1.66")
	out := runAskingAll(t, Options{Join: f.newJoin(t), All: AllYes})
	choice, ok := quotaaxi.Find("")
	if !ok || choice.Path != filepath.Join(bin, "quota-axi") || choice.Version != "0.1.66" {
		t.Fatalf("choice %+v %v; output %s", choice, ok, out)
	}
}
