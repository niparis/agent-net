# 0213 - Wait for worker room at the gateway

Date: 2026-12-12

The owner wants starts to use the available machine when a project is registered
on several machines. A wait in one daemon cannot move to another machine.

The gateway keeps waiting starts in SQLite, in arrival order. It stores the
request and caller before returning `queued #N`, without a host. Usage reports
and worker end reports wake the queue. The head goes through the existing
placement and model picker again. The gateway stops draining when the head
cannot fit. A continue keeps its original machine. Stopping a waiting start
removes it after the existing owner check.

Without a fresh load report, a start waits for one. The gateway no longer
prefers the caller's machine in that case. A `NoQueue` launch asks the daemon to
return `NoRoom` if admission changes before launch. That start returns to its
original queue position. An old daemon can still queue the launch locally.

The daemon queue remains for compatibility and resumes. Removing it is the
next change. Admission checks and machine scoring stay with their current
owners. No gateway lock is held while calling a daemon or the database.
