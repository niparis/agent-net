# 0241 - A stale OpenCode service is logged, never blocks reconcile, and leaves the picker

Date: 2026-12-23
Status: Accepted. Refines decision 0240.

## Problem

Decision 0240 refreshes a stale shared OpenCode service when nothing uses it.
Two machines showed what that left out:

- A busy stale service made every refresh return an error. The owner-session
  reconcile treated that error as "stop here", so owner sessions never had their
  status checked. Nothing logged why.
- A machine with a stale, busy service still reported OpenCode as installed. The
  picker kept choosing it, and every OpenCode worker start bounced.
- An old server whose executable is gone, and that answers no read, counted as
  busy for good, because a failed read was one of the busy checks.
- The installed version text is "opencode v2.5.1". The service reports
  "2.5.1". Compared as plain text, every service looked stale after every
  restart. Each restart gave the service a new pid, so the once-per-pid guard of
  decision 0240 never held, and M2Max restarted its service every 15 seconds.

## Decision

The refresh is a side step of the owner-session reconcile. The reconcile goes on
whatever the refresh returns.

The daemon logs `opencode.service.stale` with the service, the reason and the
check that holds it: `session <id>`, `worker <id>`, `client pid <n>` or
`running turn <id>`, plus `read error` when the service answered nothing. It logs
once for each service identity and stale reason, and again when either changes.
A failed restart is logged the same way as `opencode.service.restart_failed`.

A failed read no longer blocks a restart by itself. A session, a worker, an
attached client or a running turn still does. With none of them, a stale service
that cannot answer is restarted. The restart line says `read_error=true` when
that was so.

While the service is stale and either in use or unable to restart, the daemon
leaves opencode out of the harnesses it reports to the gateway, in the hello and
in `node.harnesses`. The picker then sends OpenCode workers to another machine.
The daemon's own inventory keeps opencode, so version and path lookups still
work. The daemon reports opencode again, with a new report, once the service is
fresh or restarted.

Versions are compared by the major.minor.patch inside the text, so
"opencode v2.5.1" equals "2.5.1". A prerelease or build suffix is not compared.
A text with no such number never counts as different.

A stale reason restarts the service once an hour at most, whatever the pid. The
daemon remembers the time of the last restart for each reason. When the same
reason shows again within the hour, it does not restart, logs
`opencode.service.restart_skipped` once, leaves opencode out of its reports and
returns an error that says so. A different reason restarts at once. This is a
second guard under the version fix: any other reason that a restart does not
clear can repeat once an hour and no more.

## Consequence

The gateway cannot tell a machine without OpenCode from a machine that leaves
it out. A start that names OpenCode on that machine says "not installed". The
daemon log has the real reason.
