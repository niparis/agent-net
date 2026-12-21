# 0240 - Refresh idle OpenCode services and stop marked dead-server clients

Date: 2026-12-21
Status: Accepted.

## Problem

An OpenCode service can outlive its installed executable and plugin. A terminal
client can keep retrying a dead server long after the session that launched it.

## Decision

Check the shared service before worker starts and during OpenCode reconciliation.
Identify a single same-user service process by its command and state directory.
Compare its executable path and reported version with the installed binary.
Treat a plugin file written after the process started as stale too. This uses
file time because an already running service cannot report its loaded plugin
hash. An identical rewrite may therefore request a harmless deferred refresh.

Defer refresh while any OpenCode session, worker, attached client or turn is
live. Unknown turn state also defers refresh. Read those facts again before
calling OpenCode's own service restart command. Never signal an inferred server
PID. Record the restarted identity to avoid repeating a successful restart while
its replacement becomes visible. Worker errors name the service and reason.
Workers continue to use their private servers as described in decision 0019.

Extend decision 0239's hourly sweep with one additional ownership rule. A marked
OpenCode client whose numeric loopback server refuses connections for over an
hour of observations can be stopped without a recorded session end. It need not
be reparented to init: a terminal shell may still hold it. Reuse the existing
user, identity, refusal and signal escalation checks. Recheck its marker, target
address and port absence before each signal. An uncertain connection result,
returning listener or daemon restart resets the observation interval. An
unmarked client is never selected by this rule.
