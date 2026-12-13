package setup

import (
	"context"
	"fmt"

	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/quotaaxi"
)

// removeQuotaAXI removes the private copy an earlier release installed. It is
// a variable so tests can run setup without touching a real folder.
var removeQuotaAXI = quotaaxi.Remove

const quotaStepName = "quota-axi"

// quotaAXI reports the quota-axi the daemon will run. agent-net no longer
// installs or upgrades it: the owner installs the CLI, and this step only
// finds it. Missing Node is reported in one line and never fails setup.
func (r *runner) quotaAXI(ctx context.Context) {
	if r.want == nil || !r.want.QuotaAXI {
		removed, err := removeQuotaAXI()
		switch {
		case err != nil:
			r.quotaWarning(err)
		case removed:
			r.step(quotaStepName, "off (removed the private copy)", nil)
		default:
			r.step(quotaStepName, "off", nil)
		}
		return
	}
	nc, _, _ := daemon.LoadNode(daemon.ConfigDir())
	choice, ok := quotaaxi.Find(nc.QuotaAXI)
	if !ok {
		r.step(quotaStepName, "not installed", nil)
		r.hint("Install quota-axi with npm i -g quota-axi to read provider quotas.")
		return
	}
	r.quotaStep(choice.Version)
}

// quotaStep prints the complete quota status on one short line. The narrower
// label column is deliberate: it keeps the summary readable without the wide
// alignment used by setup's other step lines.
func (r *runner) quotaStep(version string) {
	fmt.Fprintf(r.Out, "%-10s %s\n", quotaStepName, "ok ("+version+")")
}

// quotaWarning reports a quota-axi problem and setup carries on: quota-axi is
// optional, so one failed removal must not stop the other steps.
func (r *runner) quotaWarning(err error) {
	fmt.Fprintf(r.Out, "%-10s %s\n", quotaStepName, r.colors.attention("warning: "+err.Error()))
}
