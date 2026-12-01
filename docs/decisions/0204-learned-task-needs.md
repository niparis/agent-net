# 0204 - Delete the browser routing rules

Date: 2026-12-01

Status: proposed. Plan only. agent-net is in a feature freeze, and the owner
has not granted an exception for this work.

The owner asked, through the CTO: "how do we fix that in agent net to have less
deterministic code", then "send that to agent net". A first draft of this
decision added about 800 lines; he answered "the goal is to reduce the amount
of deterministic code". This version only deletes.

## What went wrong

On 2026-12-01 the uadd3 lead started 5 workers. Every Claude profile was left
out with "cannot run a browser here". Two pieces of fixed code did this:

- `lintBrowserWords` (`internal/protocol/brief_lint.go:62`) is a word list.
  "Godot --headless" and "User screenshot" in a done line match it, so
  `BriefNeedsBrowser` said the task needs a browser. None of the 5 did.
- `browserCannot` (`internal/protocol/browser_need.go`) says Claude on macOS
  cannot run a browser. It was written on 2026-11-18. Decision 0197 (v0.5.171)
  then gave every Claude worker local binding, unix sockets and all Mach
  lookups, and nobody measured again, so the fact went stale.

## Decision

Delete the browser routing. The picker no longer guesses what a task needs or
what a harness can do with a browser. Every harness stays a candidate.

If a worker cannot run a check its brief asks for, it says so in its hand-back,
as it does today for any blocked step, and its caller decides what to do (run
the check itself after the hand-back, or start the task on another harness).
The worker's own report is the measurement; no table has to be kept true.

## What goes

| File | Lines |
|---|---|
| `internal/protocol/browser_need.go` (`BriefNeedsBrowser`, `browserCannot`, `HarnessRunsBrowser`, `BrowserFlag`) | 55 |
| `internal/protocol/browser_need_test.go` | 43 |
| `internal/gateway/workers.go` (`filterBrowserCandidates`, its call and note, the browser brief flag) | about 45 |
| `internal/gateway/browser_pick_test.go` | 97 |
| `lintBrowserWords` in `brief_lint.go` | the browser words leave the sandbox advisory; `docker` and `podman` stay if the advisory stays |

About 240 lines removed, none added. One worker, one change. Docs: the
reference.md lines on browser routing go with it.

## Risk

A browser task can land on a harness that truly cannot run a browser. It then
fails that one check and says so; the caller reruns it elsewhere. Before, the
stale rule cost every Claude profile on every task that mentioned a screenshot.
