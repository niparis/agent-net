# 0230 - Remove maturity

Date: 2026-12-16

Status: Approved by the owner (Wave 2B-3b, "more Hayek, less deep state").

## Decision

The five maturity levels (experimental, early, growing, mature, critical)
are gone. A level no longer picks defaults for tests, merge authority, the
worker sandbox or the deploy rule. Those rules are the network settings, and a
repo or agent may override any one of them. The `maturity` and
`maturity_note` charter fields are refused on writes. Stored rows stay in the
database and are never read. The settings recipe has no `by_maturity` values
and the settings snapshot carries no maturity facts.

The per-turn charter context no longer writes a `maturity ...` rules line. It
names a merge or deploy rule only when that rule needs an approval, because an
agent that merges or deploys without it goes around the owner's gate. A
worker's brief carries the owner's charter text only.

The retired `delivery.handback_check` setting (decision 0164) is removed. A
write of it is refused as an unknown key. Old change records keep their check
results.

## Consequences

Decision 0022 no longer sets defaults from a maturity level, and decision 0086
loses its two maturity fields. A repo that relied on `mature` or `critical`
for approvals now needs explicit `delivery.pipeline.merge.approver` and
`delivery.pipeline.deploy.approver` values. Shipped migrations are untouched.
