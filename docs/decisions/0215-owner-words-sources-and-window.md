# 0215 - Where the owner's words come from, and how long they count

**Status:** Built

## What the owner said

On 2026-12-12 the owner said, through the chief of staff:

> thats a systematic problem where agent net effectively unintentionally conspires against me

and later, on how long his words count:

> owner words windo to 24 hours >> yes

## What we found

His typed words counted only from Claude Code and agy. What he typed in Codex, Pi or OpenCode, what he answered in a question box, and what he sent from the TUI or the command line to another session was refused. He had to say it again. A busy chat could also push out an approval after 20 later prompts.

## What we do

- A prompt he types in Codex counts, like one in Claude Code or agy.
- His answer in Claude Code's question box counts. Only his answer is kept, never the question. A picked option label counts only for a quote of the whole label, because the agent wrote it. Text he types there counts in part too.
- Pi and OpenCode prompts do not count. Neither gives a signal that tells his typing from a program's prompt.
- A message he sends as the owner counts for every session, not only the one he sent it to.
- Words count for 24 hours. A session keeps at most 500 prompts of 16 KB each.
- The words stay in memory only, on the machine and on the gateway. A worker's session is never recorded.

## What it costs

- What he types in Pi or OpenCode does not count. He quotes it in another session, or sends it as a message from the TUI.
- An answer that picks an option is the option's label, which the agent wrote. He vouches for the whole label, not for words inside it.
- One session can hold 8 MB of words in the worst case.

The limits of each source are listed in [security.md](../security.md).
