# 0206 - A stop of an OpenCode session stays

**Status:** Built

## What the owner saw

After the owner stopped an OpenCode session, it came back online within minutes. No client or pane ran in its folder.

## Why

OpenCode runs one shared service that hosts every session. A stop cannot unload a session from it, so the session stays loaded and its plugin stays connected. The gateway holds a closed session offline until the session reports a turn that is newer than the close.

The daemon itself started such turns. Its idle and fill compaction picked every idle OpenCode session it holds, stopped or not. A compaction is a turn, so it counted as use and reopened the session. The daemon forgot the stop on every restart, so it did this again after each restart.

## What we do

- A stop writes a mark for the session to the daemon state database (`session_owner_stopped`), with the time in milliseconds.
- A plugin hello for a marked session keeps the mark on the new record. The hello clears the mark only when its `opencode_activity` is newer than the stop.
- A turn that starts in the session (status `busy`) clears the mark. So do Enter and a wake that reopens it.
- Compaction skips a marked session. Other sessions of the same service are not affected.

## Why not unload the session

The routes the daemon knows (`internal/daemon/opencodeapi`: interrupt, compact and the others) have none that unloads a session from the service. This was not checked on the real program, because that would touch the owner's OpenCode data. Deleting the session would lose the conversation, which a stop keeps. So the daemon keeps the mark.
