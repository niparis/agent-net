package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/ptyproxy"
	"github.com/niparis/agent-net/internal/redact"
)

// Enter a session (decisions 0032 and 0043). The daemon opens a Herdr pane or
// returns a terminal handover plan. The TUI builds no command of its own.

// enterMsg is the daemon's answer to session_enter.
type enterMsg struct {
	id   string
	name string
	plan protocol.EnterPlan
	err  error
}

// enterDoneMsg is the end of the entered command.
type enterDoneMsg struct {
	id           string
	name         string
	host         string // the machine the session runs on, from the plan
	err          error
	fallback     string // the manual way, when the plan uses ssh
	target       string // the ssh target of the plan, or ""
	output       string // the last lines the command printed, when it failed
	ctoNotice    string
	reportOutput string
	reportErr    string
	reportName   string
	reportHost   string
	argv         []string
	harness      string
}

// startEnter asks how to enter the selected session.
func (m Model) startEnter() (Model, tea.Cmd) {
	return m.startEnterID(m.selected)
}

// startEnterID asks how to enter one session, for a row that is not the table
// selection (the Inbox opens the session a held request belongs to).
func (m Model) startEnterID(id string) (Model, tea.Cmd) {
	a, ok := m.agentByID(id)
	switch {
	case !ok:
		m.fail("Nothing is selected: pick a session first.")
		return m, nil
	case protocol.IsOwner(a.Harness):
		m.fail("That is you, not a session.")
		return m, nil
	case a.Harness == "bot":
		m.tab = messagesTab
		m.focus = focusFeed
		m.filter = a.SessionID
		m.input.SetValue(m.filter)
		m.rebuildConversations()
		return m, m.conversationCmd("", true)
	case a.Harness == "cto":
		return m.openCTO(a.SessionID)
	}
	if !a.Online {
		if a.Harness != "claude" && a.Harness != "pi" && a.Harness != "opencode" && a.Harness != "codex" && a.Harness != "agy" {
			m.fail("This harness cannot resume here. Open its conversation in the harness directly.")
			return m, nil
		}
		if m.now().Sub(time.Unix(a.LastSeen, 0)) > time.Hour {
			m.resumeConfirm = &a
			return m, nil
		}
		return m.resumeOwnerSession(a)
	}
	name := sanitize(dashIfEmpty(a.Profile.Name)) + " (" + sanitize(a.Hostname) + ")"
	m.say("Looking up how to enter " + name + "...")
	return m, m.enterCmd(a.SessionID, name)
}

type resumeMsg struct {
	res  protocol.StartedSession
	err  error
	name string
}

func (m Model) resumeOwnerSession(a protocol.AgentView) (Model, tea.Cmd) {
	return m.resumeCmd(a, false)
}

// resumeCmd resumes an offline session, or with moveToBackground ends the
// terminal client of a live one and resumes it as a background job.
func (m Model) resumeCmd(a protocol.AgentView, moveToBackground bool) (Model, tea.Cmd) {
	name := sanitize(dashIfEmpty(a.Profile.Name)) + " (" + sanitize(a.Hostname) + ")"
	if moveToBackground {
		m.say("Moving " + name + " to the background...")
	} else {
		m.say("Resuming " + name + "...")
	}
	src := m.src
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		res, err := src.SessionResume(ctx, protocol.SessionResumeRequest{SessionID: a.SessionID, NodeID: a.NodeID, HerdrSocket: m.herdrSocket, HerdrPaneID: m.herdrPaneID, MoveToBackground: moveToBackground})
		for err == nil && res.Status == "starting" {
			select {
			case <-ctx.Done():
				return resumeMsg{err: ctx.Err(), name: name}
			case <-time.After(100 * time.Millisecond):
			}
			res, err = src.SessionStartGet(ctx, res.ID)
		}
		return resumeMsg{res: res, err: err, name: name}
	}
}

func (m Model) onResume(r resumeMsg) (Model, tea.Cmd) {
	if r.err != nil {
		m.failErr(r.err, "Cannot resume: "+explain(r.err))
		return m, nil
	}
	if r.res.Status == "started" && r.res.EnterPlan != nil && r.res.SessionID == "" {
		return m.onEnter(enterMsg{name: r.name, plan: *r.res.EnterPlan})
	}
	if r.res.Status != "started" || r.res.SessionID == "" {
		m.fail(firstNonEmpty(sanitize(r.res.Error), "The session did not resume."))
		return m, nil
	}
	if r.res.EnterPlan != nil && r.res.EnterPlan.OpenedHerdr {
		m.say(sanitize(r.res.EnterPlan.Note))
		return m, nil
	}
	if r.res.EnterPlan != nil && len(r.res.EnterPlan.Argv) == 0 {
		m.fail(sanitize(firstNonEmpty(r.res.EnterPlan.Note, "The session resumed but could not be opened.")))
		return m, nil
	}
	return m, m.enterCmd(r.res.SessionID, r.name)
}

func (m Model) enterCmd(id, name string) tea.Cmd {
	return m.enterCmdWithin(id, name, 30*time.Second)
}

// enterCmdWithin asks session_enter for the plan, and gives up after timeout.
func (m Model) enterCmdWithin(id, name string, timeout time.Duration) tea.Cmd {
	src, hsock, hpane := m.src, m.herdrSocket, m.herdrPaneID
	logName, logHost, logHarness := name, "", ""
	if a, ok := m.agentByID(id); ok {
		logName, logHost, logHarness = firstNonEmpty(a.Profile.Name, name), a.Hostname, a.Harness
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		plan, err := src.SessionEnter(ctx, protocol.EnterRequest{SessionID: id, HerdrSocket: hsock, HerdrPaneID: hpane, LogName: logName, LogHost: logHost, LogHarness: logHarness})
		return enterMsg{id: id, name: name, plan: plan, err: err}
	}
}

// onEnter runs the plan, or says why there is none.
func (m Model) onEnter(r enterMsg) (Model, tea.Cmd) {
	if r.err == nil && r.plan.MoveToBackground {
		if a, ok := m.agentByID(r.id); ok {
			m.moveConfirm = &a
			return m, nil
		}
	}
	if r.err == nil && r.plan.OpenedHerdr {
		m.say(sanitize(r.plan.Note))
		return m, nil
	}
	switch {
	case r.err != nil:
		m.showFail(enterFailure(r.name, r.err))
		return m, nil
	case len(r.plan.Argv) == 0:
		m.say(sanitize(firstNonEmpty(r.plan.Note, "Cannot enter "+r.name+" from here.")))
		return m, nil
	}
	cmd := enterCommand(r.plan)
	m.enterNote = r.plan.Note
	run := m.execProcess
	if run == nil {
		run = tea.Exec
	}
	name := r.name
	fallback, target := r.plan.Fallback, sshTarget(r.plan.Argv)
	proxy := ptyproxy.New(cmd)
	proxy.Name = name
	proxy.Title = name + " - ctrl+] to come back"
	host := r.plan.Host
	harness := ""
	if a, ok := m.agentByID(r.id); ok {
		harness = a.Harness
	}
	secrets := []string{os.Getenv("AGENT_NET_CODEX_TOKEN"), os.Getenv("OPENCODE_SERVER_PASSWORD")}
	for _, value := range r.plan.Env {
		secrets = append(secrets, value)
	}
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	mask := func(text string) string {
		for _, value := range secrets {
			if value != "" {
				text = strings.ReplaceAll(text, value, redact.Mask)
			}
		}
		return redact.Secrets(text)
	}
	argv := make([]string, len(r.plan.Argv))
	for i, arg := range r.plan.Argv {
		argv[i] = mask(arg)
	}
	// Only the CTO's conversation says it was closed. The owner should read
	// that in place of the usual "Back from" line.
	ctoNotice := ""
	if strings.HasPrefix(r.plan.Note, "The CTO's Claude conversation was closed") {
		ctoNotice = r.plan.Note
	}
	return m, run(proxy, func(err error) tea.Msg {
		done := enterDoneMsg{id: r.id, name: name, host: host, err: err, fallback: fallback, target: target, ctoNotice: ctoNotice, argv: argv, harness: harness}
		if err != nil {
			done.reportErr = mask(err.Error())
			done.reportName = mask(name)
			done.reportHost = mask(host)
			done.output = proxy.LastLines(2)
			done.reportOutput = mask(done.output)
		}
		return done
	})
}

// enterFailure is the reason the owner reads. An open that ran past its
// deadline says so, and says it may still finish, instead of ending silently.
func enterFailure(name string, err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "Opening " + name + " timed out: context deadline exceeded. It may still open; press Enter to try again."
	}
	return "Cannot enter " + name + ": " + explain(err)
}

// onEnterDone is the return from the session.
func (m Model) onEnterDone(r enterDoneMsg) (Model, tea.Cmd) {
	if r.err != nil {
		m.reportEnterFailure(r)
	}
	switch {
	case r.err == nil && r.ctoNotice != "":
		m.say(sanitize(r.ctoNotice))
	case r.err == nil:
		if hint := strings.TrimSpace(herdrFallbackSuffix(m.enterNote)); hint != "" {
			m.say(hint)
		} else {
			m.say("Back from " + r.name + ".")
		}
	case r.fallback != "" && exitCodeOf(r.err) == 255:
		// ssh could not connect or log in. The command to run on the other
		// machine is more useful than the exit status.
		target := firstNonEmpty(sanitize(r.target), "the other machine")
		m.showFail("Could not ssh to " + target + ". Set enter_ssh_hosts in node.json, or " + lowerFirst(sanitize(r.fallback)) + herdrFallbackSuffix(m.enterNote))
	default:
		// The note holds the way back and the usual cause (herdr: an attach is
		// already open), which the screen of the entered command hid. The
		// command's own last lines say why it failed; the TUI took their screen
		// away, so repeat them here.
		m.showFail("Left " + r.name + ": " + exitReason(r.err, r.output) + noteSuffix(m.enterNote))
	}
	if !m.fetching {
		m.fetching = true
		return m, m.fetchCmd()
	}
	return m, nil
}

// enterFailureReporter is implemented by the daemon client. The command ran in
// the owner's terminal, so the daemon has no other way to learn why it failed.
type enterFailureReporter interface {
	ReportEnterFailure(protocol.EnterFailure)
}

// reportEnterFailure gives the daemon the command's own reason, so the lead
// can read it with agent_machine_log.
func (m Model) reportEnterFailure(r enterDoneMsg) {
	rep, ok := m.src.(enterFailureReporter)
	if !ok {
		return
	}
	rep.ReportEnterFailure(protocol.EnterFailure{
		SessionID: r.id,
		Name:      r.reportName,
		Harness:   r.harness,
		Argv:      r.argv,
		ExitCode:  exitCodeOf(r.err),
		Host:      r.reportHost,
		Err:       r.reportErr,
		Output:    r.reportOutput,
	})
}

// exitReason is why the entered command ended. What it printed last comes
// first when there is anything, then the exit status. A command that failed
// without printing keeps the plain exit status.
func exitReason(err error, output string) string {
	status := explain(err)
	if output = sanitize(strings.TrimSpace(output)); output != "" {
		return output + " (" + status + ")"
	}
	return status
}

func herdrFallbackSuffix(note string) string {
	if i := strings.Index(note, "Herdr was not found"); i >= 0 {
		return " " + sanitize(note[i:])
	}
	return ""
}

// sshTarget is the target of an ssh plan, or "" for another plan.
func sshTarget(argv []string) string {
	if len(argv) == 0 || filepath.Base(argv[0]) != "ssh" {
		return ""
	}
	for i, a := range argv {
		if a == "--" && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

// exitCodeOf is the exit status of a finished command, or -1.
func exitCodeOf(err error) int {
	var e interface{ ExitCode() int }
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	return -1
}

// lowerFirst makes the daemon's "On <host> run: ..." fit after "or ".
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func noteSuffix(n string) string {
	if n == "" {
		return ""
	}
	return ". " + sanitize(n)
}

// enterCommand turns a plan into the command to run on this terminal.
func enterCommand(p protocol.EnterPlan) *osexec.Cmd {
	cmd := osexec.Command(p.Argv[0], p.Argv[1:]...)
	cmd.Dir = p.Dir
	if len(p.Env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range p.Env {
			cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
		}
	}
	return cmd
}
