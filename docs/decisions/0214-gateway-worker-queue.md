# 0214 - Wait for worker room at the gateway

Date: 2026-12-12

The owner wants starts to use the available machine when a project is registered
on several machines. A wait in one daemon cannot move to another machine.

The gateway keeps waiting starts in SQLite, in arrival order. It stores the
request and caller before returning `queued #N`, without a host. Usage reports
and worker end reports wake the queue. Each waiting row goes through the
existing placement and model picker again, in arrival order. A row that cannot
fit waits while the drain tries the next row. Earlier rows keep priority only
on machines that have their project and harness. A continue keeps its original
machine. Stopping a waiting start
removes it after the existing owner check.

Without a fresh load report, a start waits for one. The gateway no longer
prefers the caller's machine in that case. A `NoQueue` launch asks the daemon to
return `NoRoom` if admission changes before launch. That start returns to its
original queue position. An old daemon can still queue the launch locally.

The daemon queue remains for compatibility and resumes. Removing it is the
next change. Admission checks and machine scoring stay with their current
owners. No gateway lock is held while calling a daemon or the database.

The existing `workers.queue_timeout` and `workers.caller_gone_grace` settings
apply to gateway waits too, at the project's effective values. A timeout or an
owner that stays offline ends the wait with the usual not-started notice. The
existing minute maintenance tick checks expiry even without usage reports.

An atomic count of waiting rows is loaded at startup and adjusted after each
insert or delete. An empty queue does not wake a drain or read the database
when a usage report arrives.
