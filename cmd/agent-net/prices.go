package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// pricesCaller is the local socket client, so a test can stand in for it.
type pricesCaller interface {
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
}

// cmdPrices is `agent-net prices [--project P] [--machine M] [--json]`: the
// read-only prices view, the same answer as agent_machines_find with include
// ["prices"].
func cmdPrices(ctx context.Context, args []string) error {
	cl, err := dialCLI(ctx)
	if err != nil {
		return err
	}
	defer cl.Close()
	return runPrices(ctx, cl, os.Stdout, args)
}

func runPrices(ctx context.Context, cl pricesCaller, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("prices", flag.ContinueOnError)
	project := fs.String("project", "", "only this project's merge queue and files")
	machine := fs.String("machine", "", "only this machine (name or ID)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("usage: agent-net prices [--project P] [--machine M] [--json]")
	}
	raw, err := cl.Call(ctx, "machines_find", protocol.MachinesFindRequest{Include: []string{"prices"}, Project: *project, Machine: *machine})
	if err != nil {
		return err
	}
	var page protocol.MachinesPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return err
	}
	if page.Prices == nil {
		return errors.New("the gateway sent no prices; it may run an older agent-net")
	}
	if *asJSON {
		b, _ := json.MarshalIndent(page.Prices, "", "  ")
		fmt.Fprintln(out, string(b))
		return nil
	}
	printPrices(out, page.Prices)
	return nil
}

func printPrices(out io.Writer, v *protocol.PricesView) {
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "MACHINES")
	fmt.Fprintln(tw, "NAME\tSTATE\tTAGS\tRUNNING\tROOM\tHEADROOM\tSLOT")
	for _, m := range v.Machines {
		state := "offline"
		switch {
		case m.Online && m.Live:
			state = "online"
		case m.Online:
			state = "no fresh report"
		}
		tags := strings.Join(m.Tags, ",")
		if m.Reserved {
			tags += " (reserved)"
		}
		headroom := "-"
		if m.Headroom >= 0 {
			headroom = fmt.Sprintf("%.0f%%", m.Headroom*100)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", m.Name, state, dash(tags), m.Running, dash(m.Room), headroom, slotText(m))
	}
	fmt.Fprintln(tw, "\nPROVIDERS")
	fmt.Fprintln(tw, "PROVIDER\tRUNNING\tWINDOWS\tBURN")
	for _, p := range v.Providers {
		var windows []string
		for _, w := range p.Windows {
			text := fmt.Sprintf("%s %.0f%% used", w.ID, w.PercentUsed)
			if w.Exhausted {
				text += " (exhausted)"
			}
			windows = append(windows, text)
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", p.Provider, p.Running, dash(strings.Join(windows, ", ")), dash(p.BurnHold))
	}
	fmt.Fprintln(tw, "\nMERGE QUEUE")
	fmt.Fprintln(tw, "PROJECT\tWAITING\tCLAIMED\tOLDEST\tP50\tP90")
	for _, q := range v.MergeQueue {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\t%s\n", q.Project, q.Depth, q.Claimed, waitText(q.OldestWaitS), waitText(q.P50WaitS), waitText(q.P90WaitS))
	}
	fmt.Fprintf(tw, "\nACTIVE FILES (%d)\n", v.ActiveFilesTotal)
	fmt.Fprintln(tw, "PROJECT\tFILE\tCHANGES")
	for _, f := range v.ActiveFiles {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", f.Project, f.Path, strings.Join(f.Changes, ", "))
	}
	if v.ActiveFilesTotal > len(v.ActiveFiles) {
		fmt.Fprintf(tw, "...\t%d more\t\n", v.ActiveFilesTotal-len(v.ActiveFiles))
	}
	tw.Flush()
}

func slotText(m protocol.MachinePrice) string {
	if !m.SlotHeld && m.SlotQueued == 0 && !m.SlotDraining {
		return "free"
	}
	parts := []string{}
	if m.SlotHeld {
		parts = append(parts, strings.TrimSpace(m.SlotClass+" held"))
	}
	if m.SlotQueued > 0 {
		parts = append(parts, fmt.Sprintf("%d queued", m.SlotQueued))
	}
	if m.SlotDraining {
		parts = append(parts, "draining")
	}
	return strings.Join(parts, ", ")
}

func waitText(seconds int64) string {
	return (time.Duration(seconds) * time.Second).String()
}
