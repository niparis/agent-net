#!/bin/sh
# scripts/check-temp-cleanup-test.sh: checks the rules of check-temp-cleanup.sh
# on small fixture trees. A temporary folder needs a trap that removes it, a
# folder kept as a script's result is marked and needs no trap, and a marked
# line does not hide an unmarked one. CI runs it next to the check.
set -eu
cd "$(dirname "$0")/.."
check=scripts/check-temp-cleanup.sh
tmp=$(mktemp -d "${TMPDIR:-/tmp}/check-temp-cleanup-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT HUP INT TERM

fail=0
# run_case NAME pass|fail BODY: writes BODY as scripts/NAME.sh in a fixture
# tree and checks that the check gives the expected result.
run_case() {
	root="$tmp/$1"
	mkdir -p "$root/scripts"
	printf '#!/bin/sh\n%s\n' "$3" > "$root/scripts/$1.sh"
	got=pass
	sh "$check" "$root" >/dev/null 2>&1 || got=fail
	if [ "$got" != "$2" ]; then
		echo "check-temp-cleanup-test: $1: want $2, got $got" >&2
		fail=1
	fi
}

run_case unmarked-no-trap fail 'work=$(mktemp -d)
echo "$work"'

run_case unmarked-with-trap pass 'work=$(mktemp -d)
trap '\''rm -rf "$work"'\'' EXIT
echo "$work"'

run_case result-kept pass 'out="${1:-$(mktemp -d "${TMPDIR:-/tmp}/demo.XXXXXX")}"  # result, kept
echo "$out"'

run_case result-kept-and-unmarked fail 'out="${1:-$(mktemp -d "${TMPDIR:-/tmp}/demo.XXXXXX")}"  # result, kept
work=$(mktemp -d)
echo "$work"'

[ "$fail" -eq 0 ] || exit 1
echo "check-temp-cleanup-test: ok"
