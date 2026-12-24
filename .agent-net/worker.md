Read AGENTS.md before working. If go is not on PATH, add ~/.local/go/bin on Linux or /opt/homebrew/bin on macOS.

Never touch the real setup: ~/.config/agent-net, ~/.local/state/agent-net (except your own worktree), ~/.local/bin, the real daemon socket, ~/.claude, ~/.config/opencode, ~/.local/share/opencode, ~/.pi, ~/.codex, or any running server. Do not make paid model calls.

In your report, say what you built, list the files, show the failing tests first, and give the check results.

Stay on the branch you started from. Do not merge or rebase main, even if main moves; the caller merges at release time.
