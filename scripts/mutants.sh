#!/usr/bin/env bash
# Plants each bug listed in scripts/mutants.txt in a scratch copy of the
# module, one at a time, and checks that the tests catch it. In patterns,
# <NL> is a newline and <TAB> a tab.
# Usage: scripts/mutants.sh [substring of mutant names]
set -uo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
filter=${1:-}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# Mutants run in work/src; work/orig is the pristine copy files are restored
# from, so edits to the live tree during a run don't leak in.
mkdir "$work/src" "$work/orig"
(cd "$root" && tar --exclude .git -cf - .) | (cd "$work/orig" && tar -xf -)
(cd "$work/orig" && tar -cf - .) | (cd "$work/src" && tar -xf -)
cd "$work/src" || exit 1

# Database tests skip without their ZBAR_TEST_* variables, which would let
# their mutants survive unseen, so start the scratch servers or give up.
if ! make -s -C "$root" dbs-start; then
  echo "can't start the scratch databases (make dbs-start)"
  exit 1
fi
trap 'cd "$root" && make -s dbs-stop; rm -rf "$work"' EXIT
ZBAR_TEST_POSTGRES=$(make -s -C "$root" pg-dsn)
ZBAR_TEST_MONGO=$("$root/scripts/testdb.sh" mongo-uri)
ZBAR_TEST_REDIS=$("$root/scripts/testdb.sh" redis-url)
export ZBAR_TEST_POSTGRES ZBAR_TEST_MONGO ZBAR_TEST_REDIS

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
  [[ -n "$filter" && "$name" != *"$filter"* ]] && continue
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
  # shellcheck disable=SC2086
  if go test -count=1 -timeout 120s $pkgs >"$work/mutant.log" 2>&1; then
    echo "SURVIVED     $name"
    failed+=("$name")
  else
    if grep -q -e '^--- FAIL' -e '^FAIL' "$work/mutant.log"; then
      echo "caught       $name"
      caught=$((caught + 1))
    else
      echo "BUILD BROKE  $name"
      sed -n '1,5p' "$work/mutant.log"
      failed+=("$name (didn't build)")
    fi
  fi
  cp "$work/orig/$file" "$work/src/$file"
done < "$work/orig/scripts/mutants.txt"

echo "$caught of $total mutants caught"
if [[ $total -eq 0 ]]; then
  echo "no mutants ran"
  exit 1
fi
if [[ ${#failed[@]} -gt 0 ]]; then
  printf '  %s\n' "${failed[@]}"
  exit 1
fi
