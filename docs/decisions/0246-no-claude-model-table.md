# 0246 - No Claude model table

Date: 2026-12-24
Status: Accepted. Replaces the Claude part of [0023](0023-model-lists-for-every-harness.md)
and the context-window table of the Claude adapter.

## Problem

agent-net kept a fixed list of Claude model names and aliases, a table of
context windows by model family, and a table of vendor prefixes for prices. A
new Claude model meant a code change in each table. The owner asked to stop
writing these lists down.

## Decision

- **Claude names pass through.** agent-net keeps no list of Claude names and no
  alias map. A Claude start sends the model name to Claude Code as given, so
  `opus`, `haiku` or a full id that agent-net has never seen all reach the
  launch unchanged. Claude Code checks the name and reports its own error.
  Claude has no model list, so a Claude profile is not checked against one.
- **One context window.** Every Claude model has the window `1_000_000` tokens
  (`protocol.DefaultContextLimit`). The prefix table is gone. A model with a
  smaller window shows a lower percentage than it uses and compacts later than
  its window fills.
- **Prices match by name.** A model's price is found by its name after the
  vendor prefix. No table says which vendor makes a model. When two vendors list
  the same name, the first id in sorted order wins.
- **Scores stay.** `scores.json` and the CTO's overrides are data the owner
  chose. They are not changed here.

## Consequences

- Adding a Claude model needs no code change.
- The Claude model list on the TUI and in profiles is empty. A Claude model is
  typed as a name.
- The CTO's default Claude model is the `opus` alias, which Claude Code resolves.
- The context window of a 200k model is wrong until the window comes from a
  price feed. OpenRouter's `context_length` is the next source. Adding it needs a
  migration for `model_prices` and a regenerated sqlc package.
