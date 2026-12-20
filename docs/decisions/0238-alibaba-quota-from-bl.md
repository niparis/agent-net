# 0238 - The alibaba token plan is read from bl, not quota-axi

Date: 2026-12-21
Status: Asked for by the owner on 2026-12-20, through the CTO: "can you get
agent net to read from bl ?".

## Problem

quota-axi 0.1.66 cannot read the Alibaba token plan. On the owner's machine it
reports `bl_usage_malformed_json` for the `alibaba` provider, so the worker
picker sees Alibaba as unknown even though `bl` is installed and signed in.

`bl usage token-plan --output json` prints the one monthly window itself:
`per1MonthPercentage` is the share used (0.742 is 74.2 percent) and
`per1MonthResetTime` is the reset in Unix milliseconds. An expired login exits
with code 3 and `Console session is not logged in`.

## Decision

The daemon reads the Alibaba token plan from bl in the same quota loop as
quota-axi, with a 20 second limit. One monthly window, id `included_usage`,
replaces whatever quota-axi says for alibaba, success or error. The percent
used is `per1MonthPercentage` times 100 and the reset is
`per1MonthResetTime` in seconds. Only stdout is read, so bl's update notices on
stderr are ignored.

bl is found like quota-axi: the login shell and process PATH, `~/.local/bin`,
the npm and version-manager bins, `/opt/homebrew/bin` and `/usr/local/bin`.
agent-net runs only `bl usage token-plan --output json`. It never signs bl in or
out, never changes its config and never asks for account identity. There is no
new setting.

A missing bl, exit code 3, another failed run, `hasQuotaData` false, a missing
percentage or JSON agent-net cannot read gives no bl reading. quota-axi's
alibaba entry then stays as it is. The daemon logs one line when the bl state
changes, not every 5 minutes.

## Consequences

Every other provider stays on quota-axi. Because the bl read sits in the same
run, a machine where quota-axi cannot make any reading still gets none; bl is
only consulted with a quota-axi reading. Reading bl on its own would need a
separate source and is not part of this decision.
