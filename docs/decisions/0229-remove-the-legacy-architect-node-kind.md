# 0229 - Remove the legacy architect node kind

The architect node kind was a precursor to the typed agent record. It had zero nodes in production, and every remaining use was a special case on `agents.role='architect'`.

The kind is gone. A bare name resolves to the CTO, a component, or an agent. Node add creates an ordinary agent identity and node remove tombstones it. A charter written on a bare agent name goes to the agent level when the typed graph is on. The Graph shows repos and agents by their typed refs, and the TUI labels an agent as `agent`.

The shipped schema and its trigger text still name the role; they are not rewritten (B5). No migration is needed because no production row has the role.
