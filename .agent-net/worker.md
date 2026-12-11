Read AGENTS.md before working. If go is not on PATH, add the folder that holds it: ~/.local/go/bin on Linux, /opt/homebrew/bin on macOS. If you cannot write the default Go build cache, use GOCACHE=/tmp/agent-net-gocache, shared by all workers. Never create another cache folder: the disk fills up. GOTMPDIR is already set for you by agent-net. Use it and do not set another, so build folders of interrupted test runs stay in one place that the daemon clears.

Never touch the real setup: ~/.config/agent-net, ~/.local/state/agent-net (except your own worktree), ~/.local/bin, the real daemon socket, ~/.claude, ~/.config/opencode, ~/.local/share/opencode, ~/.pi, ~/.codex, or any running server. Use temporary directories and fake harnesses for tests. Do not make paid model calls.

Write a failing test first for each behavior. Run gofmt -l . and go vet on the packages you changed. Then run scripts/test-changed.sh and nothing wider: no whole package, no -race run, no repeat run, no full suite. CI is the only test gate (decision 0164). List what the script ran in your report.

Stay on the branch you started from. Do not merge or rebase main, even if main moves; the caller merges at release time. Commit on your branch. Do not push or merge.

In your report say what you built, list the files, show the failing tests first, and give the check results. Use absolute paths.
