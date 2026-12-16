#!/usr/bin/env python3
"""Checks scripts/mutants.txt as scripts/mutants.sh reads it, without running
anything: every entry has its five parts, names a file that exists, and its
pattern occurs exactly once in that file. A refactor that moves the code an
entry targets then fails the gate at once, instead of leaving the entry to
report NOT APPLIED the next time the full run happens.

Usage: mutants-lint.py [file]        check a list (default scripts/mutants.txt)
       mutants-lint.py --self-test   check that a missing pattern is caught
"""

import os
import sys
import tempfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def problems(path):
    out = []
    with open(path) as f:
        lines = f.read().split("\n")
    for n, line in enumerate(lines, 1):
        if not line or line.startswith("#"):
            continue
        # As mutants.sh splits: at the first four @@, each part trimmed;
        # <NL> and <TAB> stand for a newline and a tab.
        parts = [p.strip() for p in line.split("@@", 4)]
        if len(parts) != 5:
            out.append(f"{path}:{n}: {len(parts)} parts, want name @@ file @@ packages @@ old @@ new")
            continue
        name, file, _, old, _ = parts
        old = old.replace("<NL>", "\n").replace("<TAB>", "\t")
        target = os.path.join(ROOT, file)
        if not os.path.isfile(target):
            out.append(f"{path}:{n}: {name}: no file {file}")
            continue
        with open(target) as f:
            count = f.read().count(old)
        if count != 1:
            out.append(f"{path}:{n}: {name}: the pattern occurs {count} times in {file}")
    return out


def self_test():
    # One entry that matches and one whose pattern is nowhere: exactly the
    # second must be reported, or this check can't fail.
    with tempfile.NamedTemporaryFile("w", suffix=".txt", delete=False) as f:
        f.write("# a comment\n\n")
        # Both patterns are split here so that this file holds each once
        # (present) or not at all (absent).
        f.write("present @@ scripts/mutants-lint.py @@ . @@ def " + "problems(path): @@ def other():\n")
        f.write("absent @@ scripts/mutants-lint.py @@ . @@ text that is in no file, " + "anywhere @@ x\n")
        path = f.name
    try:
        got = problems(path)
    finally:
        os.unlink(path)
    if len(got) != 1 or ": absent: the pattern occurs 0 times" not in got[0]:
        print("mutants-lint self-test: the absent pattern wasn't the one problem reported:", got, file=sys.stderr)
        return 1
    return 0


def main(args):
    if args == ["--self-test"]:
        return self_test()
    path = args[0] if args else os.path.join(ROOT, "scripts", "mutants.txt")
    found = problems(path)
    for p in found:
        print(p, file=sys.stderr)
    if found:
        print(f"{len(found)} planted-bug entries no longer apply; update their patterns", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
