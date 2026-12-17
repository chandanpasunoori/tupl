"""The sync and async clients.

Each operation is written once, as a generator that yields the requests it
needs and gets their replies back; Client and AsyncClient only differ in how
they send. A check is allowed only when the server answers
RESULT_HAS_PERMISSION; any other answer, an unknown one included, is a
denial, and a conditional one is false: decide tells it apart.
"""

from __future__ import annotations

import asyncio
import json
import math
import random
import threading
import time
from collections.abc import AsyncIterator, Callable, Generator, Iterator
from dataclasses import dataclass
from typing import Any, Self

import httpx

from ._types import (
    Caveat,
    CheckRequest,
    Consistency,
    Decision,
    Explanation,
    Filter,
    LookupRequest,
    ObjectRef,
    Orphans,
    Relationship,
    SchemaResult,
    Subject,
    SubjectFilter,
    SubjectsRequest,
    Tree,
    TuplError,
    WriteOp,
    check_consistency,
    check_expiration,
    check_op,
    coerce,
    delete,
    format_expiration,
    invalid,
    latest,
    parse_caveat,
    parse_expiration,
    touch,
)

__version__ = "0.1.0"

ATTEMPTS = 3


def _has_credentials(url: str) -> bool:
    """Whether the URL has a user or a password: an @ between :// and the path."""
    return "@" in url.partition("://")[2].partition("/")[0]


# Socket and lock timeouts overflow past about 292 years of nanoseconds, so a
# longer timeout or deadline saturates at about 31 years.
LONGEST = 1e9

_CODES = {
    "canceled", "unknown", "invalid_argument", "deadline_exceeded", "not_found", "already_exists",
    "permission_denied", "resource_exhausted", "failed_precondition", "aborted", "out_of_range",
    "unimplemented", "internal", "unavailable", "data_loss", "unauthenticated",
}  # fmt: skip


@dataclass(frozen=True)
class _Request:
    kind: str  # "read" is retried on unavailable and aborted; "write" only when nothing was written
    path: str
    body: dict[str, Any]


@dataclass(frozen=True)
class _Item:
    value: Any


# An operation yields _Request (and gets the reply) or _Item (an iterator's
# next value), and returns its result.
Op = Generator[Any, Any, Any]


def _allowed(result: Any) -> bool:
    """The deny-unless-explicit rule: only RESULT_HAS_PERMISSION allows."""
    return result == "RESULT_HAS_PERMISSION"


def _decision_in(m: dict[str, Any]) -> Decision:
    """A check's answer: only RESULT_HAS_PERMISSION allows, only
    RESULT_CONDITIONAL is conditional, and anything else is a denial."""
    result = m.get("result")
    if _allowed(result):
        return Decision("allowed")
    if result == "RESULT_CONDITIONAL":
        return Decision("conditional", _missing_in(m.get("missingContext")))
    return Decision("denied")


def _missing_in(v: Any) -> tuple[str, ...]:
    # Absent is none; anything but a list of names is a reply the server
    # couldn't have sent.
    if v is None:
        return ()
    if isinstance(v, list) and all(isinstance(x, str) for x in v):
        return tuple(v)
    raise TuplError("internal", f"the server sent a missingContext that isn't a list of names: {v!r}")


def _status_code(status: int) -> str:
    """Connect's code for an HTTP status without a Connect error."""
    if status == 400:
        return "internal"
    if status == 401:
        return "unauthenticated"
    if status == 403:
        return "permission_denied"
    if status == 404:
        return "unimplemented"
    if status in (429, 502, 503, 504):
        return "unavailable"
    return "unknown"


def _reply(status: int, headers: httpx.Headers, content: bytes) -> dict[str, Any]:
    """The message of a reply, or the error it is, read as Connect reads it."""
    request_id = headers.get("tupl-request-id", "")
    is_json = headers.get("content-type", "").lower().startswith("application/json")
    m: Any = None
    if is_json:
        try:
            m = json.loads(content)
        except ValueError:
            m = None
    if not 200 <= status < 300:
        # A Connect error is a JSON object in a reply labelled JSON. Anything
        # else, such as a proxy's page, gets Connect's code for the status,
        # and its headers count for nothing.
        if not isinstance(m, dict):
            raise TuplError(_status_code(status), f"HTTP {status}", "", request_id)
        code = m.get("code") if m.get("code") in _CODES else "unknown"
        message = m.get("message") if isinstance(m.get("message"), str) else f"HTTP {status}"
        raise TuplError(code, message, headers.get("tupl-error-reason", ""), request_id)
    if not is_json:
        raise TuplError(
            "unknown",
            f"the server sent HTTP {status} with Content-Type {headers.get('content-type', 'none')}",
            "",
            request_id,
        )
    if not isinstance(m, dict):
        raise TuplError("internal", "the server's reply isn't a JSON object", "", request_id)
    return m


def _retryable(kind: str, err: TuplError, sent: bool) -> bool:
    # A read can always be sent again. A write only when nothing was
    # written: the server aborted it because the schema changed, or no
    # connection was made. An unavailable after a write was sent is an
    # unknown outcome: a retry could undo a revoke made in between.
    if err.code == "aborted":
        return kind == "read" or err.reason == "schema_changed"
    return err.code == "unavailable" and (kind == "read" or not sent)


def _transport_error(e: httpx.HTTPError) -> tuple[TuplError, bool]:
    """The error a failed exchange is, and whether the request was sent."""
    if isinstance(e, httpx.TimeoutException):
        return TuplError("deadline_exceeded", "the call's deadline passed"), True
    # A connection that was never made means nothing was sent.
    return TuplError("unavailable", f"{type(e).__name__}: {e}"), not isinstance(e, httpx.ConnectError)


# Wire conversions: the server's JSON, field by field.


def _subject_out(s: Subject) -> dict[str, str]:
    out = {"type": s.type, "id": s.id}
    if s.relation:
        out["relation"] = s.relation
    return out


def _legacy_out(r: CheckRequest) -> dict[str, bool]:
    # True and False are both decisions, so the field is there only when set.
    return {} if r.legacy_allowed is None else {"legacyAllowed": r.legacy_allowed}


def _context_out(context: dict[str, Any] | None) -> dict[str, Any]:
    # A request's caveat context, there only when it has a parameter.
    return {"context": context} if context else {}


def _caveat_out(c: Caveat) -> dict[str, Any]:
    return {"name": c.name, **_context_out(c.context)}


def _object_out(o: ObjectRef) -> dict[str, str]:
    return {"type": o.type, "id": o.id}


def _relationship_out(r: Relationship) -> dict[str, Any]:
    out: dict[str, Any] = {
        "resource": _object_out(r.resource),
        "relation": r.relation,
        "subject": _subject_out(r.subject),
    }
    # Only when it is set, in UTC, as the server keeps it.
    if r.expires_at is not None:
        out["expiresAt"] = format_expiration(check_expiration(r.expires_at, "a relationship"))
    if r.caveat is not None:
        out["caveat"] = _caveat_out(r.caveat)
    return out


def _filter_out(f: Filter) -> dict[str, Any]:
    out: dict[str, Any] = {}
    if f.resource_type:
        out["resourceType"] = f.resource_type
    if f.resource_id:
        out["resourceId"] = f.resource_id
    if f.relation:
        out["relation"] = f.relation
    if f.subject is not None:
        s: dict[str, Any] = {"type": f.subject.type}
        if f.subject.id:
            s["id"] = f.subject.id
        # An empty relation is meaningful: plain subjects only.
        if f.subject.relation is not None:
            s["relation"] = f.subject.relation
        if f.subject.non_wildcard:
            s["nonWildcard"] = True
        out["subject"] = s
    return out


def _object_in(o: Any) -> ObjectRef:
    o = o or {}
    return ObjectRef(o.get("type", ""), o.get("id", ""))


def _subject_in(s: Any) -> Subject:
    s = s or {}
    return Subject(s.get("type", ""), s.get("id", ""), s.get("relation", ""))


def _relationship_in(r: dict[str, Any]) -> Relationship:
    return Relationship(
        _object_in(r.get("resource")),
        r.get("relation", ""),
        _subject_in(r.get("subject")),
        parse_expiration(r.get("expiresAt")),
        parse_caveat(r.get("caveat")),
    )


def _filter_in(f: dict[str, Any]) -> Filter:
    s = f.get("subject")
    sub = None
    if s is not None:
        sub = SubjectFilter(s.get("type", ""), s.get("id", ""), s.get("relation"), bool(s.get("nonWildcard")))
    return Filter(f.get("resourceType", ""), f.get("resourceId", ""), f.get("relation", ""), sub)


def _explanation_in(e: dict[str, Any]) -> Explanation:
    return Explanation(
        kind=e.get("kind", ""),
        allowed=bool(e.get("allowed")),
        object=_object_in(e["object"]) if e.get("object") else None,
        relation=e.get("relation", ""),
        expr=e.get("expr", ""),
        relationship=e.get("relationship", ""),
        note=e.get("note", ""),
        children=tuple(_explanation_in(c) for c in e.get("children", [])),
        more=e.get("more", 0),
        conditional=bool(e.get("conditional")),
    )


def _tree_in(t: dict[str, Any]) -> Tree:
    return Tree(
        kind=t.get("kind", ""),
        object=_object_in(t["object"]) if t.get("object") else None,
        relation=t.get("relation", ""),
        expr=t.get("expr", ""),
        subjects=tuple(_subject_in(s) for s in t.get("subjects", [])),
        children=tuple(_tree_in(c) for c in t.get("children", [])),
    )


def _consistency_out(c: Consistency) -> dict[str, Any]:
    if c.mode == "at_least":
        return {"atLeastAsFresh": c.token}
    if c.mode == "exact":
        return {"atExactSnapshot": c.token}
    if c.mode == "full":
        return {"fullyConsistent": True}
    return {"minimizeLatency": True}


class _GaveUp(Exception):
    """The caller's deadline passed while the worker was still working."""


class _Base:
    """What both clients share: settings, and the operations."""

    def __init__(
        self, url: str, key: str | None, timeout: float, page_size: int, retry_backoff: float, consistency: Consistency
    ) -> None:
        # Any error leaving here clears key first: a traceback printed with
        # its locals (pytest --showlocals, crash reporters) must not show it.
        try:
            if not isinstance(url, str):
                raise invalid("the url must be a str")
            # A bad URL is the caller's mistake, not a server that's down: it
            # fails here, and is never retried.
            try:
                parsed = httpx.URL(url)
            except httpx.InvalidURL:
                parsed = None
            # A path prefix is fine; a query or a fragment would end up before
            # the path, and a user or password would stand in for the key
            # (httpx would send them as Basic auth). The message never shows
            # the URL, which may hold a password.
            if (
                parsed is None
                or parsed.scheme not in ("http", "https")
                or not parsed.host
                or "?" in url
                or "#" in url
                or _has_credentials(url)
            ):
                raise invalid(
                    "the URL must be http:// or https:// with a host, and no user, password, query or fragment"
                ) from None
            if key is not None and not isinstance(key, str):
                raise invalid("the key must be a str")
            # A key is visible ASCII (0x21-0x7E), all the server puts in one; the
            # message never shows the key, nor where in it the bad character was.
            if key is not None and any(not 0x21 <= ord(ch) <= 0x7E for ch in key):
                raise invalid(
                    "the key must be visible ASCII, with no space or control character; a key read from a file may end in a newline"
                ) from None
            for name, v in (("timeout", timeout), ("retry_backoff", retry_backoff)):
                # "not v > 0" refuses NaN, which fails every comparison; inf is fine.
                if isinstance(v, bool) or not isinstance(v, (int, float)) or not v > 0:
                    raise invalid(f"{name} must be a positive number of seconds")
            if isinstance(page_size, bool) or not isinstance(page_size, int) or page_size < 0:
                raise invalid("page_size must be a non-negative int")
            self._url = url.rstrip("/")
            self._timeout = float(timeout)
            self._page_size = page_size
            self._backoff = float(retry_backoff)
            self._consistency = check_consistency(consistency)
        except TuplError:
            key = None
            raise
        secret = key or ""

        # The key lives only in this closure, so printing the client, or a
        # traceback's locals, never shows it.
        def auth(request: httpx.Request) -> None:
            if secret:
                request.headers["Authorization"] = f"Bearer {secret}"

        self._auth: Callable[[httpx.Request], None] = auth

    def __repr__(self) -> str:
        return f"tupl.{type(self).__name__}({self._url!r})"

    def _view(self, c: Consistency) -> Any:
        view = object.__new__(type(self))
        view.__dict__.update(self.__dict__)
        view._consistency = check_consistency(c)
        return view

    def _build(self, r: _Request, left: float) -> httpx.Request:
        ms = math.ceil(left * 1000)
        request = self._http.build_request(  # type: ignore[attr-defined]
            "POST",
            f"{self._url}/tupl.v1.{r.path}",
            content=json.dumps(r.body).encode(),
            headers={
                "Content-Type": "application/json",
                "Connect-Protocol-Version": "1",
                "User-Agent": f"tupl-python/{__version__}",
            },
            timeout=left,
        )
        # Connect allows 10 digits; past that, as connect-go does, the header is left off.
        if ms <= 9_999_999_999:
            request.headers["Connect-Timeout-Ms"] = str(ms)
        self._auth(request)
        return request

    def _deadline(self, deadline: float | None) -> float:
        """The call's deadline on the monotonic clock: the timeout, or deadline
        (a time.time() value) if sooner. Converted once, so a step of the wall
        clock can't stretch or cut the call."""
        if deadline is not None and (
            isinstance(deadline, bool) or not isinstance(deadline, (int, float)) or math.isnan(deadline)
        ):
            raise invalid("deadline must be a time.time() value")
        now = time.monotonic()
        d = now + min(self._timeout, LONGEST)
        return d if deadline is None else min(d, now + (deadline - time.time()))

    def _wait(self, attempt: int) -> float:
        # Full jitter: a random wait up to base * 2^(attempt-1), capped at 2s.
        return random.uniform(0, min(self._backoff * 2 ** (attempt - 1), 2.0))

    # The operations.

    def _check_op(self, req: Any, explain: bool, decide: bool = False) -> Op:
        r = coerce(CheckRequest, req)
        body = {
            "consistency": _consistency_out(self._consistency),
            "resource": _object_out(r.resource),
            "permission": r.permission,
            "subject": _subject_out(r.subject),
            "explain": explain,
            **_legacy_out(r),
            **_context_out(r.context),
        }
        m = yield _Request("read", "PermissionsService/Check", body)
        if explain:
            return _allowed(m.get("result")), (_explanation_in(m["explanation"]) if m.get("explanation") else None)
        if decide:
            return _decision_in(m)
        return _allowed(m.get("result"))

    def _check_all_op(self, reqs: Any) -> Op:
        if not isinstance(reqs, (list, tuple)):
            raise invalid("check_all takes a list of checks")
        rs = [coerce(CheckRequest, r) for r in reqs]
        items = [
            {
                "resource": _object_out(r.resource),
                "permission": r.permission,
                "subject": _subject_out(r.subject),
                **_legacy_out(r),
                **_context_out(r.context),
            }
            for r in rs
        ]
        m = yield _Request(
            "read", "PermissionsService/BulkCheck", {"consistency": _consistency_out(self._consistency), "items": items}
        )
        results = m.get("results") or []
        if len(results) != len(rs):
            raise TuplError("internal", f"the server answered {len(results)} of {len(rs)} checks")
        out = []
        for i, r in enumerate(results):
            if r.get("error"):
                e = r["error"]
                raise TuplError(e.get("code") or "unknown", f"check {i}: {e.get('message', '')}", e.get("reason", ""))
            out.append(_allowed(r.get("result")))
        return out

    def _write_op(self, ops: Any) -> Op:
        if not isinstance(ops, (list, tuple)):
            raise invalid("write takes write ops")
        body: dict[str, list[Any]] = {"updates": [], "preconditions": [], "postconditions": []}
        for o in (check_op(x) for x in ops):
            if o.kind in ("touch", "create", "delete"):
                for r in o.relationships:
                    body["updates"].append({"op": f"OP_{o.kind.upper()}", "relationship": _relationship_out(r)})
            else:
                assert o.filter is not None
                must = "MUST_MATCH" if o.kind in ("require", "ensure") else "MUST_NOT_MATCH"
                where = "preconditions" if o.kind in ("require", "forbid") else "postconditions"
                body[where].append({"filter": _filter_out(o.filter), "must": must})
        m = yield _Request("write", "RelationshipsService/WriteRelationships", body)
        return m.get("writtenAt", "")

    def _pages_op(self, path: str, body: dict[str, Any], items: Callable[[dict[str, Any]], list[Any]]) -> Op:
        cursor = ""
        while True:
            page = {
                **body,
                "consistency": _consistency_out(self._consistency),
                "limit": self._page_size,
                "cursor": cursor,
            }
            m = yield _Request("read", path, page)
            for x in items(m):
                yield _Item(x)
            nxt = m.get("nextCursor", "")
            if not nxt:
                return None
            # A server that answers with the cursor it was sent would make this
            # page forever. Ours always moves it: it encodes the last key.
            if nxt == cursor:
                raise TuplError(
                    "internal", "the server answered with the cursor it was sent, so the read would never end"
                )
            cursor = nxt

    def _read_op(self, f: Any) -> Op:
        fl = coerce(Filter, f)
        return self._pages_op(
            "RelationshipsService/ReadRelationships",
            {"filter": _filter_out(fl)},
            lambda m: [_relationship_in(r) for r in m.get("relationships", [])],
        )

    def _lookup_op(self, req: Any) -> Op:
        r = coerce(LookupRequest, req)
        body = {
            "resourceType": r.resource_type,
            "permission": r.permission,
            "subject": _subject_out(r.subject),
            **_context_out(r.context),
        }
        return self._pages_op("PermissionsService/LookupResources", body, lambda m: list(m.get("resourceIds", [])))

    def _lookup_subjects_op(self, req: Any) -> Op:
        r = coerce(SubjectsRequest, req)
        body = {
            "resource": _object_out(r.resource),
            "permission": r.permission,
            "subjectType": r.subject_type,
            **_context_out(r.context),
        }

        def items(m: dict[str, Any]) -> list[Subject]:
            out = [Subject(r.subject_type, i) for i in m.get("subjectIds", [])]
            if not m.get("nextCursor") and m.get("everyoneElse"):
                out.append(Subject(r.subject_type, "*"))
            return out

        return self._pages_op("PermissionsService/LookupSubjects", body, items)

    def _expand_op(self, type: Any, id: Any, relation: Any) -> Op:
        if not all(isinstance(x, str) for x in (type, id, relation)):
            raise invalid("expand takes a type, an id and a relation")
        body = {
            "consistency": _consistency_out(self._consistency),
            "resource": {"type": type, "id": id},
            "relation": relation,
        }
        m = yield _Request("read", "PermissionsService/Expand", body)
        return _tree_in(m.get("tree") or {})

    def _read_schema_op(self) -> Op:
        m = yield _Request("read", "SchemaService/ReadSchema", {"consistency": _consistency_out(self._consistency)})
        return m.get("schema", ""), m.get("readAt", "")

    def _write_schema_op(self, schema: Any, force: Any, dry_run: Any) -> Op:
        if not isinstance(schema, str):
            raise invalid("write_schema takes the schema's text")
        if not isinstance(force, bool) or not isinstance(dry_run, bool):
            raise invalid("force and dry_run must be bools")
        m = yield _Request("write", "SchemaService/WriteSchema", {"schema": schema, "force": force, "dryRun": dry_run})
        return SchemaResult(
            token=m.get("writtenAt", ""),
            warnings=tuple(m.get("warnings", [])),
            orphans=tuple(
                Orphans(
                    g.get("reason", ""),
                    _filter_in(g.get("filter") or {}),
                    g.get("count", 0),
                    tuple(_relationship_in(r) for r in g.get("sample", [])),
                )
                for g in m.get("orphans", [])
            ),
        )


class Client(_Base):
    """A connection to a tupl server.

        z = Client("http://localhost:8080", key=os.environ["TUPL_KEY"])
        tok = z.grant(user("alice").as_("editor").on("document", "readme"))
        ok = z.using(at_least(tok)).check(user("alice").can("edit").on("document", "readme"))

    Every request has a timeout (10s by default; for an iterator, each page).
    Reads are retried on unavailable and aborted; writes only when nothing
    was written. Each method takes deadline=, a time.time() value, to end the
    call sooner.
    """

    def __init__(
        self,
        url: str,
        key: str | None = None,
        *,
        timeout: float = 10.0,
        page_size: int = 0,
        retry_backoff: float = 0.1,
        transport: httpx.BaseTransport | None = None,
        consistency: Consistency | None = None,
    ) -> None:
        try:
            super().__init__(url, key, timeout, page_size, retry_backoff, consistency or latest())
        except TuplError:
            key = None  # so a traceback's locals don't show it
            raise
        self._http = httpx.Client(transport=transport)

    def close(self) -> None:
        self._http.close()

    def __enter__(self) -> Self:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()

    def using(self, c: Consistency) -> Client:
        """A view of the client whose reads have consistency c."""
        return self._view(c)

    def _exchange(self, request: httpx.Request, deadline: float) -> tuple[int, httpx.Headers, bytes]:
        """Sends request and reads the reply, ending at the deadline however
        slowly the reply comes. httpx's timeouts bound each read, not the
        whole exchange, so it runs on a worker thread that is waited for
        only until the deadline, and told to stop then: it closes the
        connection at its next chunk."""
        out: dict[str, Any] = {}
        done, stop = threading.Event(), threading.Event()

        # httpcore calls the trace at each step: the connect (a slow DNS
        # lookup included), sending the request, reading the reply. Once the
        # caller has given up, it stops the worker as a step starts, so a
        # write the caller was told failed is never sent later. Never at a
        # close: that would keep the connection out of the pool, open.
        def trace(event: str, _info: dict[str, Any]) -> None:
            if stop.is_set() and event.endswith(".started") and "close" not in event:
                raise _GaveUp

        request.extensions["trace"] = trace

        def work() -> None:
            try:
                resp = self._http.send(request, stream=True)
                try:
                    body = []
                    for chunk in resp.iter_bytes():
                        if stop.is_set():
                            return
                        body.append(chunk)
                    out["reply"] = (resp.status_code, resp.headers, b"".join(body))
                finally:
                    resp.close()
            except Exception as e:  # noqa: BLE001 - re-raised in the caller's thread
                out["error"] = e
            finally:
                done.set()

        threading.Thread(target=work, daemon=True).start()
        if not done.wait(max(0.0, deadline - time.monotonic())):
            stop.set()
            raise TuplError("deadline_exceeded", "the call's deadline passed")
        if "error" in out:
            raise out["error"]
        return out["reply"]

    def _send(self, r: _Request, deadline: float) -> dict[str, Any]:
        for attempt in range(1, ATTEMPTS + 1):
            left = deadline - time.monotonic()
            if left <= 0:
                raise TuplError("deadline_exceeded", "the call's deadline passed")
            try:
                return _reply(*self._exchange(self._build(r, left), deadline))
            except httpx.HTTPError as e:
                err, sent = _transport_error(e)
            except TuplError as e:
                err, sent = e, True
            if attempt == ATTEMPTS or not _retryable(r.kind, err, sent):
                raise err from None
            wait = self._wait(attempt)
            if time.monotonic() + wait >= deadline:
                raise err from None
            time.sleep(wait)
        raise AssertionError("unreachable")

    def _run(self, op: Op, deadline: float | None) -> Any:
        d = self._deadline(deadline)
        try:
            r = next(op)
            while True:
                r = op.send(self._send(r, d))
        except StopIteration as stop:
            return stop.value

    def _iterate(self, op: Op, deadline: float | None) -> Iterator[Any]:
        reply = None
        while True:
            try:
                x = op.send(reply)
            except StopIteration:
                return
            if isinstance(x, _Item):
                reply = None
                yield x.value
            else:
                # Each page has its own timeout.
                reply = self._send(x, self._deadline(deadline))

    def check(self, req: CheckRequest, *, deadline: float | None = None) -> bool:
        """Whether the request is allowed. A conditional answer is False:
        decide tells it from a denial."""
        return self._run(self._check_op(req, False), deadline)

    def decide(self, req: CheckRequest, *, deadline: float | None = None) -> Decision:
        """The request's answer: allowed, denied, or conditional with the
        caveat parameters its context lacks."""
        return self._run(self._check_op(req, False, decide=True), deadline)

    def explain(self, req: CheckRequest, *, deadline: float | None = None) -> tuple[bool, Explanation | None]:
        """Whether the request is allowed, and why."""
        return self._run(self._check_op(req, True), deadline)

    def check_all(self, reqs: list[CheckRequest], *, deadline: float | None = None) -> list[bool]:
        """Answers several requests at one revision. Fails if any fails."""
        return self._run(self._check_all_op(reqs), deadline)

    def grant(self, *rels: Relationship, deadline: float | None = None) -> str:
        """Writes relationships, leaving existing ones in place. Returns the write's token."""
        return self.write(touch(*rels), deadline=deadline)

    def revoke(self, *rels: Relationship, deadline: float | None = None) -> str:
        """Deletes relationships; missing ones are ignored. Returns the write's token."""
        return self.write(delete(*rels), deadline=deadline)

    def write(self, *ops: WriteOp, deadline: float | None = None) -> str:
        """Applies updates and conditions atomically. Returns the write's token."""
        return self._run(self._write_op(ops), deadline)

    def read(self, f: Filter, *, deadline: float | None = None) -> Iterator[Relationship]:
        """The relationships that match f, in key order."""
        return self._iterate(self._read_op(f), deadline)

    def lookup(self, req: LookupRequest, *, deadline: float | None = None) -> Iterator[str]:
        """The ids of the resources the request's subject has the permission on, in id order."""
        return self._iterate(self._lookup_op(req), deadline)

    def lookup_subjects(self, req: SubjectsRequest, *, deadline: float | None = None) -> Iterator[Subject]:
        """The subjects of the request's type with the permission on its resource, in id order.
        A last subject with id "*" means every other subject of the type has it too."""
        return self._iterate(self._lookup_subjects_op(req), deadline)

    def expand(self, type: str, id: str, relation: str, *, deadline: float | None = None) -> Tree:
        """The tree of a relation or permission on an object."""
        return self._run(self._expand_op(type, id, relation), deadline)

    def read_schema(self, *, deadline: float | None = None) -> tuple[str, str]:
        """The schema's text, and the token it was read at."""
        return self._run(self._read_schema_op(), deadline)

    def write_schema(
        self, schema: str, *, force: bool = False, dry_run: bool = False, deadline: float | None = None
    ) -> SchemaResult:
        """Stores a new schema. It fails if the change orphans stored relationships, unless force."""
        return self._run(self._write_schema_op(schema, force, dry_run), deadline)


class AsyncClient(_Base):
    """The asyncio form of Client, with the same methods, awaited."""

    def __init__(
        self,
        url: str,
        key: str | None = None,
        *,
        timeout: float = 10.0,
        page_size: int = 0,
        retry_backoff: float = 0.1,
        transport: httpx.AsyncBaseTransport | None = None,
        consistency: Consistency | None = None,
    ) -> None:
        try:
            super().__init__(url, key, timeout, page_size, retry_backoff, consistency or latest())
        except TuplError:
            key = None  # so a traceback's locals don't show it
            raise
        self._http = httpx.AsyncClient(transport=transport)

    async def aclose(self) -> None:
        await self._http.aclose()

    async def __aenter__(self) -> Self:
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()

    def using(self, c: Consistency) -> AsyncClient:
        """A view of the client whose reads have consistency c."""
        return self._view(c)

    async def _send(self, r: _Request, deadline: float) -> dict[str, Any]:
        for attempt in range(1, ATTEMPTS + 1):
            left = deadline - time.monotonic()
            if left <= 0:
                raise TuplError("deadline_exceeded", "the call's deadline passed")
            try:
                async with asyncio.timeout(left):
                    resp = await self._http.send(self._build(r, left))
                return _reply(resp.status_code, resp.headers, resp.content)
            except TimeoutError:
                err, sent = TuplError("deadline_exceeded", "the call's deadline passed"), True
            except httpx.HTTPError as e:
                err, sent = _transport_error(e)
            except TuplError as e:
                err, sent = e, True
            if attempt == ATTEMPTS or not _retryable(r.kind, err, sent):
                raise err from None
            wait = self._wait(attempt)
            if time.monotonic() + wait >= deadline:
                raise err from None
            await asyncio.sleep(wait)
        raise AssertionError("unreachable")

    async def _run(self, op: Op, deadline: float | None) -> Any:
        d = self._deadline(deadline)
        try:
            r = next(op)
            while True:
                r = op.send(await self._send(r, d))
        except StopIteration as stop:
            return stop.value

    async def _iterate(self, op: Op, deadline: float | None) -> AsyncIterator[Any]:
        reply = None
        while True:
            try:
                x = op.send(reply)
            except StopIteration:
                return
            if isinstance(x, _Item):
                reply = None
                yield x.value
            else:
                reply = await self._send(x, self._deadline(deadline))

    async def check(self, req: CheckRequest, *, deadline: float | None = None) -> bool:
        return await self._run(self._check_op(req, False), deadline)

    async def decide(self, req: CheckRequest, *, deadline: float | None = None) -> Decision:
        return await self._run(self._check_op(req, False, decide=True), deadline)

    async def explain(self, req: CheckRequest, *, deadline: float | None = None) -> tuple[bool, Explanation | None]:
        return await self._run(self._check_op(req, True), deadline)

    async def check_all(self, reqs: list[CheckRequest], *, deadline: float | None = None) -> list[bool]:
        return await self._run(self._check_all_op(reqs), deadline)

    async def grant(self, *rels: Relationship, deadline: float | None = None) -> str:
        return await self.write(touch(*rels), deadline=deadline)

    async def revoke(self, *rels: Relationship, deadline: float | None = None) -> str:
        return await self.write(delete(*rels), deadline=deadline)

    async def write(self, *ops: WriteOp, deadline: float | None = None) -> str:
        return await self._run(self._write_op(ops), deadline)

    def read(self, f: Filter, *, deadline: float | None = None) -> AsyncIterator[Relationship]:
        return self._iterate(self._read_op(f), deadline)

    def lookup(self, req: LookupRequest, *, deadline: float | None = None) -> AsyncIterator[str]:
        return self._iterate(self._lookup_op(req), deadline)

    def lookup_subjects(self, req: SubjectsRequest, *, deadline: float | None = None) -> AsyncIterator[Subject]:
        return self._iterate(self._lookup_subjects_op(req), deadline)

    async def expand(self, type: str, id: str, relation: str, *, deadline: float | None = None) -> Tree:
        return await self._run(self._expand_op(type, id, relation), deadline)

    async def read_schema(self, *, deadline: float | None = None) -> tuple[str, str]:
        return await self._run(self._read_schema_op(), deadline)

    async def write_schema(
        self, schema: str, *, force: bool = False, dry_run: bool = False, deadline: float | None = None
    ) -> SchemaResult:
        return await self._run(self._write_schema_op(schema, force, dry_run), deadline)
