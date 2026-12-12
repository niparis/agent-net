# 0214 - Where the owner's words come from, and how long they count

**Status:** Built

## What the owner said

On 2026-12-12 the owner said, through the chief of staff:

> thats a systematic problem where agent net effectively unintentionally conspires against me

and later, on how long his words count:

> owner words windo to 24 hours >> yes

## What we found

His typed words counted only from Claude Code and agy. What he typed in Codex, Pi or OpenCode, what he answered in a question box, and what he sent from the TUI or the command line to another session was refused. He had to say it again. A busy chat could also push out an approval after 20 later prompts.

## What we do

- A prompt he types in Codex, Pi or OpenCode counts, like one in Claude Code or agy.
- His answer in Claude Code's question box counts. Only his answer is kept, never the question.
- A message he sends as the owner counts for every session, not only the one he sent it to.
- Words count for 24 hours. A session keeps at most 500 prompts of 16 KB each.
- The words stay in memory only, on the machine and on the gateway. A worker's session is never recorded.

## What it costs

- OpenCode's prompt hook does not say who sent a prompt. A program that sends one through OpenCode's API is taken for the owner.
- An answer that picks an option is the option's label, which the agent wrote.
- One session can hold 8 MB of words in the worst case.

The limits of each source are listed in [security.md](../security.md).
