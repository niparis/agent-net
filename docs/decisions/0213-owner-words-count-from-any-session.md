# 0213 - The owner's words count from any session

**Status:** Built

## What the owner said

On 2026-12-12 the owner said, through the chief of staff:

> thats a systematic problem where agent net effectively unintentionally conspires against me

## What we found

There were two checks of the owner's words. A worker start looked in every session on every machine. Every gate on the CTO's path looked only in the CTO's own chat. So an approval given to the chief of staff, a lead or a merger never counted there. An owner approval step could be completed only through the CTO.

## What we do

- There is one check. It is the one a worker start runs: the caller's session, then every session of its machine, then the gateway's store of what the owner typed on every machine, and every message the owner sent in person, to any session (decision [0215](0215-owner-words-sources-and-window.md)).
- Every gate that took the CTO's `owner_words` uses it. The second check is removed. This replaces the "typed in the CTO chat" rule of decision [0165](0165-cto-owner-words-are-approval.md). The rest of 0165 stands.
- `agent_step_report` takes `owner_words` on an approval step that the owner or a delegate decides. Any session that is not a worker may report it. The gateway looks the quote up in its own record. The evidence says `by` owner, `reported_by` the session, and `owner_words_session` where the words were typed. The words are not stored.
- A review, a test or a merge never takes `owner_words`.
- `delivery_owner_answer` stays. It is still the only way to complete an `@owner` step that is not an approval.

## What it costs

A quote is not tied to the action it approved. Words typed to one session about one thing can be quoted at another gate while the window lasts. The quote must still be words the owner typed.
