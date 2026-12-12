# 0212 - Remove nudge pauses and the nudge firing log

**Status:** Built

## What the owner said

On 2026-12-12 the owner said, through the CTO:

> idle check is the only thing that matter sindeed

## What we found

An audit found that nobody used the nudge pause tools or the nudge stats tool. The touch call that marked a nudge followed was slow: 28 calls in 7 days, and the worst took 151.7 s. Idle check fired 178 times in 7 days.

## What we do

- Remove the chief of staff nudge pauses: `agent_nudge_pause`, `agent_nudge_resume`, `agent_nudge_pauses_find` and the owner undo of a pause.
- Remove the nudge firing log: `agent_nudge_stats`, the TUI Settings "Nudges" section, and the touch call from the daemon.
- A new migration, version 263, drops the `nudge_pauses` and `nudge_fires` tables. Nothing read them.
- Idle check stays as it is.

## Not done

Every other automatic message keeps sending as before. Its pause check is gone too, so none of them can be paused. The earlier migrations and the baseline schema still name the two tables. They must, because shipped migrations never change.

Decisions [0131](0131-chief-nudge-pauses.md) and [0134](0134-nudge-firing-log.md) are superseded by this one.
