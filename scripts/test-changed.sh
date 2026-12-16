#!/bin/sh
# scripts/test-changed.sh: run the tests a diff needs, and nothing more.
#
# Usage: scripts/test-changed.sh [BASE] [--plan] [--run NAMES] [-- go-test-args...]
#
# BASE is the ref to compare against; the default is the merge-base of HEAD and
# origin/main when origin/main exists, else main, which is what a worker branch
# needs. A stale local main made one worker see 156 unrelated files. The script
# lists the changed files, matches each one against the rule table below, and
# runs the tests the first matching rule names. --run adds the tests a brief
# names to a changed production file's package. --plan prints the base, the runs
# and the checks without running them, and names each package left to CI.
#
# Rule table. Keep it short: one line per rule. Add a line when a new
# cross-package dependency shows up in a failed hand-back.
#
#   migration  migrations*.go, *_migration.go, testdata/migrations.lock, the
#              baseline schema.sql and its testdata, any testdata/*.sql fixture,
#              or a store.go diff that touches the migrations list or a const
#              whose name ends in Migration
#              -> gateway migration, baseline, replay, upgrade and cutover tests,
#                 the gateway tests that read query plans or the schema catalog,
#                 and in full org, sessions, workers, tui, setup and cmd/agent-net,
#                 which open a gateway store or read schema.sql
#   test file  any *_test.go -> only the tests whose bodies changed or were added
#   tui        internal/tui/* -> the whole tui package, because any test that
#              compares a golden can see a view change, not only the tests named
#              Golden, Title, Help or Schema
#   settings   internal/settings/*, internal/settingsview/*, any settings*.go
#              -> settings, gateway settings and cached-read, daemon settings tests
#   text       internal/guidance, agentfiles, setup, mcpserver, toolcatalog, cmd/agent-net
#              -> the changed package plus the whole tui package, because a scene
#              golden under any test name can quote its text
#   wire       internal/protocol, internal/client
#              -> decode, strict, frame and wire tests of the wire packages
#   plugin     plugins/opencode/* and plugins/pi/* except Markdown -> that plugin's
#              test.sh and typecheck.sh (they need npm and network the first time)
#   comment    a Go file that changes only comments or blank lines -> no test run
#   docs       any other non-Go file -> no test run
#   generated  an input of reference.md (ctoskill) or docs/feature-map.md, on top of
#              the rule above -> TestReferenceMatchesCode, TestFeatureMapMatchesCode
#   (no rule)  -> the tests in the _test.go file of the same base name, plus
#                 the names from --run; no test run when neither exists
#
# A test file gets only the functions whose declarations changed or are new. A
# production file gets its same-name test file only. The full package runs in
# the merge queue's CI, which decision 0164 made the single test gate.
#
# Runs for one package are merged (merge_runs). A package gets one go test call
# per mode: its named tests become one -run pattern, and a rule that asks for the
# whole package makes it one call with no pattern. A diff that touches many files
# in one package therefore pays the go test start-up cost once.
#
# Every diff also runs the contract set: the migrations lock and append-only
# tests, the baseline schema lock, the CTO schema and read-size checks, and the tool catalog text. These
# are small and cross-cutting, and they were the merger's most common pre-merge
# failures when a branch fell behind the default branch.
#
# It also runs gofmt -l on the changed files and go vet on the changed packages,
# and exits non-zero if a run or a check fails.
#
# Unix sockets: a sandbox such as Claude Code's can block them, and then every
# test that starts a daemon on a socket fails with "operation not permitted".
# The script probes once, and when sockets are blocked it sets
# AGENT_NET_NO_UNIX_SOCKETS=1 so those tests skip themselves (internal/testsock),
# and its summary counts them. The merge queue's CI runs them. Outside such a
# sandbox nothing changes. TEST_CHANGED_UNIX_SOCKETS=ok|blocked replaces the
# probe, for scripts/test-changed-test.sh.
#
# Openpty: a sandbox can refuse to open a pty, and then every terminal test
# fails with "operation not permitted". The script probes once, and when
# openpty is refused it sets AGENT_NET_NO_PTY=1 so those tests skip themselves
# (internal/testpty), and its summary counts them. The merge queue's CI runs
# them. Outside such a sandbox nothing changes. TEST_CHANGED_PTY=ok|blocked
# replaces the probe, for scripts/test-changed-test.sh.
#
# On macOS the run sets TMPDIR to /private/tmp when the caller set none or a long
# one, and a folder can really be made there (macos_tmp in scripts/gotmpdir.sh).
# The default /var/folders path makes a unix socket path longer than the 104-byte
# limit. A worker's sandbox blocks /private/tmp, so its own TMPDIR stays.
#
# The rule checker (tools/rulecheck, its own Go module) checks three rules on the
# changed packages: no test sleeps over 2 seconds (B4), no em dash in production
# strings (B9), and no lock held across a gateway call beyond lockcall.baseline
# (B12). It also checks the Markdown under docs/ when a file there changed. A
# repository without tools/rulecheck has no rule checks. Its own tests run in CI,
# with go -C tools/rulecheck test, so a change there is not run here.

set -u

module=github.com/niparis/agent-net

fail() {
  echo "scripts/test-changed.sh: $*" >&2
  exit 2
}

usage() {
  cat <<'EOF'
Usage: scripts/test-changed.sh [BASE] [--plan] [--run NAMES] [-- go-test-args...]

Run the tests a diff needs. BASE defaults to the merge-base of HEAD and
origin/main when origin/main exists, else main. The rule table at the top of
the script says which runs a changed path needs. A comment-only or docs change
runs no tests; a changed test file runs only the tests it changed. --run adds
the tests a brief names to a production file's package. --plan prints the base,
the runs and the checks without running them, and names the packages left to
CI. Arguments after -- go to go test.
EOF
}

# The helper lives next to this script. Remember its directory before the script
# changes to the repository root, so a test can run the script from another
# repository.
script_dir=$(cd "$(dirname "$0")" && pwd) || fail "cannot find the script directory"

base=
plan=0
run_names=
extra=
while [ $# -gt 0 ]; do
  case $1 in
    --plan|-n)
      plan=1
      shift
      ;;
    --run)
      [ $# -ge 2 ] || fail "--run needs test names"
      shift
      run_names=$1
      [ -n "$run_names" ] || fail "--run needs test names"
      shift
      ;;
    --run=*)
      run_names=${1#--run=}
      [ -n "$run_names" ] || fail "--run needs test names"
      shift
      ;;
    --help|-h)
      usage
      exit 0
      ;;
    --)
      shift
      extra=$*
      break
      ;;
    -*)
      fail "unknown option: $1"
      ;;
    *)
      [ -z "$base" ] || fail "at most one base ref"
      base=$1
      shift
      ;;
  esac
done

root=$(git rev-parse --show-toplevel 2>/dev/null) || fail "not in a git repository"
cd "$root" || fail "cannot enter $root"

if [ -z "$base" ]; then
  # origin/main is the shared branch a worker compares against. A local main
  # can be many commits behind it, and then the diff carried unrelated files.
  if git rev-parse --verify --quiet 'origin/main^{commit}' >/dev/null; then
    base_ref=origin/main
    base_desc="merge-base with origin/main"
  else
    base_ref=main
    base_desc="merge-base with main"
  fi
  main=$(git rev-parse --verify --quiet "$base_ref^{commit}") || fail "no $base_ref branch; pass a base ref"
  base=$(git merge-base HEAD "$main") || fail "could not find the merge-base with $base_ref"
else
  base_desc="given as $base"
fi
git rev-parse --verify --quiet "$base^{commit}" >/dev/null || fail "unknown base ref: $base"

# A non-login shell may not have go on PATH. Use the usual install directories,
# appended so a go already on PATH (and a test's fake go) still wins.
# TEST_CHANGED_GO_DIRS replaces that list, so the test can run the no-go case on
# a machine that has Go in /usr/local/go.
if ! command -v go >/dev/null 2>&1; then
  home=${HOME:-}
  go_dirs="$home/.local/go/bin /usr/local/go/bin $home/sdk/go*/bin"
  [ -z "${TEST_CHANGED_GO_DIRS:-}" ] || go_dirs=$TEST_CHANGED_GO_DIRS
  found=
  for dir in $go_dirs; do
    if [ -x "$dir/go" ]; then
      found=$dir
      break
    fi
  done
  [ -n "$found" ] || fail "go is not on PATH, and there is no go in \$HOME/.local/go/bin, /usr/local/go/bin or \$HOME/sdk/go*/bin"
  PATH="$PATH:$found"
  export PATH
  printf 'test-changed: go is not on PATH; using %s/go\n' "$found"
fi

# The optional `agent-net test-run` wrapper runs every command under the
# delivery test step when this machine has it.
have_runner=0
if command -v agent-net >/dev/null 2>&1 && agent-net test-run --help >/dev/null 2>&1; then
  have_runner=1
fi

# The tests write their temp files to TMPDIR, and Go writes build and test
# binaries to GOTMPDIR. Both take the RAM folder when the machine has one with
# room, unless the caller set one (see scripts/gotmpdir.sh). TMPDIR is chosen
# first: the Go temp folder falls back to TMPDIR, and a sandbox can block the
# disk folder. They are set before the first go call, and the work folder below
# goes in TMPDIR.
. "$script_dir/gotmpdir.sh"
# On macOS a run uses /private/tmp as TMPDIR when the caller set none or a long
# one, and a folder can really be made there (macos_tmp). The default /var/folders
# path makes a unix socket path longer than the 104-byte limit. A worker's
# sandbox blocks /private/tmp, so its own TMPDIR stays.
host_os=${TEST_CHANGED_OS:-$(uname -s)}
if mac_tmp=$(macos_tmp "$host_os" "${TMPDIR:-}"); then
  TMPDIR=$mac_tmp
  export TMPDIR
fi
if [ -z "${TMPDIR:-}" ]; then
  if tmp_dir=$(tmp_default); then
    TMPDIR=$tmp_dir
    export TMPDIR
  fi
fi
if [ -z "${GOTMPDIR:-}" ]; then
  GOTMPDIR=$(gotmp_default) || fail "could not choose the Go temp folder"
  export GOTMPDIR
fi
mkdir -p "$GOTMPDIR" || fail "could not make the Go temp folder $GOTMPDIR"
work=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-test-changed.XXXXXX") || fail "could not create a temporary directory"
trap 'rm -rf "$work"' EXIT HUP INT TERM

# The diff helper is Go, so it reads Go syntax with the standard library. Build
# it once with the real toolchain. The fake go in scripts/test-changed-test.sh
# is only for the go test calls, so that test names the real Go in
# TEST_CHANGED_GO.
helper_go=${TEST_CHANGED_GO:-go}
printf 'build: scripts/testchanged\n'
( cd "$script_dir/.." && "$helper_go" build -o "$work/testchanged" ./scripts/testchanged ) ||
  fail "could not build scripts/testchanged with $helper_go"
helper=$work/testchanged

# One probe tells whether this sandbox blocks unix sockets. The Go helper makes
# a socket the way the daemon tests do.
unix_sockets=${TEST_CHANGED_UNIX_SOCKETS:-}
case $unix_sockets in
  ok|blocked) ;;
  *)
    if "$helper" unix-socket >/dev/null 2>&1; then
      unix_sockets=ok
    else
      unix_sockets=blocked
    fi
    ;;
esac
if [ "$unix_sockets" = blocked ]; then
  printf 'unix sockets are blocked in this sandbox: tests that need them skip themselves; the merge queue CI runs them (decision 0164)\n'
fi

# One probe tells whether this sandbox refuses openpty. The tests that need a
# pty call testpty.Skip, which skips only when AGENT_NET_NO_PTY is 1.
openpty=${TEST_CHANGED_PTY:-}
case $openpty in
  ok|blocked) ;;
  *)
    if "$helper" pty >/dev/null 2>&1; then
      openpty=ok
    else
      openpty=blocked
    fi
    ;;
esac
if [ "$openpty" = blocked ]; then
  printf 'openpty is refused in this sandbox: tests that need a pty skip themselves; the merge queue CI runs them (decision 0164)\n'
fi

# base_go_file writes the file's base version to $work/base.go. It returns 1
# when the base does not hold the path, which means the file is new.
base_go_file() {
  rm -f "$work/base.go"
  git cat-file -e "$base:$1" 2>/dev/null || return 1
  git show "$base:$1" >"$work/base.go" 2>/dev/null
}

# generated_input succeeds for a path that the generated docs are built from:
# the CTO setup reference and the feature map read these packages.
generated_input() {
  case $1 in
    internal/toolcatalog/*|internal/guidance/*|internal/mcpserver/*|internal/tui/*|internal/featuremap/*|internal/daemon/ctoskill/*|internal/settings/*|internal/authority/*|internal/protocol/*)
      return 0 ;;
  esac
  return 1
}

# migration_regions prints "start end" for the migrations list and for every
# const whose name ends in Migration, one range per line. A raw string can hold
# a brace or the word migration, so a backtick count tells when it opens and
# closes, and text after the literal is not part of a region.
migration_regions() {
  awk '
    !in_list && /^var migrations = \[\]string\{/ {
      start = NR; ticks = gsub(/`/, "&")
      if (ticks % 2 == 0 && /}[[:space:]]*$/) { print start, NR }
      else { in_list = 1 }
      next
    }
    in_list {
      ticks += gsub(/`/, "&")
      if (ticks % 2 == 0 && /}[[:space:]]*$/) {
        print start, NR
        in_list = 0
      }
      next
    }
    /^const [A-Za-z_][A-Za-z0-9_]*Migration([^A-Za-z0-9_]|$)/ {
      start = NR; ticks = gsub(/`/, "&")
      if (ticks % 2 == 0) { print start, NR; next }
      in_const = 1; next
    }
    in_const {
      ticks += gsub(/`/, "&")
      if (ticks % 2 == 0) { print start, NR; in_const = 0 }
    }
  ' "$1"
}

# store_migration_change succeeds when the added or removed lines of a store.go
# diff fall inside the migrations list or a const whose name ends in Migration.
# Any other store.go change is an ordinary package change. The regions go to awk
# on one line, joined by ";": macOS awk rejects a newline in a -v value.
store_migration_change() {
  old_regions=$(migration_regions "$1" | tr '\n' ';')
  new_regions=$(migration_regions "$2" | tr '\n' ';')
  awk -v old="$old_regions" -v new="$new_regions" '
    function hits(regions, lo, hi,   count, i, span, bounds) {
      if (lo > hi) return 0
      count = split(regions, span, ";")
      for (i = 1; i <= count; i++) {
        if (span[i] == "") continue
        split(span[i], bounds, " ")
        if (lo <= bounds[2] && hi >= bounds[1]) return 1
      }
      return 0
    }
    /^@@ / {
      split(substr($2, 2), before, ",")
      split(substr($3, 2), after, ",")
      old_start = before[1] + 0
      old_count = (2 in before) ? before[2] + 0 : 1
      new_start = after[1] + 0
      new_count = (2 in after) ? after[2] + 0 : 1
      if (hits(old, old_start, old_start + old_count - 1) ||
          hits(new, new_start, new_start + new_count - 1)) {
        found = 1
        exit
      }
    }
    END { exit(found ? 0 : 1) }
  ' "$3"
}

# contract_runs prints the small set every diff runs, whatever it touches.
contract_runs() {
  printf 'plain %s %s contract\n' "$module/internal/gateway" '^(TestMigrationsAreAppendOnly|TestMigrationsLockAcceptsAppendedMigration|TestBaselineSchemaIsLocked|TestDeliveryEvidenceIsAppendOnly)$'
  printf 'plain %s %s contract\n' "$module/internal/mcpserver" '^(TestCTOSchemaBudget)$'
  printf 'plain %s %s contract\n' "$module/internal/daemon" '^(TestCTORegisteredReadSizes)$'
  printf 'plain %s %s contract\n' "$module/internal/toolcatalog" '^(TestDescriptions|TestOutputSchemasCoverProtocolTypes)$'
}

# rule_of maps a changed path to the rule that knows what it needs.
rule_of() {
  case $1 in
    tools/rulecheck/*)
      echo tool ;;
    plugins/opencode/*.md|plugins/pi/*.md)
      echo docs ;;
    plugins/opencode/*|plugins/pi/*)
      echo plugin ;;
    internal/gateway/migrations*.go|internal/gateway/*_migration.go|internal/gateway/testdata/migrations.lock|internal/gateway/schema.sql|internal/gateway/testdata/schema.lock|internal/gateway/testdata/schema_v261.golden|*/testdata/*.sql)
      echo migration ;;
    *_test.go)
      echo test ;;
    internal/tui/*)
      echo tui ;;
    internal/settings/*|*/settings*.go)
      echo settings ;;
    internal/guidance/*|internal/agentfiles/*|internal/setup/*|internal/mcpserver/*|internal/toolcatalog/*|cmd/agent-net/*)
      echo text ;;
    internal/protocol/*|internal/client/*)
      echo wire ;;
    *.go)
      echo package ;;
    *)
      echo docs ;;
  esac
}

# runs_for_rule prints one run per line: mode, package, test pattern, rule.
# The pattern "all" means no -run filter. No rule uses -race: a race run of a
# large package ran 15 to 25 minutes and often timed out. The merge queue's CI
# runs the full packages with their own flags (decision 0164).
runs_for_rule() {
  case $1 in
    migration)
      printf 'plain %s %s migration\n' "$module/internal/gateway" 'Migrat|Baseline|Replay|Upgrade|Cutover'
      # Gateway tests that read query plans or the schema catalog. A migration
      # that drops an index or a column breaks them without a name above. Keep
      # this list in step with the tests that run EXPLAIN QUERY PLAN or read
      # sqlite_master or pragma_table_info in internal/gateway.
      printf 'plain %s %s migration\n' "$module/internal/gateway" 'FrictionFind|ApplyPendingUsesRequestsDueIndex|CachedReadTableSetsNameRealTables|ConversationsPageUsesThePairGIDIndex|DispatchPassReadsOpenWorkNotHistory|MessagesPageSessionScope|OwnerWordsFoundInAnySessionWithinTheWindow|PlanCheckFlagsTheOldStatements|RequestPromptStampColumnsRemoved|SchemaHasNoWritesTheConnectorMisses|SessionLeadQQueryCountAndPlan|SessionNameQueryScansOnlyForForegroundPi|StallAndCountQueriesUseSelectiveIndexes|WriteStatementsDoNotScanMessages'
      # Packages whose tests open a gateway store or read schema.sql. A schema
      # change broke the fixtures and loaders of these packages in CI before
      # (ch_d954a4382ff746e6, ch_9543651a571d6b94), so each runs in full. Found
      # with: git grep -l 'schema\.sql\|gateway\.OpenStore\|gateway\.New(' -- '*_test.go'
      # daemon is left to CI because most of its tests start a gateway.
      for name in org sessions workers tui setup; do
        printf 'plain %s all migration\n' "$module/internal/$name"
      done
      printf 'plain %s all migration\n' "$module/cmd/agent-net"
      ;;
    tui)
      # Any test in the package can compare a golden, not only the ones named
      # Golden, Title, Help or Schema: a status label change broke 11 scene
      # goldens such as TestEndedScene and TestSessionLimitedScene
      # (ch_71a78d3d0971d202). The whole package runs in about 22 seconds, which
      # is cheaper than a missed golden and a failed merge train.
      printf 'plain %s all tui\n' "$module/internal/tui"
      ;;
    settings)
      printf 'plain %s all settings\n' "$module/internal/settings"
      printf 'plain %s all settings\n' "$module/internal/settingsview"
      printf 'plain %s %s settings\n' "$module/internal/gateway" 'Settings|CachedReads'
      printf 'plain %s %s settings\n' "$module/internal/daemon" 'Settings'
      ;;
    wire)
      for name in protocol client gateway mcpserver; do
        printf 'plain %s/internal/%s %s wire\n' "$module" "$name" 'Decode|Strict|Frame|Wire'
      done
      ;;
  esac
}

# package_of prints dir for the nearest directory that holds Go files.
package_of() {
  dir=$(dirname "$1")
  while [ "$dir" != "." ] && [ "$dir" != "/" ]; do
    if ls "$dir"/*.go >/dev/null 2>&1; then
      printf '%s\n' "$dir"
      return 0
    fi
    dir=$(dirname "$dir")
  done
  return 0
}

changed=$(git diff --name-only "$base" --) || fail "could not list the changed files"
# A sandbox mounts /dev/null over the home dotfiles and .claude paths it
# protects, and those mount points sit in the worktree as character devices.
# Git lists them as untracked wherever the worker's git excludes are not set, and
# one run counted 51 such files. Only a regular file can be part of a change.
untracked=$(git ls-files --others --exclude-standard 2>/dev/null | while IFS= read -r file; do
  [ -f "$file" ] && printf '%s\n' "$file"
done || true)
changed=$(printf '%s\n%s\n' "$changed" "$untracked" | sed '/^$/d' | sort -u)
temp_cleanup=0
if printf '%s\n' "$changed" | grep -q '^scripts/'; then
  temp_cleanup=1
fi

: >"$work/runs"
: >"$work/files"
: >"$work/skips"
: >"$work/plugins"

printf '%s\n' "$changed" | while IFS= read -r path; do
  [ -n "$path" ] || continue
  rule=$(rule_of "$path")
  pkg=$(package_of "$path")

  # A comment or blank-line change needs no test run. gofmt and go vet still
  # see the file below, because it stays in $work/files.
  case $path in
    *.go)
      if [ -f "$path" ] && base_go_file "$path" &&
        "$helper" comments-only "$work/base.go" "$path"; then
        printf '%s\tcomment\t%s\n' "$path" "$pkg" >>"$work/files"
        printf '%s\tcomment-only, no test run (full package in CI)\n' "$path" >>"$work/skips"
        continue
      fi
      ;;
  esac

  # store.go is about 7,000 lines and most gateway changes touch it, but only
  # its migrations list and its *Migration consts need the slow migration set.
  if [ "$path" = internal/gateway/store.go ]; then
    if [ ! -f "$path" ] || ! base_go_file "$path"; then
      rule=migration
    else
      git diff -U0 "$base" -- "$path" >"$work/store.diff" 2>/dev/null || :
      if store_migration_change "$work/base.go" "$path" "$work/store.diff"; then
        rule=migration
      fi
    fi
  fi

  if generated_input "$path"; then
    printf 'plain %s %s generated\n' "$module/internal/daemon/ctoskill" '^(TestReferenceMatchesCode)$' >>"$work/runs"
    printf 'plain %s %s generated\n' "$module/internal/featuremap" '^(TestFeatureMapMatchesCode)$' >>"$work/runs"
  fi

  case $rule in
    package)
      [ -n "$pkg" ] || continue
      names=
      sibling="${path%.go}_test.go"
      if [ -f "$sibling" ]; then
        if ! names=$("$helper" names "$sibling" 2>>"$work/helper.log"); then
          names=all
        fi
      fi
      if [ "$names" != all ] && [ -n "$run_names" ]; then
        named=$(printf '%s' "$run_names" | tr ',' '\n')
        names=$(printf '%s\n%s\n' "$names" "$named" | sed '/^$/d' | sort -u)
      fi
      if [ "$names" = all ]; then
        printf 'plain %s all package\n' "$pkg" >>"$work/runs"
      elif [ -n "$names" ]; then
        printf 'plain %s ^(%s)$ package\n' "$pkg" "$(printf '%s\n' "$names" | paste -sd '|' -)" >>"$work/runs"
      else
        printf '%s\tno matching test file, no test run (full package in CI)\n' "$path" >>"$work/skips"
      fi
      ;;
    test)
      [ -f "$path" ] || continue
      [ -n "$pkg" ] || continue
      base_go_file "$path" || rm -f "$work/base.go"
      names=
      if ! names=$("$helper" changed-tests "$work/base.go" "$path" 2>>"$work/helper.log"); then
        # A file the helper cannot parse runs all its tests, never none.
        names=all
      fi
      if [ "$names" = all ]; then
        printf 'plain %s all test\n' "$pkg" >>"$work/runs"
      elif [ -n "$names" ]; then
        printf 'plain %s ^(%s)$ test\n' "$pkg" "$(printf '%s\n' "$names" | paste -sd '|' -)" >>"$work/runs"
      else
        printf '%s\ttest file, no changed tests (full package in CI)\n' "$path" >>"$work/skips"
      fi
      ;;
    docs)
      printf '%s\tdocs, no test run (full package in CI)\n' "$path" >>"$work/skips"
      ;;
    plugin)
      # The plugin's own scripts run after the go checks (see plugin_checks).
      printf '%s\n' "$path" | cut -d/ -f1-2 >>"$work/plugins"
      ;;
    tool)
      printf '%s\trule checker module, its tests run in CI (go -C tools/rulecheck test)\n' "$path" >>"$work/skips"
      ;;
    text)
      # A scene golden under any test name can quote this text, so the whole
      # tui package runs after the changed one.
      [ -n "$pkg" ] || continue
      printf 'plain %s all text\n' "$pkg" >>"$work/runs"
      printf 'plain %s all text\n' "$module/internal/tui" >>"$work/runs"
      ;;
    *)
      runs_for_rule "$rule" >>"$work/runs"
      ;;
  esac
  printf '%s\t%s\t%s\n' "$path" "$rule" "$pkg" >>"$work/files"
done

contract_runs >>"$work/runs"

printf 'test-changed: base %s (%s), %s changed file(s)\n' "$(git rev-parse --short "$base")" "$base_desc" "$(wc -l <"$work/files" | tr -d ' ')"
if [ -s "$work/files" ]; then
  while IFS="$(printf '\t')" read -r path rule pkg; do
    printf '  %s: %s\n' "$path" "$rule"
  done <"$work/files"
fi
checks_failed=0
if [ "$temp_cleanup" = 1 ]; then
  printf '  [check] sh scripts/check-temp-cleanup.sh\n'
  if [ "$plan" != 1 ]; then
    sh "$script_dir/check-temp-cleanup.sh" "$root" || checks_failed=1
  fi
fi

# merge_runs reads the "mode package pattern rule" lines of $work/runs, sorted,
# and prints one line for each mode and package. A package gets one go test call:
# the whole package when any of its runs asks for it, else one -run pattern. The
# names of the ^(...)$ patterns are joined into one list, each name once. Other
# patterns stay as they are: several of them are grouped with | and each one is
# put in parentheses. A package is matched without the module path, because a
# contract run names it with the path and a rule names it without.
merge_runs() {
  awk -v prefix="$module/" '
    function add_rule(key, rule,   count, labels, i) {
      count = split(rules[key], labels, ",")
      for (i = 1; i <= count; i++) if (labels[i] == rule) return
      rules[key] = rules[key] (rules[key] == "" ? "" : ",") rule
    }
    {
      mode = $1
      pkg = $2
      if (index(pkg, prefix) == 1) pkg = substr(pkg, length(prefix) + 1)
      key = mode " " pkg
      if (!(key in pkg_of)) {
        keys_count++
        keys[keys_count] = key
        mode_of[key] = mode
        pkg_of[key] = pkg
      }
      add_rule(key, $4)
      if ($3 == "all") {
        has_all[key] = 1
      } else if ($3 ~ /^\^\(.*\)\$$/) {
        n = split(substr($3, 3, length($3) - 4), items, "|")
        for (i = 1; i <= n; i++) {
          if ((key SUBSEP items[i]) in name_seen) continue
          name_seen[key SUBSEP items[i]] = 1
          names[key] = names[key] (names[key] == "" ? "" : "|") items[i]
        }
      } else if (!((key SUBSEP $3) in other_seen)) {
        other_seen[key SUBSEP $3] = 1
        others[key] = others[key] (others[key] == "" ? "" : "\t") $3
      }
    }
    END {
      for (k = 1; k <= keys_count; k++) {
        key = keys[k]
        if (key in has_all) {
          print mode_of[key], pkg_of[key], "all", rules[key]
          continue
        }
        m = split(others[key], parts, "\t")
        total = m + (names[key] == "" ? 0 : 1)
        pattern = names[key] == "" ? "" : "^(" names[key] ")$"
        for (j = 1; j <= m; j++) {
          part = parts[j]
          if (total > 1) part = "(" part ")"
          pattern = (pattern == "" ? part : pattern "|" part)
        }
        print mode_of[key], pkg_of[key], pattern, rules[key]
      }
    }
  '
}

# Each package gets one go test call per mode, so a diff that touches many files
# in one package pays the start-up cost once.
sort -u "$work/runs" | merge_runs >"$work/runs.unique"
mv "$work/runs.unique" "$work/runs"

# go test gives each package binary 10 minutes by default. A slow package on a
# busy machine then fails with a timeout panic and no failed assertion. A
# caller may stop the whole run after 30 minutes, so every run gets what is
# left of test_budget. The runs together
# stay inside that limit, and go test names the test that was running.
test_budget=1500

# test_timeout prints the -timeout for the next run: the time left of the budget,
# and at least one second.
test_timeout() {
  left=$((deadline - $(date +%s)))
  [ "$left" -ge 1 ] || left=1
  printf '%ss\n' "$left"
}
deadline=$(($(date +%s) + test_budget))

# describe_run prints the command a run line stands for, with ./ packages.
describe_run() {
  mode=$1
  pkg=$2
  pattern=$3
  pkg="./${pkg#"$module/"}"
  line="go test -count=1"
  [ "$mode" = race ] && line="$line -race"
  [ "$pattern" = all ] || line="$line -run '$pattern'"
  line="$line -timeout $(test_timeout)"
  printf '%s%s %s\n' "$line" "${extra:+ $extra}" "$pkg"
}

# A diff under plugins/opencode or plugins/pi runs that plugin's test.sh and
# typecheck.sh. Go tests do not see the TypeScript.
sort -u "$work/plugins" -o "$work/plugins"
if [ -s "$work/runs" ] || [ -s "$work/plugins" ]; then
  printf 'runs:\n'
  while read -r mode pkg pattern rule; do
    [ -n "${pkg:-}" ] || continue
    printf '  [%s] %s\n' "$rule" "$(describe_run "$mode" "$pkg" "$pattern")"
  done <"$work/runs"
  while IFS= read -r dir; do
    [ -n "$dir" ] || continue
    printf '  [plugin] sh %s/test.sh\n  [plugin] sh %s/typecheck.sh\n' "$dir" "$dir"
  done <"$work/plugins"
else
  printf 'no tests need to run\n'
fi

# The plan names what did not run here, so a worker sees the packages the merge
# queue's CI will cover in full.
if [ "$plan" = 1 ] && [ -s "$work/skips" ]; then
  printf 'not run here (full package in CI):\n'
  while IFS="$(printf '\t')" read -r path reason; do
    printf '  %s: %s\n' "$path" "$reason"
  done <"$work/skips"
fi

# gofmt and go vet on the changed files and packages. A deleted file is not
# checked with gofmt, but its package is still vetted.
: >"$work/gofmt-files"
awk -F "$(printf '\t')" '$1 ~ /\.go$/ { print $1 }' "$work/files" |
  while IFS= read -r file; do
    [ -f "$file" ] && printf '%s\n' "$file"
  done >"$work/gofmt-files"
changed_packages=$(awk -F "$(printf '\t')" '$1 ~ /\.go$/ && $3 !~ /^tools\/rulecheck(\/|$)/ { print $3 }' "$work/files" | sed '/^$/d' | sort -u)
if [ -s "$work/gofmt-files" ]; then
  printf 'gofmt -l on %s changed Go file(s)\n' "$(wc -l <"$work/gofmt-files" | tr -d ' ')"
  if [ "$plan" = 1 ]; then
    printf '  [gofmt] gofmt -l <changed Go files>\n'
  else
    t0=$(date +%s)
    if bad=$(gofmt -l $(cat "$work/gofmt-files")); then
      if [ -n "$bad" ]; then
        printf 'gofmt: FAIL, these files need formatting:\n%s\n' "$bad"
        checks_failed=1
      else
        printf 'gofmt: PASS (%ss)\n' "$(($(date +%s) - t0))"
      fi
    else
      printf 'gofmt: FAIL (%ss)\n' "$(($(date +%s) - t0))"
      checks_failed=1
    fi
  fi
fi
if [ -n "$changed_packages" ]; then
  vet_packages=$(printf '%s\n' "$changed_packages" | sed 's|^|./|')
  printf 'go vet on the changed packages%s\n' "$(printf ' %s' $changed_packages)"
  if [ "$plan" = 1 ]; then
    printf '  [vet] go vet %s\n' "$(printf '%s ' $vet_packages)"
  else
    t0=$(date +%s)
    if go vet $vet_packages >"$work/vet.log" 2>&1; then
      printf 'vet: PASS (%ss)\n' "$(($(date +%s) - t0))"
    else
      printf 'vet: FAIL (%ss)\n' "$(($(date +%s) - t0))"
      cat "$work/vet.log"
      checks_failed=1
    fi
  fi
fi
# The rule checks run on the changed packages, and on the docs when a Markdown
# file under docs/ changed. Comment-only Go changes cannot break those rules, so
# they are not in the list. The checker is built with the real Go, then run from
# the repository root, where its patterns and the lock baseline are relative.
rule_list=$(awk -F "$(printf '\t')" '$1 ~ /\.go$/ && $2 != "comment" && $3 != "" && $3 !~ /^tools\/rulecheck(\/|$)/ { print "./" $3 }' "$work/files" | sort -u | paste -sd ' ' -)
rule_docs=
if awk -F "$(printf '\t')" '$1 ~ /^docs\/.*\.md$/ { found = 1 } END { exit !found }' "$work/files"; then
  rule_docs=docs
fi
if [ -f "$root/tools/rulecheck/go.mod" ] && { [ -n "$rule_list" ] || [ -n "$rule_docs" ]; }; then
  if [ "$plan" = 1 ]; then
    printf 'rule checks: rulecheck%s%s\n' "${rule_docs:+ -docs $rule_docs}" "${rule_list:+ $rule_list}"
  else
    rule_bin=$work/rulecheck
    if ! (cd "$root/tools/rulecheck" && "$helper_go" build -o "$rule_bin" .) >"$work/rulecheck-build.log" 2>&1; then
      cat "$work/rulecheck-build.log"
      fail "could not build tools/rulecheck with $helper_go"
    fi
    printf 'rule checks: rulecheck%s%s\n' "${rule_docs:+ -docs $rule_docs}" "${rule_list:+ $rule_list}"
    t0=$(date +%s)
    if (cd "$root" && if [ -n "$rule_docs" ]; then "$rule_bin" -docs "$rule_docs" $rule_list; else "$rule_bin" $rule_list; fi) >"$work/rules.log" 2>&1; then
      rules_status=PASS
    else
      rules_status=FAIL
      checks_failed=1
    fi
    cat "$work/rules.log"
    printf 'rule checks: %s (%ss)\n' "$rules_status" "$(($(date +%s) - t0))"
  fi
fi
# plugin_checks runs test.sh and typecheck.sh of each changed plugin. Exit code
# 3 from a script means a prerequisite is missing on this machine (for example
# Pi's types for plugins/pi/typecheck.sh): the check is skipped here and the
# merge queue's CI runs it. A machine without npm skips them all.
plugin_checks() {
  while IFS= read -r dir; do
    [ -n "$dir" ] || continue
    for name in test typecheck; do
      script_path="$root/$dir/$name.sh"
      if [ ! -f "$script_path" ]; then
        printf 'plugin: %s/%s.sh not found\n' "$dir" "$name"
        checks_failed=1
        continue
      fi
      if ! command -v npm >/dev/null 2>&1; then
        printf 'plugin: npm is not on PATH, so %s/%s.sh is skipped here; the merge queue CI runs it\n' "$dir" "$name"
        continue
      fi
      printf 'plugin: sh %s/%s.sh\n' "$dir" "$name"
      t0=$(date +%s)
      code=0
      sh "$script_path" >"$work/plugin.log" 2>&1 || code=$?
      case $code in
        0)
          printf 'plugin: PASS %s/%s.sh (%ss)\n' "$dir" "$name" "$(($(date +%s) - t0))" ;;
        3)
          printf 'plugin: skipped %s/%s.sh, a prerequisite is missing here; the merge queue CI runs it\n' "$dir" "$name"
          cat "$work/plugin.log" ;;
        *)
          printf 'plugin: FAIL %s/%s.sh (%ss)\n' "$dir" "$name" "$(($(date +%s) - t0))"
          cat "$work/plugin.log"
          checks_failed=1 ;;
      esac
    done
  done <"$work/plugins"
}
if [ "$plan" != 1 ] && [ -s "$work/plugins" ]; then
  plugin_checks
fi

if [ ! -s "$work/runs" ]; then
  exit "$checks_failed"
fi

if [ "$plan" = 1 ]; then
  exit 0
fi

# Each run gets its own AGENT_NET_* directories, so no test can touch the real
# setup, and one run cannot see another run's state.
go_test() {
  export AGENT_NET_CONFIG_DIR="$run_root/config"
  export AGENT_NET_STATE_DIR="$run_root/state"
  export AGENT_NET_SOCKET="$run_root/agent-net.sock"
  export AGENT_NET_GATEWAY_DATA="$run_root/gateway"
  export AGENT_NET_CLAUDE_SESSIONS_DIR="$run_root/claude-sessions"
  mkdir -p "$run_root"
  if [ "$unix_sockets" = blocked ]; then
    export AGENT_NET_NO_UNIX_SOCKETS=1
    export AGENT_NET_NO_UNIX_SOCKETS_LOG="$run_root/skipped-sockets"
  fi
  if [ "$openpty" = blocked ]; then
    export AGENT_NET_NO_PTY=1
    export AGENT_NET_NO_PTY_LOG="$run_root/skipped-pty"
  fi
  if [ "$have_runner" = 1 ]; then
    agent-net test-run -- go test "$@"
  else
    go test "$@"
  fi
}

failed=0
index=0
total=$(grep -c . "$work/runs")
: >"$work/failed"
while read -r mode pkg pattern rule; do
  [ -n "${pkg:-}" ] || continue
  index=$((index + 1))
  run_root="$work/run-$index"
  set -- -count=1
  [ "$mode" = race ] && set -- "$@" -race
  [ "$pattern" = all ] || set -- "$@" -run "$pattern"
  set -- "$@" -timeout "$(test_timeout)"
  [ -z "$extra" ] || set -- "$@" $extra
  pkg_arg="./${pkg#"$module/"}"
  set -- "$@" "$pkg_arg"
  # Print the start at once, so a slow run does not look hung. The end line
  # below carries its seconds.
  printf '[%s/%s] %s %s [%s]\n' "$index" "$total" "$pkg_arg" "$pattern" "$rule"
  mkdir -p "$run_root"
  printf '%s\n' "$pkg_arg" >"$run_root/pkg"
  start=$(date +%s)
  if go_test "$@" >"$work/output-$index" 2>&1; then
    status=0
  else
    status=1
  fi
  end=$(date +%s)
  pkg_display="./${pkg#"$module/"}"
  if [ "$status" = 0 ]; then
    printf 'ok %s (%ss) [%s]\n' "$pkg_display" "$((end - start))" "$rule"
    grep -E '^(ok|no test files)|^--- ' "$work/output-$index" | head -5
  else
    failed=1
    printf 'FAIL %s (%ss) [%s]\n' "$pkg_display" "$((end - start))" "$rule"
    cat "$work/output-$index"
    # go test lists the tests that were running when it timed out. Keep that
    # line and the failed test names for the summary.
    reason=failed
    if grep -q '^panic: test timed out' "$work/output-$index"; then
      reason=$(awk '
        /^panic: test timed out/ { sub(/^panic: /, ""); msg = $0 }
        /^[[:space:]]*running tests:/ { running = 1; next }
        running && /^[[:space:]]*$/ { running = 0 }
        running { sub(/^[[:space:]]+/, ""); names = names (names ? ", " : "") $0 }
        END { printf "%s; running %s", msg, names }' "$work/output-$index")
    fi
    printf '%s\t%s\t%s\n' "$pkg_display" "$rule" "$reason" >>"$work/failed"
  fi
done <"$work/runs"

# The skipped socket tests, counted from the log each run's tests wrote. This
# line comes before the failed runs, which stay the last thing printed.
if [ "$unix_sockets" = blocked ]; then
  : >"$work/skipped-sockets"
  for log in "$work"/run-*/skipped-sockets; do
    [ -f "$log" ] || continue
    sed "s|^|$(cat "$(dirname "$log")/pkg") |" "$log" >>"$work/skipped-sockets"
  done
  sort -u "$work/skipped-sockets" -o "$work/skipped-sockets"
  printf 'unix sockets are blocked in this sandbox: %s socket tests skipped; the merge queue CI runs them (decision 0164)\n' "$(grep -c . "$work/skipped-sockets" | tr -d ' ')"
  sed 's/^/  skipped: /' "$work/skipped-sockets"
fi

# The skipped pty tests, counted the same way.
if [ "$openpty" = blocked ]; then
  : >"$work/skipped-pty"
  for log in "$work"/run-*/skipped-pty; do
    [ -f "$log" ] || continue
    sed "s|^|$(cat "$(dirname "$log")/pkg") |" "$log" >>"$work/skipped-pty"
  done
  sort -u "$work/skipped-pty" -o "$work/skipped-pty"
  printf 'openpty is refused in this sandbox: %s pty tests skipped; the merge queue CI runs them (decision 0164)\n' "$(grep -c . "$work/skipped-pty" | tr -d ' ')"
  sed 's/^/  skipped: /' "$work/skipped-pty"
fi

# The summary is the last thing printed, so the tail of the output that the
# daemon keeps still names the failed runs.
if [ -s "$work/failed" ]; then
  printf 'test-changed: failed runs:\n'
  while IFS="$(printf '\t')" read -r pkg_display rule reason; do
    printf '  FAIL [%s] %s: %s\n' "$rule" "$pkg_display" "$reason"
  done <"$work/failed"
  # A generated doc that is out of date fails its test; the fix is to regenerate.
  if awk -F "$(printf '\t')" '$2 == "generated" { found = 1 } END { exit !found }' "$work/failed"; then
    printf 'test-changed: a generated doc is out of date; run: go generate ./internal/daemon/ctoskill ./internal/featuremap\n'
  fi
fi

exit "$((failed + checks_failed))"
