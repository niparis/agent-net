#!/bin/sh
# Capture real gateway and adapter output in an isolated simulated session.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC TERM=xterm
export GOMODCACHE="${GOMODCACHE:-$(go env GOMODCACHE)}"
export GOCACHE="${GOCACHE:-$(go env GOCACHE)}"
proof_tmp=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-citation-proof.XXXXXX")
proof_out=${1:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-citation-frames.XXXXXX")} # result, kept
mkdir -p "$proof_out"
proof_out=$(cd "$proof_out" && pwd)
sock="$proof_tmp/tmux.sock"
cleanup() { tmux -S "$sock" kill-server >/dev/null 2>&1 || :; rm -rf "$proof_tmp"; }
trap cleanup EXIT HUP INT TERM
export HOME="$proof_tmp/home" AGENT_NET_CONFIG_DIR="$proof_tmp/config" AGENT_NET_STATE_DIR="$proof_tmp/state" AGENT_NET_SOCKET="$proof_tmp/socket" AGENT_NET_GATEWAY_DATA="$proof_tmp/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_tmp/claude" AGENT_NET_PROOF_DIR="$proof_tmp"
mkdir -p "$HOME"
build=$(git rev-parse HEAD)
printf 'build: %s\n' "$build"
printf '%s\n' 'scenario: simulated session, actual gateway and Claude adapter content, locale C, UTC'
go test ./internal/gateway -run '^TestDeliveryCitationToParticipantUsesHeader$' -v
go test ./internal/daemon/claude -run '^TestCitationDeliveryProofFrame$' -v
go test ./internal/daemon -run '^(TestPolicyContextFailureDoesNotSendPartialCharter|TestPolicyContextFailurePreservesDecisions|TestProjectlessPolicyContextFailurePreservesDecisions|TestCharterSendIgnoresOnlyNeighbourChanges)$' -v
cat > "$proof_tmp/show.sh" <<'SHOW'
#!/bin/sh
cat "$1"
printf '\n[frame ready]\n'
read -r answer
SHOW
chmod +x "$proof_tmp/show.sh"
for size in 80x24 120x34; do
 width=${size%x*}; height=${size#*x}
 for step in citation charter; do
  tmux -S "$sock" new-session -d -s proof -x "$width" -y "$height" "$proof_tmp/show.sh $proof_tmp/$step.txt"
  tries=0
  while :; do
   frame=$(tmux -S "$sock" capture-pane -p -t proof)
   case "$frame" in *'[frame ready]'*) break;; esac
   tries=$((tries + 1))
   if [ "$tries" -ge 100 ]; then printf 'frame did not become ready\n' >&2; exit 1; fi
   sleep 0.1
  done
  { printf 'build: %s\nstep: %s, simulated session, %s\nerrors seen: none\n\n' "$build" "$step" "$size"; printf '%s\n' "$frame"; } > "$proof_out/$step-$size.txt"
  tmux -S "$sock" kill-session -t proof
 done
done
printf 'frames: %s\nerrors seen: none\n' "$proof_out"
