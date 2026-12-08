#!/bin/sh
# scripts/check-temp-cleanup.sh: a script that makes a temporary folder removes
# it on exit, and a script that sets HOME and runs go also sets GOMODCACHE, so
# the temporary home reuses the shared module cache instead of downloading it.
# A mktemp -d line marked "# result, kept" makes the folder the script hands
# back as its result, so it is not checked. CI runs it next to test-changed-test.sh.
# Usage: scripts/check-temp-cleanup.sh [repository root]
set -eu
root="${1:-$(dirname "$0")/..}"
cd "$root"

fail=0
report() {
	echo "check-temp-cleanup: $*" >&2
	fail=1
}

for f in scripts/*.sh; do
	case "$f" in scripts/check-temp-cleanup*.sh) continue ;; esac
	work=$(grep 'mktemp -d' "$f" | grep -v '# result, kept' || true)
	[ -n "$work" ] || continue

	# Every mktemp -d line must assign a variable, so the folder can be named.
	unnamed=$(printf '%s\n' "$work" | grep -vc '^[[:space:]]*[A-Za-z_][A-Za-z0-9_]*=' || true)
	[ "$unnamed" -eq 0 ] || report "$f: a mktemp -d line does not assign a variable"

	if ! grep -Eq '^[[:space:]]*trap .*EXIT' "$f"; then
		report "$f: makes a temporary folder but has no trap on EXIT"
	fi
	for v in $(printf '%s\n' "$work" | sed -n 's/^[[:space:]]*\([A-Za-z_][A-Za-z0-9_]*\)=.*mktemp -d.*/\1/p'); do
		if ! grep -Fq "rm -rf \"\$$v\"" "$f"; then
			report "$f: makes \$$v with mktemp -d but never runs rm -rf \"\$$v\""
		fi
	done
done

for f in scripts/*.sh; do
	grep -Eq '^[[:space:]]*(export[[:space:]]+)?HOME=' "$f" || continue
	grep -Eq '(^|[[:space:];&|(])go (test|build|run|vet|env|install|list|generate)([[:space:]]|$)' "$f" || continue
	grep -q GOMODCACHE "$f" || report "$f: sets HOME and runs go but does not set GOMODCACHE"
done

[ "$fail" -eq 0 ] || exit 1
echo "check-temp-cleanup: ok"
