#!/usr/bin/env bash
# Plants each bug listed in scripts/mutants.txt in a scratch copy of the
# module, one at a time, and checks that the tests catch it. In patterns,
# <NL> is a newline and <TAB> a tab.
# Usage: scripts/mutants.sh [substring of mutant names ...]: with any, only
# the mutants whose names contain one of them.
set -uo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
filters=("$@")
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# Mutants run in work/src; work/orig is the pristine copy files are restored
# from, so edits to the live tree during a run don't leak in.
mkdir "$work/src" "$work/orig"
# Python environments are left out: their editable install points at the
# live tree, so a copied one would test the real code, not the mutant.
# Rust's target directory is left out too: it is large, and the Rust mutants
# build into their own one (below).
(cd "$root" && tar --exclude .git --exclude '.venv*' --exclude ./sdk/rust/target --exclude ./sdk/java/target --exclude ./sdk/c/build --exclude ./sdk/cpp/build --exclude ./sdk/zig/zig-out --exclude ./sdk/zig/.zig-cache --exclude ./site/node_modules --exclude ./site/.ts-out --exclude ./site/dist --exclude ./internal/playground/dist --exclude ./bin -cf - .) | (cd "$work/orig" && tar -xf -)
(cd "$work/orig" && tar -cf - .) | (cd "$work/src" && tar -xf -)
cd "$work/src" || exit 1

# Database tests skip without their TUPL_TEST_* variables, which would let
# their mutants survive unseen, so start the scratch servers or give up.
if ! make -s -C "$root" dbs-start; then
  echo "can't start the scratch databases (make dbs-start)"
  exit 1
fi
trap 'cd "$root" && make -s dbs-stop; rm -rf "$work"' EXIT
TUPL_TEST_POSTGRES=$(make -s -C "$root" pg-dsn)
TUPL_TEST_MONGO=$("$root/scripts/testdb.sh" mongo-uri)
TUPL_TEST_REDIS=$("$root/scripts/testdb.sh" redis-url)
export TUPL_TEST_POSTGRES TUPL_TEST_MONGO TUPL_TEST_REDIS
# The client's conformance tests then build tupl from the mutated copy,
# not use a server binary built from the real code.
unset TUPL_TESTSERVER

# limit SECS CMD...: runs CMD in a process group of its own and, if it still
# runs after SECS, kills the whole group (and leaves $work/timedout), so a
# mutant that hangs a test can't stall the run. Go's tests use -timeout.
limit() {
  local secs=$1
  shift
  rm -f "$work/timedout"
  perl -e 'setpgrp(0, 0); exec @ARGV or die "exec: $!"' "$@" &
  local pid=$!
  perl -e '($s, $p, $f) = @ARGV; sleep $s; open(my $h, ">", $f); close $h; kill "TERM", -$p; sleep 5; kill "KILL", -$p' "$secs" "$pid" "$work/timedout" &
  local dog=$!
  wait "$pid"
  local status=$?
  kill "$dog" 2>/dev/null
  wait "$dog" 2>/dev/null
  return "$status"
}

# timed_out NAME: reports a mutant whose tests hit the limit. They didn't
# pass, so it counts as caught, marked so a slow machine is visible.
timed_out() {
  [[ -f "$work/timedout" ]] || return 1
  echo "caught       $1 (timed out)"
  caught=$((caught + 1))
}

trim() {
  local s=$1
  s=${s#"${s%%[![:space:]]*}"}
  s=${s%"${s##*[![:space:]]}"}
  printf '%s' "$s"
}

total=0 caught=0 failed=()
while IFS= read -r line; do
  [[ -z "$line" || "$line" == \#* ]] && continue
  name=${line%%@@*}; rest=${line#*@@}
  file=${rest%%@@*}; rest=${rest#*@@}
  pkgs=${rest%%@@*}; rest=${rest#*@@}
  old=${rest%%@@*}; new=${rest#*@@}
  name=$(trim "$name"); file=$(trim "$file"); pkgs=$(trim "$pkgs")
  old=$(trim "$old"); new=$(trim "$new")
  if (( ${#filters[@]} )); then
    hit=
    for f in "${filters[@]}"; do
      [[ "$name" == *"$f"* ]] && hit=1
    done
    [[ -z $hit ]] && continue
  fi
  total=$((total + 1))
  if ! python3 - "$file" "$old" "$new" <<'PY'
import sys
path, old, new = (a.replace("<NL>", "\n").replace("<TAB>", "\t") for a in sys.argv[1:4])
src = open(path).read()
n = src.count(old)
if n != 1:
    print(f"  pattern found {n} times in {path}: {old!r}", file=sys.stderr)
    sys.exit(1)
open(path, "w").write(src.replace(old, new))
PY
  then
    echo "NOT APPLIED  $name"
    failed+=("$name (not applied)")
    continue
  fi
  if [[ "$pkgs" == java ]]; then
    # A Java mutant: compile (lint as errors) and test, offline, from the
    # dependencies make sdk-java fetched.
    if [[ ! -x "$work/bin/tupl-testserver" ]]; then
      (cd "$work/orig" && go build -o "$work/bin/tupl" ./cmd/tupl && go build -o "$work/bin/tupl-testserver" ./sdk/conformance/testserver) || exit 1
    fi
    if (cd sdk/java && limit 600 env TUPL_TESTSERVER="$work/bin/tupl-testserver" JAVA_HOME="${TUPL_JAVA_HOME:-/opt/homebrew/opt/openjdk@21}" \
      mvn -B -o -C -s settings.xml test) >"$work/mutant.log" 2>&1; then
      echo "SURVIVED     $name"
      failed+=("$name")
    elif timed_out "$name"; then
      :
    elif grep -q 'COMPILATION ERROR' "$work/mutant.log"; then
      echo "BUILD BROKE  $name"
      grep -m 5 'ERROR.*\.java' "$work/mutant.log"
      failed+=("$name (didn't build)")
    elif grep -q -E 'Tests run:.*(Failures|Errors): [1-9]' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      echo "  ..."
      tail -n 5 "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
    cp "$work/orig/$file" "$work/src/$file"
    continue
  fi
  if [[ "$pkgs" == c ]]; then
    # A C mutant: the unit tests under ASan and UBSan, under TSan, under
    # leaks, the exported names, the shared cases, the quickstart, and 10s
    # of fuzzing.
    if [[ ! -x "$work/bin/tupl-testserver" ]]; then
      (cd "$work/orig" && go build -o "$work/bin/tupl" ./cmd/tupl && go build -o "$work/bin/tupl-testserver" ./sdk/conformance/testserver) || exit 1
    fi
    if limit 600 env TUPL_TESTSERVER="$work/bin/tupl-testserver" make -s -C sdk/c test tsan leaks symbols conformance examples fuzz FUZZ_SECONDS=10 >"$work/mutant.log" 2>&1; then
      echo "SURVIVED     $name"
      failed+=("$name")
    elif timed_out "$name"; then
      :
    elif grep -q -E '\.c:[0-9]+:[0-9]+: error:' "$work/mutant.log"; then
      echo "BUILD BROKE  $name"
      grep -m 5 -E ': error:' "$work/mutant.log"
      failed+=("$name (didn't build)")
    elif grep -q -E '^FAIL |[1-9][0-9]* leaks? for|ERROR: (AddressSanitizer|LeakSanitizer|libFuzzer)|SUMMARY: [A-Za-z]+Sanitizer|runtime error:|deadly signal|libtupl\.a exports|nm listed|duplicate symbol' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      echo "  ..."
      tail -n 5 "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
    # make compares times in whole seconds (Apple's 3.81): a source restored
    # in the second its planted object was built would look no newer, and the
    # next mutant would link the planted object. Wait a second first.
    sleep 1
    cp "$work/orig/$file" "$work/src/$file"
    continue
  fi
  if [[ "$pkgs" == cpp ]]; then
    # A C++ mutant: the unit tests under ASan and UBSan, under leaks, the
    # exported names, the shared cases and the quickstart.
    if [[ ! -x "$work/bin/tupl-testserver" ]]; then
      (cd "$work/orig" && go build -o "$work/bin/tupl" ./cmd/tupl && go build -o "$work/bin/tupl-testserver" ./sdk/conformance/testserver) || exit 1
    fi
    if limit 600 env TUPL_TESTSERVER="$work/bin/tupl-testserver" make -s -C sdk/cpp test leaks symbols conformance examples >"$work/mutant.log" 2>&1; then
      echo "SURVIVED     $name"
      failed+=("$name")
    elif timed_out "$name"; then
      :
    elif grep -q -E '\.(cpp|hpp|c|h):[0-9]+:[0-9]+: error:' "$work/mutant.log"; then
      echo "BUILD BROKE  $name"
      grep -m 5 -E ': error:' "$work/mutant.log"
      failed+=("$name (didn't build)")
    elif grep -q -E '^FAIL |[1-9][0-9]* leaks? for|SUMMARY: [A-Za-z]+Sanitizer|runtime error:|deadly signal|libtuplpp\.a exports|nm listed|duplicate symbol' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      echo "  ..."
      tail -n 5 "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
    # make compares times in whole seconds (Apple's 3.81): a source restored
    # in the second its planted object was built would look no newer, and the
    # next mutant would link the planted object. Wait a second first.
    sleep 1
    cp "$work/orig/$file" "$work/src/$file"
    continue
  fi
  if [[ "$pkgs" == site ]]; then
    # A website mutant: its Go tests, the build and its checks, the engine
    # under Node, and the pages in a headless Chrome.
    if limit 900 make -s site-check >"$work/mutant.log" 2>&1; then
      echo "SURVIVED     $name"
      failed+=("$name")
    elif timed_out "$name"; then
      :
    elif grep -q -E 'error TS[0-9]+|\.go:[0-9]+:[0-9]+: ' "$work/mutant.log" && ! grep -q -E '^--- FAIL' "$work/mutant.log"; then
      echo "BUILD BROKE  $name"
      grep -m 5 -E 'error TS|\.go:[0-9]+' "$work/mutant.log"
      failed+=("$name (didn't build)")
    elif grep -q -E '^--- FAIL|^FAIL|^✖|^not ok|^site: ' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      echo "  ..."
      tail -n 5 "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
    cp "$work/orig/$file" "$work/src/$file"
    continue
  fi
  if [[ "$pkgs" == zig ]]; then
    # A Zig mutant: the tests (run as a plain process), under leaks, the
    # shared cases and the quickstart.
    if [[ ! -x "$work/bin/tupl-testserver" ]]; then
      (cd "$work/orig" && go build -o "$work/bin/tupl" ./cmd/tupl && go build -o "$work/bin/tupl-testserver" ./sdk/conformance/testserver) || exit 1
    fi
    if limit 600 env TUPL_TESTSERVER="$work/bin/tupl-testserver" make -s -C sdk/zig check >"$work/mutant.log" 2>&1; then
      echo "SURVIVED     $name"
      failed+=("$name")
    elif timed_out "$name"; then
      :
    elif grep -q -E '\.(zig|c|h):[0-9]+:[0-9]+: error:' "$work/mutant.log"; then
      echo "BUILD BROKE  $name"
      grep -m 5 -E ': error:' "$work/mutant.log"
      failed+=("$name (didn't build)")
    elif grep -q -E 'FAIL \(|tests? (passed|failed).*failed|[1-9][0-9]* leaks? for|panic|cases, [0-9]+ steps, [1-9]|^FAIL ' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      echo "  ..."
      tail -n 5 "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
    cp "$work/orig/$file" "$work/src/$file"
    continue
  fi
  if [[ "$pkgs" == rs ]]; then
    # A Rust mutant: every test with every feature, building into a target
    # directory kept between runs, so only the mutated crate recompiles.
    if [[ ! -x "$work/bin/tupl-testserver" ]]; then
      (cd "$work/orig" && go build -o "$work/bin/tupl" ./cmd/tupl && go build -o "$work/bin/tupl-testserver" ./sdk/conformance/testserver) || exit 1
    fi
    if (cd sdk/rust && limit 600 env TUPL_TESTSERVER="$work/bin/tupl-testserver" CARGO_TARGET_DIR="${TMPDIR:-/tmp}/tupl-mutants-rust-target" \
      cargo test --all-features --locked -q) >"$work/mutant.log" 2>&1; then
      echo "SURVIVED     $name"
      failed+=("$name")
    elif timed_out "$name"; then
      :
    elif grep -q -e '^error\[E' -e 'could not compile' "$work/mutant.log"; then
      echo "BUILD BROKE  $name"
      grep -m 5 -e '^error' "$work/mutant.log"
      failed+=("$name (didn't build)")
    elif grep -q -e 'test result: FAILED' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      echo "  ..."
      tail -n 5 "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
    cp "$work/orig/$file" "$work/src/$file"
    continue
  fi
  if [[ "$pkgs" == py ]]; then
    # A Python mutant: the tests on the oldest supported Python, in an
    # environment synced in the copy, so it imports the mutated code.
    if [[ ! -x "$work/bin/tupl-testserver" ]]; then
      (cd "$work/orig" && go build -o "$work/bin/tupl" ./cmd/tupl && go build -o "$work/bin/tupl-testserver" ./sdk/conformance/testserver) || exit 1
    fi
    if [[ ! -d "$work/src/sdk/python/.venv-3.12" ]]; then
      (cd "$work/src/sdk/python" && UV_PYTHON_DOWNLOADS=never UV_PROJECT_ENVIRONMENT=.venv-3.12 uv sync --locked --python 3.12 -q) || exit 1
    fi
    if (cd sdk/python && limit 300 env TUPL_TESTSERVER="$work/bin/tupl-testserver" UV_PYTHON_DOWNLOADS=never UV_PROJECT_ENVIRONMENT=.venv-3.12 \
      uv run --locked --no-sync --python 3.12 pytest -q -x -p no:cacheprovider) >"$work/mutant.log" 2>&1; then
      echo "SURVIVED     $name"
      failed+=("$name")
    elif timed_out "$name"; then
      :
    elif grep -q -e 'ERROR collecting' -e '^E *SyntaxError' -e 'ImportError while' "$work/mutant.log"; then
      echo "BUILD BROKE  $name"
      grep -m 5 -e 'Error' "$work/mutant.log"
      failed+=("$name (didn't build)")
    elif grep -q -e ' failed' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      echo "  ..."
      tail -n 5 "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
    cp "$work/orig/$file" "$work/src/$file"
    continue
  fi
  if [[ "$pkgs" == ts ]]; then
    # A TypeScript mutant: build the test server once, from the pristine
    # copy, then run the SDK's build, type check and tests.
    if [[ ! -x "$work/bin/tupl-testserver" ]]; then
      (cd "$work/orig" && go build -o "$work/bin/tupl" ./cmd/tupl && go build -o "$work/bin/tupl-testserver" ./sdk/conformance/testserver) || exit 1
    fi
    if limit 300 env TUPL_TESTSERVER="$work/bin/tupl-testserver" make -s sdk-ts-test >"$work/mutant.log" 2>&1; then
      echo "SURVIVED     $name"
      failed+=("$name")
    elif timed_out "$name"; then
      :
    elif grep -q 'error TS' "$work/mutant.log"; then
      echo "BUILD BROKE  $name"
      grep -m 5 'error TS' "$work/mutant.log"
      failed+=("$name (didn't build)")
    elif grep -q -e '^ℹ fail [1-9]' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      echo "  ..."
      tail -n 5 "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
    cp "$work/orig/$file" "$work/src/$file"
    continue
  fi
  # shellcheck disable=SC2086
  if go test -count=1 -timeout 120s $pkgs >"$work/mutant.log" 2>&1; then
    echo "SURVIVED     $name"
    failed+=("$name")
  else
    # A mutant that doesn't compile prints FAIL too, so look for that first.
    if grep -q 'build failed' "$work/mutant.log"; then
      echo "BUILD BROKE  $name"
      grep -m 5 -v '^FAIL' "$work/mutant.log"
      failed+=("$name (didn't build)")
    elif grep -q -e '^--- FAIL' -e '^FAIL' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      echo "  ..."
      tail -n 5 "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
  fi
  cp "$work/orig/$file" "$work/src/$file"
done < "$work/orig/scripts/mutants.txt"

# Every test server the run started must be gone: one still running means a
# test leaks servers when it fails.
leftover=0
for pid in $(pgrep -f 'tupl serve' || true); do
  # A server that exited since pgrep is gone; one lsof can't read could be
  # a leak, so it fails the run rather than pass unseen.
  kill -0 "$pid" 2>/dev/null || continue
  if ! cwd=$(lsof -a -p "$pid" -d cwd -Fn 2>/dev/null | sed -n 's/^n//p') || [[ -z "$cwd" ]]; then
    kill -0 "$pid" 2>/dev/null || continue
    echo "LSOF FAILED  can't read the working directory of tupl serve $pid"
    failed+=("lsof failed for tupl serve $pid")
    continue
  fi
  case "$cwd" in
    "$work"* | /private"$work"*)
      leftover=$((leftover + 1))
      kill "$pid" 2>/dev/null
      ;;
  esac
done
if [[ $leftover -gt 0 ]]; then
  echo "LEFTOVER     $leftover test servers were still running (stopped now)"
  failed+=("$leftover test servers left running")
fi

echo "$caught of $total mutants caught"
if [[ $total -eq 0 ]]; then
  echo "no mutants ran"
  exit 1
fi
if [[ ${#failed[@]} -gt 0 ]]; then
  printf '  %s\n' "${failed[@]}"
  exit 1
fi
