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

	"github.com/niparis/agent-net/internal/agentfiles"
	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/operator"
	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's commands for workers and messages. They use the operator
// interface (decision 0008), like the TUI: the daemon treats the caller as the
// person at this machine, and refuses it when it runs inside an agent session.

func opClient() *operator.Client { return operator.New(daemon.SocketPath()) }

// cmdStart: agent-net start --project NAME --harness opencode --model M "task".
func cmdStart(ctx context.Context, args []string) error {
	return runStart(ctx, opClient(), os.Stdout, args)
}

func runStart(ctx context.Context, op operator.Operator, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	project := fs.String("project", "", "project name (see `agent-net projects`)")
	machine := fs.String("machine", "", "machine, when the project is on more than one")
	harness := fs.String("harness", "opencode", "harness to run: "+strings.Join(protocol.WorkerHarnesses, ", "))
	model := fs.String("model", "", "model: a loose name such as \"deepseek 4.1\" is resolved against the machine's model list (opencode); an alias like haiku for claude; a name for pi and codex (default: the harness default)")
	isolation := fs.String("isolation", "", "worktree (the default for a git repository: the worker gets its own worktree and branch) or none (work in the project folder)")
	asJSON := fs.Bool("json", false, "print JSON")
	words, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	task := strings.TrimSpace(strings.Join(words, " "))
	if *project == "" || task == "" {
		return errors.New("usage: agent-net start --project <name> [--harness opencode|claude|pi|codex] [--model M] [--machine host] [--isolation worktree|none] \"<task>\"")
	}
	cctx, cancel := context.WithTimeout(ctx, operator.StartTimeout)
	defer cancel()
	res, err := op.StartWorker(cctx, protocol.WorkerStartRequest{Project: *project, Machine: *machine,
		Harness: *harness, Model: *model, Task: task, Isolation: *isolation})
	if err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Fprintln(out, string(b))
		return nil
	}
	if res.Status == "queued" {
		fmt.Fprintf(out, "%s\n", res.QueueReason)
		// The machine, harness and model are chosen when there is room.
		fmt.Fprintf(out, "start %s waits for a machine with room. See `agent-net workers` for when it starts.\n", res.QueueID)
		if res.MachineNote != "" {
			fmt.Fprintf(out, "machine: %s\n", res.MachineNote)
		}
		fmt.Fprintf(out, "cancel it with: agent-net stop %s\n", res.QueueID)
		return nil
	}
	verb := "started"
	if res.Status == "starting" {
		verb = "starting"
	}
	fmt.Fprintf(out, "%s worker %s (%s%s, project %s on %s)\n", verb, res.SessionID, res.Harness, modelSuffix(res.Model), res.Project, res.Hostname)
	if res.MachineNote != "" {
		fmt.Fprintf(out, "machine: %s\n", res.MachineNote)
	}
	if res.ModelNote != "" {
		fmt.Fprintf(out, "model: %s\n", res.ModelNote)
	}
	if res.Worktree != "" {
		fmt.Fprintf(out, "worktree %s on branch %s\n", res.Worktree, res.Branch)
	}
	switch {
	case res.Status == "starting":
		fmt.Fprintln(out, "checkout and launch are in progress; a notice follows only if the worker does not start")
	case res.Queued:
		fmt.Fprintln(out, "the task is queued: the gateway link dropped, and it is sent when the link is back")
	case res.Task != nil:
		fmt.Fprintf(out, "task sent as %s. The reply comes to you: see `agent-net tui` or `agent-net messages`\n", res.Task.ID)
	}
	if res.Status != "starting" {
		fmt.Fprintf(out, "stop it with: agent-net stop %s\n", res.SessionID)
	}
	return nil
}

func modelSuffix(m string) string {
	if m == "" {
		return ""
	}
	return ", " + m
}

// cmdStop: agent-net stop <session>.
func cmdStop(ctx context.Context, args []string) error {
	return runStop(ctx, opClient(), os.Stdout, args)
}

func runStop(ctx context.Context, op operator.Operator, out io.Writer, args []string) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: agent-net stop <worker session id> (see `agent-net workers`)")
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := op.StopWorker(cctx, args[0]); err != nil {
		return err
	}
	fmt.Fprintf(out, "stopped worker %s\n", args[0])
	return nil
}

// cmdWorkers: agent-net workers.
func cmdWorkers(ctx context.Context, args []string) error {
	if len(args) > 0 && (args[0] == "protect" || args[0] == "unprotect") {
		return cmdProtectProviders(ctx, args[0], args[1:])
	}
	if len(args) > 0 && args[0] == "profiles" {
		return cmdWorkerProfiles(ctx, args[1:])
	}
	return runWorkers(ctx, opClient(), os.Stdout, args)
}

func runWorkers(ctx context.Context, op operator.Operator, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("workers", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	ownerClaude := fs.String("owner-claude", "", "only workers owned by this machine's Claude Code session with this native id")
	recent := fs.Bool("recent", false, "also list workers that ended in the last two minutes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, operator.Timeout)
	defer cancel()
	ws, err := op.Workers(cctx, protocol.WorkersQuery{OwnerClaude: *ownerClaude, Recent: *recent})
	if err != nil {
		return err
	}
	var loads []machineLoad
	var queued []protocol.QueuedWorker
	var usageError string
	// The panel of one Claude Code session asks for its rows every few seconds.
	// The machines' room and queues are not that session's, and reading them is
	// a usage call to the gateway for the whole network, so it is left out.
	if *ownerClaude == "" {
		u, err := usageRead(ctx, op)
		switch {
		case err != nil:
			usageError = err.Error()
		case u.GatewayError != "":
			usageError = u.GatewayError
		default:
			loads = machineLoads(u)
			if u.Gateway != nil {
				queued = u.Gateway.Queue
			}
		}
	}
	if *asJSON {
		// Every row carries a title, so a view such as the Claude Code band
		// needs no rule of its own. An older record gets one from its task.
		titled := make([]protocol.WorkerView, len(ws))
		copy(titled, ws)
		for i := range titled {
			name := titled[i].Name
			if name == "" {
				name = titled[i].SessionID
			}
			titled[i].Title = protocol.WorkerTitle(titled[i].Title, titled[i].Task, name)
		}
		b, _ := json.MarshalIndent(struct {
			protocol.WorkersResult
			PanelVersion string `json:"panel_version"`
			UsageError   string `json:"usage_error,omitempty"`
		}{protocol.WorkersResult{Workers: titled, Queued: queued}, agentfiles.ClaudeWorkersPanelVersion(), usageError}, "", "  ")
		fmt.Fprintln(out, string(b))
		return nil
	}
	if usageError != "" {
		fmt.Fprintf(out, "the machines' room and queued starts are not shown: %s\n", usageError)
	}
	for _, m := range loads {
		// A start waits for any machine, so every machine's room says why.
		if m.load.Running > 0 || len(queued) > 0 {
			fmt.Fprintf(out, "%s: %s\n", m.host, m.load.RoomText())
		}
	}
	if len(ws) == 0 && len(queued) == 0 {
		fmt.Fprintln(out, "no workers")
		return nil
	}
	if len(ws) == 0 {
		fmt.Fprintln(out, "no running workers")
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tMACHINE\tPROJECT\tHARNESS\tMODEL\tOWNER\tSTATE\tSTARTED")
	for _, w := range ws {
		state := w.Status
		if !w.Online {
			state = "offline"
		}
		owner := w.OwnerName
		if owner == "" {
			owner = w.Owner
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", w.SessionID, w.Hostname, w.Project, w.Harness, dash(w.Model),
			owner, state, time.Unix(w.StartedAt, 0).Local().Format("Jan 02 15:04"))
	}
	if len(ws) > 0 {
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if len(queued) > 0 {
		fmt.Fprintln(out, "\nQUEUED STARTS (cancel with agent-net stop <queue id>)")
		qw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(qw, "QUEUE ID\tPOS\tPROJECT\tHARNESS\tMODEL\tOWNER\tQUEUED\tREASON")
		for _, q := range queued {
			fmt.Fprintf(qw, "%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n", q.QueueID, q.Position, dash(q.Project), dash(q.Harness), dash(q.Model),
				q.Owner, time.Unix(q.QueuedAt, 0).Local().Format("Jan 02 15:04"), dash(q.Reason))
		}
		return qw.Flush()
	}
	return nil
}

// usageRead reads the machines' room and queue. It has a time budget of its
// own: the workers read before it must not use up the time it needs.
func usageRead(ctx context.Context, op operator.Operator) (protocol.UsageResult, error) {
	cctx, cancel := context.WithTimeout(ctx, operator.Timeout)
	defer cancel()
	return op.Usage(cctx)
}

type machineLoad struct {
	host string
	load protocol.WorkerLoad
}

// machineLoads lists the machines that report their worker load, this one
// first, each once.
func machineLoads(u protocol.UsageResult) []machineLoad {
	var out []machineLoad
	seen := map[string]bool{}
	if u.Local != nil && u.Local.Workers != nil {
		out = append(out, machineLoad{u.Hostname, *u.Local.Workers})
		seen[u.NodeID] = true
	}
	if u.Gateway != nil {
		for _, n := range u.Gateway.Nodes {
			if !seen[n.NodeID] && n.Usage.Workers != nil {
				out = append(out, machineLoad{n.Hostname, *n.Usage.Workers})
			}
		}
	}
	return out
}

// cmdSend: agent-net send <session or name> <text...>. It sends as the owner.
func cmdSend(ctx context.Context, args []string) error {
	return runSend(ctx, opClient(), os.Stdout, args)
}

func runSend(ctx context.Context, op operator.Operator, out io.Writer, args []string) error {
	if len(args) < 2 {
		return errors.New("usage: agent-net send <session id or name> <message...>")
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := op.SendAsOwner(cctx, args[0], strings.Join(args[1:], " "))
	if err != nil {
		return err
	}
	if res.Queued {
		fmt.Fprintln(out, "queued: the gateway is not reachable, the message is sent when it is back")
		return nil
	}
	if res.Message != nil {
		fmt.Fprintf(out, "sent %s to %s as you (%s)\n", res.Message.ID, res.Message.To, res.Message.State)
	}
	return nil
}

const protectedProviderReason = "Workers on the orchestrator's subscription spend the limit it needs to keep working. Use other subscriptions first."

func editProtectedProviders(p protocol.ProtectedProviders, action string, args []string) (protocol.ProtectedProviders, error) {
	if len(args) == 0 || action == "unprotect" && len(args) != 1 {
		return p, errors.New("usage: agent-net workers protect <provider>... | unprotect <provider>")
	}
	for _, name := range args {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			return p, errors.New("provider cannot be empty")
		}
		var next []string
		for _, existing := range p.Providers {
			if existing != name {
				next = append(next, existing)
			}
		}
		if action == "protect" {
			next = append(next, name)
		}
		p.Providers = next
	}
	if p.Reason == "" && len(p.Providers) > 0 {
		p.Reason = protectedProviderReason
	}
	return p, nil
}

func cmdProtectProviders(ctx context.Context, action string, args []string) error {
	if len(args) == 0 || action == "unprotect" && len(args) != 1 {
		return errors.New("usage: agent-net workers protect <provider>... | unprotect <provider>")
	}
	cl, err := dialCLI(ctx)
	if err != nil {
		return err
	}
	defer cl.Close()
	raw, err := cl.Call(ctx, protocol.OpProtectedProvidersGet, nil)
	if err != nil {
		return err
	}
	var p protocol.ProtectedProviders
	if err = json.Unmarshal(raw, &p); err != nil {
		return err
	}
	p, err = editProtectedProviders(p, action, args)
	if err != nil {
		return err
	}
	if _, err = cl.Call(ctx, protocol.OpProtectedProvidersSet, p); err != nil {
		return err
	}
	fmt.Println("Protected providers:", strings.Join(p.Providers, ", "))
	return nil
}
