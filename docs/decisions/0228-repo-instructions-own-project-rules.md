# 0228 - Repo instructions own project rules

Date: 2026-12-15
Status: Accepted by the owner
Supersedes: [0147](0147-project-bar.md)

## Decision

Use each repo's AGENTS.md as the single source of project rules.
Remove the duplicate Project Bar store API, tools, brief and charter
injection, delivery task injection and TUI card section.

Remove the unused CTO placement memory tool. Project placement uses
projects_layout and the owner's current instructions.

Leave the shipped database tables in place and unused. Do not rewrite
migrations or delete stored rows as part of this change.
