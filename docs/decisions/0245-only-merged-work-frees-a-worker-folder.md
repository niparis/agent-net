# 0245 - Only merged work frees a worker folder

Date: 2026-12-23
Status: Accepted. Replaces the closed-change and no-change waits of the worker
cleanup.

## Problem

The cleanup of ended worker worktrees freed a folder in four ways: at once when
its work merged, after three days when its change was closed (up to 30 days
through a retention deadline), after three days when its commits were also on
another branch, and after 14 days when only the worker branch held them. Each
way needed its own timer, proof and tests. They also did not free disk fast
enough: on 2026-12-23 the worktrees folder held 103 folders of 0.7 to 3 GB and
filled the disk to 95%.

A separate bug: a worker's `tmp` held a directory with no read bit (caddy's
data folder). The removal of the worker's private folder failed on it, and the
daemon retried every 10 minutes for ever. Git's removal of a worktree fails the
same way.

## Decision

1. **Merged work frees the folder, and nothing else does.** When a worker's
   change is merged or done, or the worker's branch is already on the default
   branch (a closed change whose work landed another way included), the cleanup
   removes the folder and the branch, as before.
2. **No timers.** The three-day closed wait, the 30-day retention deadline
   (`retain_until`, `retain_head`), the check for another change that holds the
   commits, and the 3-day and 14-day waits of a branch with no change are
   deleted, not made settings. A closed, open or unproven worker keeps its
   folder and its branch. The columns stay in the table, because migrations
   are append-only, and nothing reads them.
3. **Removal opens read-only directories first.** Before git removes a worktree
   and before the daemon removes a worker's private folder, every directory
   inside gets owner read, write and search access, so one locked directory
   cannot make a removal fail for ever.

## Not changed

When a branch is deleted, the dirty-folder check and its daily log line, the
change pipeline and worker placement.

## Amendment (2026-12-25)

Keeping stopped changes and checking a moved change's new head left worker
folders piling up. The owner's rule is to free a worker folder once its change
is merged or closed, and nothing else.

1. **A stopped (closed) change frees its folder and branch.** Once every change
   that holds a branch (as its current branch or as any revision) is merged,
   done or stopped, cleanup removes the folder and deletes the branch. It no
   longer waits for a stopped change to reach the default branch.
2. **Moved revisions are judged by the change, not the new branch's head.** When
   a change moved from branch A to branch B and merged, cleanup no longer
   compares branch A's head against branch B's recorded head, and hand-back
   untracked files in branch A's folder do not keep it.
3. **A broken git index does not block removal of a merged or closed folder.**
   When `git status` or `git worktree remove` fails on a corrupt or truncated
   index for a merged, done or stopped change, cleanup removes the folder
   directly and runs `git worktree prune`. An open or unproven folder with a
   broken index stays.
4. **Unproven branches are unchanged.** A folder with no change at all is still
   freed only when its branch is on the default branch.

## Amendment (2026-12-26)

An ended worker often has an open change or no change. Keeping its clean
folder filled the disk even though the branch held all its commits. Cleanup
now removes a clean managed worktree after the worker ends, without checking
the change or default branch. It keeps the worker branch. A message can
recreate the worktree on that branch, and a continue starts from it.

Tracked changes and non-ignored untracked files keep the folder. Ignored
files are removed with the folder. So do live workers, sessions and processes using it. A broken index
that prevents a cleanliness check keeps the folder. The existing cleanup
schedule and worktree locks remain.
