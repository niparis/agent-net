package setup

import (
	"context"
	"errors"
	"fmt"

	"github.com/niparis/agent-net/internal/daemon"
)

const (
	herdrStepName = "herdr"
	herdrDocsURL  = "https://herdr.dev/tui/docs/install/"
)

// These are variables so tests can run setup without a network download.
var (
	findHerdr    = daemon.FindHerdr
	installHerdr = daemon.InstallHerdr
)

// SetHerdrForTesting replaces herdr's lookup and installer and returns a
// function that puts the real ones back. Tests outside this package that run
// Setup use it so they never download or install herdr.
func SetHerdrForTesting(find func(string) (string, error), install func(context.Context) error) func() {
	oldFind, oldInstall := findHerdr, installHerdr
	findHerdr, installHerdr = find, install
	return func() {
		findHerdr, installHerdr = oldFind, oldInstall
	}
}

// herdr makes sure the owner's herdr is available. Herdr is how the owner opens
// sessions (decision 0046) and Pi sessions need it, so a missing one is
// installed with herdr's official installer. A failed install is reported and
// setup carries on: the rest of setup does not depend on herdr.
func (r *runner) herdr(ctx context.Context) {
	if r.NoHerdr {
		r.step(herdrStepName, "skipped (--no-herdr)", nil)
		return
	}
	nc, _, _ := daemon.LoadNode(daemon.ConfigDir())
	configured := nc.HarnessPaths["herdr"]
	if bin, err := findHerdr(configured); err == nil {
		r.step(herdrStepName, "ok (found "+displayPath(bin)+")", nil)
		return
	}
	if err := installHerdr(ctx); err != nil {
		r.herdrFailed(err)
		return
	}
	bin, err := findHerdr(configured)
	if err != nil {
		r.herdrFailed(errors.New("installed but not found"))
		return
	}
	version := daemon.HerdrVersion(ctx, bin)
	if version == "" {
		version = "unknown"
	}
	r.step(herdrStepName, "installed ("+version+", "+displayPath(bin)+")", nil)
}

// herdrFailed prints a plain line, not a step failure, so setup keeps its
// summary and the other steps.
func (r *runner) herdrFailed(err error) {
	fmt.Fprintf(r.Out, "%-21s %s\n", herdrStepName, r.colors.attention("failed ("+err.Error()+"; install it from "+herdrDocsURL+")"))
}
