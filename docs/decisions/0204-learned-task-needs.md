# 0204 - Task needs from the judge, worker abilities from real runs

Date: 2026-12-01

Status: proposed. Plan only. agent-net is in a feature freeze, and the owner
has not granted an exception for this work.

The owner asked, through the CTO: "how do we fix that in agent net to have less
deterministic code", then "send that to agent net".

## What went wrong

On 2026-12-01 the uadd3 lead started 5 workers. Every Claude profile was left
out with "cannot run a browser here". Two pieces of fixed code did this:

- `lintBrowserWords` (`internal/protocol/brief_lint.go:62`) is a word list.
  "Godot --headless" and "User screenshot" in a done line match it, so
  `BriefNeedsBrowser` said the task needs a browser. None of the 5 did.
- `browserCannot` (`internal/protocol/browser_need.go`) says Claude on macOS
  cannot run a browser. It was written on 2026-11-18 from about 45 old friction
  reports. Decision 0197 (v0.5.171) then gave every Claude worker local
  binding, unix sockets and all Mach lookups. Nobody measured again, so the
  fact went stale and still drives every pick.

A word list guesses what a task needs. A hand-written table guesses what a
worker can do. Both are wrong in quiet ways, and nothing tells us when.

## Decisions

1. **The judge says what a task needs.** The difficulty judge already reads
   every brief before a pick. It also returns `needs`: a list of named needs
   (`browser`, `gpu`, `docker`, `device` to start; the list can grow), each with
   the brief line that shows it. A need with no quoted line is dropped. The
   picker reads `needs` from the assessment. `BriefNeedsBrowser` and its word
   list stop deciding routing.
2. **Real runs say what a worker can do.** A hand-back reports, for each need
   in its brief, whether that check ran, passed or failed, with the error. The
   gateway keeps one record per harness, OS and need: runs, passes, last error,
   last time. The picker uses it as it uses success rates: a pairing that keeps
   failing a need ranks lower for tasks with that need.
3. **No record means try it.** A harness, OS and need with no record is never
   left out. A wrong guess cannot lock a harness out, and a sandbox change shows
   up on the next real run. `browserCannot` and `HarnessRunsBrowser` go.
4. **The brief lint stays as advice only.** The sandbox advisory in
   `brief_lint.go` may keep warning the caller. It never filters candidates.
   Recommendation: keep it one release, then drop it if the judge's needs agree.

## Tasks

| Part | What | Depends on | Size | Ships alone |
|---|---|---|---|---|
| A | Judge returns `needs` with quotes; stored on the worker assessment; shown in the start note. Routing unchanged. | none | ~250 lines, judge prompt, assessment type, one migration-free field in the stored JSON, tests | yes, changes no behaviour |
| B | Hand-back reports a result per need (`needs_checked`: need, ran, passed, error); the gateway stores harness x OS x need counts in one table (one append-only migration). | none | ~350 lines, protocol field, handback, gateway table, tests | yes, records only |
| C | Picker reads `needs` from A and the records from B: no record = allowed; a failing record lowers the rank like a low success rate. Remove `browserCannot`, `HarnessRunsBrowser`, `filterBrowserCandidates` and the routing use of `BriefNeedsBrowser`. | A, B | ~200 lines added, ~150 removed, picker tests | yes |
| D | Docs: reference.md (needs, records), security.md if the hand-back field is new input, decision status. | C | docs only | with C |

Parts A and B share no code and can run as two workers in parallel. C needs
both and goes to one worker after them. D goes with C.

## First shippable cut

Part A alone. It changes no routing: the start note shows "judge: needs browser
(line: ...)" next to the current word-list result. One week of picks then shows
how often the two disagree before anything depends on the judge. If the owner
wants the uadd3 problem gone sooner, a one-line interim is to drop the darwin
entry from `browserCannot` after one measured Claude-on-Mac browser run; that
needs his words naming the harness and machine for the test start.

## Risks

- The judge can miss a need. With rule 3 a miss only means a worker without
  the ability gets the task once; its hand-back then records the failure.
- A need record can lag a fix by one run. That is the price of measuring
  instead of declaring.
- The judge prompt grows. Its input limits (`judgeTaskLimit` 4000) do not
  change; only its reply gains a short list.
