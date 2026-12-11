# 0205: The org is a three-level pyramid, read from one place

Status: approved by the owner on 2026-12-09 ("can you tell agent net lead to finally unfuck the org syustenm"; "bloody hell it's just a pyramid with 3 levels"; "it needs to be fucking simple").

## Problem

Until now at least eight places worked out "who is this session's lead" on their own: the lead pin, the Agent a new session joins, the Sessions tree, the turn text, the hook read and team addresses, the lead redirect, the CTO send gate, and the org card. They read different inputs (teams, reports_to edges, lead-level grants, the raw pin) and disagreed. A member was told "led by CTO" while the tree put it under its repo lead; a repo lead under the CTO could not message the CTO; members were told to merge.

## The rule

The Sessions tree is the org. One function, `LeadOf(session)`, gives every session's lead, and every other part reads it.

- **Level 1:** the CTO and the chief of staff.
- **Level 2:** the lead session of each repo. `LeadOf` is the CTO. A session that is in no repo is also at level 2.
- **Level 3:** every other session of a repo (members, the merger). `LeadOf` is that repo's lead session. A worker sits under the session that started it, except that a member's worker sits under the member's repo lead, so workers stay at the bottom and the member stays its caller.

What reads `LeadOf`, and nothing else:

- the turn text ("your lead is ...") and the merge line: the lead and the merger merge; a level 3 session hands its branch to its lead;
- who may start a message to the CTO: level 2 sessions and the chief;
- where a message to a level 3 session from outside its repo is redirected: its lead;
- where owner questions go: level 3 to its lead, level 2 to the chief of staff;
- who may give orders: a session's lead;
- `repo:X` addresses: X's lead session;
- the org card, the TUI flags and session reads.

Teams and `reports_to` edges no longer affect any of this. Their data stays in the database as a label on the Graph. Nothing is deleted; deleting team data needs the owner's yes.

No new setting and no new term. If a change seems to need one, stop and ask.

## Done means

What the owner sees on the Sessions screen is what every session is told and how every message is routed. A test builds fixture orgs (a solo repo, a repo with a merger and members, workers, a session in no repo, the chief) and checks, for every session, that the tree parent, the turn-text lead, the routing target, the hook read, the CTO gate and the org card agree. No part ships unless that test passes.

## Parts

- T0: a session whose tree parent is the CTO may start messages to the CTO.
- T1: `LeadOf`, and who talks to whom reads it. Delete the lead-level bases, the team asks_to and lead_merges paths, and the separate lead-session lookups.
- T2: the tree itself shrinks to the three rules. Delete team-owner parents, the cross-repo lead guess and reports_to edges as parents.
- T3: what sessions and the owner see reads it (turn text, merge line, org card, TUI place, flags). Delete the team lines and guesses.
- T4: the agreement test above.
- T5: the tree self-check alerts the agent-net lead and the CTO view about same-name records, an offline lead pin while a live owner-used member exists, a pin on an Agent that leads nothing, and a worker under a replaced caller.
- T6: when a repo's lead pin is offline, a new session there becomes the lead once the owner types in it, or when agent-net started it as that lead's start, restart or resume. Every lead move is logged with who, why and from where.

Each hand-back lists the lines deleted next to the lines added.

## Part 2: the turn text

The owner approved the turn text in this shape, and asked that it is sent at session start, after a compaction, and when it changes, not on every turn:

```
[agent-net] You lead repo agent-net. Your lead: the CTO. Owner questions go to the chief of staff.
[agent-net] Your charter for agent-net, from agent-net:
Charter: purpose: ... | maturity: ... | refuses: ... | escalate: ...
Work mode: ...
Steps: maturity growing: run the suite; ...; @merger owns merge for your project.
Neighbours: you depend on chief-of-staff, uadd3; dotfiles, tenebrae depend on you; judge requests from consumers by the charter.
[agent-net] Your notes (8): a, b, c, d, e, .... Read one with agent_notes_find; save one with agent_note_write.
```

- The place line comes first and is one line.
- The charter comes once. The session's Agent chain (global, team, repo, agent) is the one charter line; the separate "Your agent charter" block is gone, except for a session with no repo node (the CTO).
- The team no longer adds "escalate: ask the team lead" by default: it contradicts the pyramid. Values the owner set on a team stay.
- Neighbours are names only. Their accepts and refuses lines and the decide rule are gone from the turn text. Worker briefs keep the neighbour lines.
- The notes line lists the 5 most used of the session's own notes and the count. Owner-wide notes, mostly findings about other projects, are found with `agent_notes_find`.
- A worker's turns carry only its caller line. Its brief holds the charter.
- The Claude Code hook already sends the charter at start, after a compaction and on a change. The notes line now follows the same rule and is sent whole.

