#!/bin/sh
# same-floats-proof.sh checks that the graph and the TUI draw the same on
# every CPU. Go fuses x*y+z into one instruction (FMA) on arm64 but not on
# amd64, so a fused product puts a Mac dot or pixel one off from the goldens
# made on Linux. The fix rounds each product with float64(...) (see package
# portmath).
#
# Step 1 builds the drawing packages and their tests for arm64 and lists every
# fused instruction: there must be none. Step 2 runs the goldens with
# GOAMD64=v3, which fuses on amd64 too, or natively on an arm64 machine.
set -eu
cd "$(dirname "$0")/.."

drawing="./internal/portmath ./internal/tui ./internal/tui/graphview ./internal/tui/palette ./internal/difficulty"
fused='[[:space:]](FMADD[DS]|FMSUB[DS]|FNMADD[DS]|FNMSUB[DS])[[:space:]]'
found=0
for pkg in $drawing ./internal/protocol; do
  if [ "$pkg" = ./internal/protocol ]; then
    # The picker math is drawn in the quality picker; its own tests are not.
    out=$(GOOS=darwin GOARCH=arm64 go build -gcflags=-S "$pkg" 2>&1)
  else
    out=$(GOOS=darwin GOARCH=arm64 go test -c -o /dev/null -gcflags=-S "$pkg" 2>&1)
  fi
  if ! printf '%s\n' "$out" | grep -q 'STEXT'; then
    printf '%s\n' "$out" >&2
    echo "FAIL: $pkg did not build for arm64" >&2
    exit 1
  fi
  sites=$(printf '%s\n' "$out" | grep -E "$fused" | grep -oE '[A-Za-z0-9_]+\.go:[0-9]+' | sort -u || true)
  if [ -n "$sites" ]; then
    echo "fused on arm64 in $pkg:"
    printf '  %s\n' $sites
    found=1
  fi
done
if [ "$found" -ne 0 ]; then
  echo "FAIL: round each product that feeds an add: float64(a*b) + c" >&2
  exit 1
fi
echo "ok: no fused instruction in the arm64 build"

goldens='Golden|Fixture|Rasterize|SameBits'
case "$(go env GOARCH)" in
amd64) GOAMD64=v3 go test -count=1 -run "$goldens" $drawing ;;
*) go test -count=1 -run "$goldens" $drawing ;;
esac
