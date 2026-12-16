"""The SDK conformance cases (sdk/conformance/cases) against a real server,
for the sync client and the async one. See sdk/conformance/README.md."""

from __future__ import annotations

import json
import re
import time
from datetime import datetime
from typing import Any

import httpx
import pytest

import tupl
from tupl import TuplError

from .conftest import CONFORMANCE

CASES = sorted((CONFORMANCE / "cases").glob("*.json"))


def parse_object(s: str) -> tupl.ObjectRef:
    t, sep, i = s.partition(":")
    if not sep:
        raise ValueError(f"object {s}: no ':'")
    return tupl.ObjectRef(t, i)


def parse_subject(s: str) -> tupl.Subject:
    # Split like the Go parser: the first ':', then '#' (never in ids).
    o = parse_object(s)
    i, _, rel = o.id.partition("#")
    return tupl.Subject(o.type, i, rel)


def parse_relationship(s: str) -> tupl.Relationship:
    # '@' may appear in a subject id, but not before the relation ends, and
    # '[' starts the suffixes, never in an id.
    at = s.index("@", s.index("#"))
    res, _, rel = s[:at].partition("#")
    sub, bracket, suffixes = s[at + 1 :].partition("[")
    caveat, expires_at = parse_suffixes(bracket + suffixes)
    return tupl.Relationship(parse_object(res), rel, parse_subject(sub), expires_at, caveat)


def parse_suffixes(s: str) -> tuple[tupl.Caveat | None, datetime | None]:
    """[expiration:<RFC 3339 time>], and a caveat, [name] or [name:{context}],
    in either order. The context is a JSON object, which may hold brackets."""
    caveat, expires_at = None, None
    while s:
        m = re.match(r"\[([^:\]]*)(:?)", s)
        if not m:
            raise ValueError(f"a relationship's suffix {s!r}: no [name] or [name:value]")
        name, rest = m[1], s[m.end() :]
        value: Any = None
        if not m[2]:
            s = rest.removeprefix("]")
        elif name != "expiration" and rest.startswith("{"):
            value, n = json.JSONDecoder().raw_decode(rest)
            s = rest[n:].removeprefix("]")
        else:
            value, _, s = rest.partition("]")
        if name == "expiration":
            expires_at = datetime.fromisoformat(value)
        else:
            caveat = tupl.Caveat(name, value)
    return caveat, expires_at


def filter_of(f: dict[str, Any]) -> tupl.Filter:
    sub = None
    if "subject" in f:
        s = f["subject"]
        sub = tupl.SubjectFilter(s["type"], s.get("id", ""), s.get("relation"), s.get("non_wildcard", False))
    return tupl.Filter(f.get("resource_type", ""), f.get("resource_id", ""), f.get("relation", ""), sub)


def check_of(x: dict[str, Any]) -> tupl.CheckRequest:
    res = parse_object(x["resource"])
    c = parse_subject(x["subject"]).can(x["permission"]).on(res.type, res.id).with_(x.get("context"))
    return c if x.get("legacy_allowed") is None else c.compared_with(x["legacy_allowed"])


def compared(admin: str) -> dict[str, int]:
    """The server's tupl_compared_checks_total summed by outcome over its
    other labels, leaving out outcomes with no checks."""
    r = httpx.get(f"{admin}/metrics")
    r.raise_for_status()
    out: dict[str, int] = {}
    for line in r.text.splitlines():
        if not line.startswith("tupl_compared_checks_total{"):
            continue
        m = re.search(r'outcome="([^"]*)".*\s(\S+)$', line)
        if not m:
            raise AssertionError(f"a metrics line without an outcome and a count: {line}")
        out[m[1]] = out.get(m[1], 0) + int(float(m[2]))
    return {k: n for k, n in out.items() if n}


def call(z: Any, s: dict[str, Any], kw: dict[str, Any]) -> tuple[Any, str]:
    op = s["op"]
    if op == "check":
        # decide, so that False is a denial and a conditional answer is
        # "conditional", with what it lacks.
        d = z.decide(check_of(s), **kw)
        if d.result == "conditional":
            if "missing" in s and list(d.missing) != s["missing"]:
                raise AssertionError(f"conditional, lacking {list(d.missing)}; want it to lack {s['missing']}")
            return "conditional", ""
        return d.result == "allowed", ""
    if op == "check_all":
        return z.check_all([check_of(x) for x in s["checks"]], **kw), ""
    if op == "explain":
        allowed, exp = z.explain(check_of(s), **kw)
        found: set[str] = set()

        def walk(e: tupl.Explanation | None) -> None:
            if e is None:
                return
            if e.relationship:
                found.add(e.relationship)
            for c in e.children:
                walk(c)

        walk(exp)
        for rel in s.get("relationships", []):
            if rel not in found:
                raise AssertionError(f"the explanation doesn't show {rel}; it shows {sorted(found)}")
        return allowed, ""
    if op in ("grant", "revoke"):
        rels = [parse_relationship(r) for r in s["relationships"]]
        return None, (z.grant if op == "grant" else z.revoke)(*rels, **kw)
    if op == "write":
        ops: list[tupl.WriteOp] = []
        for key, make in (("touch", tupl.touch), ("create", tupl.create), ("delete", tupl.delete)):
            if s.get(key):
                ops.append(make(*[parse_relationship(r) for r in s[key]]))
        for key, cond in (
            ("require", tupl.require),
            ("forbid", tupl.forbid),
            ("ensure", tupl.ensure),
            ("ensure_none", tupl.ensure_none),
        ):
            ops.extend(cond(filter_of(f)) for f in s.get(key, []))
        return None, z.write(*ops, **kw)
    if op == "read":
        return [str(r) for r in z.read(filter_of(s["filter"]), **kw)], ""
    if op == "lookup":
        resources = parse_subject(s["subject"]).can(s["permission"]).all(s["resource_type"]).with_(s.get("context"))
        return list(z.lookup(resources, **kw)), ""
    if op == "lookup_subjects":
        res = parse_object(s["resource"])
        holders = tupl.subjects(s["subject_type"]).can(s["permission"]).on(res.type, res.id).with_(s.get("context"))
        return [str(x) for x in z.lookup_subjects(holders, **kw)], ""
    if op == "expand":
        res = parse_object(s["resource"])
        tree = z.expand(res.type, res.id, s["relation"], **kw)
        subs: set[str] = set()

        def walk_tree(n: tupl.Tree) -> None:
            subs.update(str(x) for x in n.subjects)
            for c in n.children:
                walk_tree(c)

        walk_tree(tree)
        return sorted(subs), ""
    if op == "read_schema":
        return z.read_schema(**kw)
    if op == "write_schema":
        r = z.write_schema(s["schema"], force=s.get("force", False), dry_run=s.get("dry_run", False), **kw)
        return {"orphans": sum(o.count for o in r.orphans), "warnings": len(r.warnings)}, r.token
    raise AssertionError(f"unknown op {op}")


def run_case(path: str, case: dict[str, Any], make: Any, admin_url: str) -> None:
    tokens: dict[str, str] = {}
    admin = make("admin", 0)
    if case.get("schema"):
        tokens["schema"] = admin.write_schema(case["schema"]).token
    if case.get("relationships"):
        tokens["setup"] = admin.grant(*[parse_relationship(r) for r in case["relationships"]])

    def consistency(s: str) -> tupl.Consistency:
        mode, _, tok = s.partition(":")
        if tok.startswith("$"):
            tok = tokens[tok[1:]]
        if mode in ("", "full"):
            return tupl.full()
        if mode == "latest":
            return tupl.latest()
        return {"at_least": tupl.at_least, "exact": tupl.exact}[mode](tok)

    for i, s in enumerate(case["steps"]):
        where = f"{path} step {i} ({s['op']})"
        z = make(s.get("key", "admin"), s.get("page_size", 0)).using(consistency(s.get("consistency", "")))
        kw = {"deadline": time.time() - 1} if s.get("expired_deadline") else {}
        try:
            got, tok = (compared(admin_url), "") if s["op"] == "compared" else call(z, s, kw)
        except TuplError as e:
            if not s.get("error"):
                raise AssertionError(f"{where}: {e}") from e
            assert e.code == s["error"], f"{where}: {e}"
            if s.get("reason"):
                assert e.reason == s["reason"], f"{where}: reason of {e}"
            continue
        assert not s.get("error"), f"{where}: got {got!r}; want error {s['error']}"
        if s.get("save"):
            tokens[s["save"]] = tok
        want = s.get("want", case.get("schema") if s["op"] == "read_schema" else None)
        if want is not None or "want" in s:
            assert json.loads(json.dumps(got)) == want, f"{where}: got {got!r}; want {want!r}"


@pytest.mark.parametrize("path", CASES, ids=[p.name for p in CASES])
def test_conformance(path: Any, start: Any, make: Any) -> None:
    case = json.loads(path.read_text())
    if why := case.get("skip", {}).get("remote"):
        pytest.skip(why)
    server = start({**case.get("server", {}), **case.get("limits", {})})
    run_case(path.name, case, lambda key, n: make(server.url, server.keys[key], page_size=n), server.admin)
