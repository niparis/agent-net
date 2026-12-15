#!/bin/sh
# scripts/agy-sandbox-env-proof.sh: the PATH and SHELL an agy session gets, on
# this machine, before and after the fix.
#
# Antigravity runs every shell command in its own sandbox on macOS, and that
# sandbox cannot exec a program in the Nix store. The script prints, for each
# PATH the daemon builds, where zsh, sh, git and python3 resolve with and
# without the fix, from the real login shell PATH, the real /etc/shells and the
# real Nix store. Its step 3 is the failure the owner reported:
# /etc/profiles/per-user/<user>/bin/zsh, a link into the store.
#
# It changes nothing: the login shell lookup only reads, and the test writes
# only in a temporary folder. It spends no model turn, so it cannot show agy
# itself running a command inside its sandbox.
#
# Usage: scripts/agy-sandbox-env-proof.sh [output folder]
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
# shellcheck source=scripts/gotmpdir.sh
. scripts/gotmpdir.sh
gotmp_export
out="${1:-}"
if [ -z "$out" ]; then
	# The frames are this run's result, so a folder without an argument stays.
	out="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-agy-sandbox-env.XXXXXX")" # result, kept
fi
mkdir -p "$out"
echo "build: $(git rev-parse HEAD)"
# The PATH of the daemon's launchd agent is what agy inherits besides the login
# shell PATH. A machine without the plist gets the login shell PATH alone.
daemon_path=""
plist="$HOME/Library/LaunchAgents/com.agent-net.daemon.plist"
if [ -f "$plist" ]; then
	daemon_path="$(plutil -extract EnvironmentVariables.PATH raw "$plist")"
fi
AGENT_NET_PROOF_HOME="$HOME" AGENT_NET_PROOF_SHELL="${SHELL:-/bin/zsh}" AGENT_NET_PROOF_PATH="$daemon_path" \
	go test ./internal/daemon -run '^TestAgySandboxEnvRealFrame$' -count=1 -v >"$out/frames.txt" 2>&1 || {
	cat "$out/frames.txt" >&2
	exit 1
}
awk '
/^    agy_sandbox_env_real_test.go:[0-9]+: / { sub(/^    agy_sandbox_env_real_test.go:[0-9]+: /, ""); print; next }
/^        [^ ]/ { sub(/^        /, ""); print }
' "$out/frames.txt"
echo "frames: $out/frames.txt"
