# 0224 - Keep herdr current

Date: 2026-12-14

The owner could not open sessions on one machine. Its herdr was older than
agent-net's herdr server there, so herdr refused every call.

The server had been started by a newer herdr. Later, Enter on another machine
ran `herdr --remote` with an older herdr. herdr 0.8.0 found no 0.8.0 on the
remote machine, asked to install it, with yes as the default, and overwrote the
newer binary. It checked only the default herdr session for a running server,
so it did not see agent-net's server.

agent-net installed herdr only when it was missing and never upgraded it. Two
rules now apply.

1. The daemon runs herdr's official installer when the herdr it runs is older
   than agent-net's own server, or than the herdr of the machine at the other
   end of an Enter. The two machines tell each other their versions in the
   Enter request and answer. Among the copies installed, it runs the newest.
2. It never runs `herdr --remote` with a client older than the other machine's
   herdr. It says which herdr to update instead.

The install runs unattended. The owner approved that, with a retry limit, on
2026-12-14. A run that fails, or that leaves herdr older than wanted because
the newest release is not new enough, is not repeated at once: the daemon
waits 10 minutes, then double each time up to 6 hours. The wait is kept in
memory and a successful install resets it. Without it, each Enter would
download the installer and wait for it again.

Versions are compared only when two parts that must work together meet. There
is no timer, no check of herdr.dev on its own and no network-wide newest
version: only the two ends of a connection have to agree.

We did not turn off herdr's install prompt: herdr has no setting for it. We
did not fall back to ssh (decision 0046).
