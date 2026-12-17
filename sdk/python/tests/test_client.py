"""The client against fake transports and real sockets. Every test runs for
the sync client and the async one (the make fixture)."""

from __future__ import annotations

import asyncio
import importlib.metadata
import json
import pprint
import socket
import threading
import time
import traceback
from collections.abc import Callable
from datetime import UTC, date, datetime, timedelta, timezone
from typing import Any

import httpx
import pytest

import tupl
from tupl import TuplError

from .conftest import CONFORMANCE

KEY = "tupl_THISKEYMUSTNEVERBEPRINTED"
ALICE_EDITS = tupl.user("alice").can("edit").on("document", "readme")
REL = tupl.user("a").as_("owner").on("document", "x")


class Fake:
    """A transport that answers each request from reply(n, path, body) and
    records it. reply may raise, as a failing connection does."""

    def __init__(self, reply: Callable[[int, str, dict[str, Any]], httpx.Response]) -> None:
        self.requests: list[httpx.Request] = []
        self.transport = httpx.MockTransport(self._handle)
        self._reply = reply
        self._lock = threading.Lock()

    def _handle(self, request: httpx.Request) -> httpx.Response:
        with self._lock:
            self.requests.append(request)
            n = len(self.requests)
        return self._reply(n, request.url.path, json.loads(request.content or b"{}"))


def reply(body: Any = None, status: int = 200, headers: dict[str, str] | None = None) -> httpx.Response:
    return httpx.Response(status, json=body if body is not None else {}, headers=headers)


# A response object can be sent once, so these make a new one each time.
def UNAVAILABLE() -> httpx.Response:
    return reply({"code": "unavailable", "message": "down"}, 503)


def ABORTED() -> httpx.Response:
    return reply({"code": "aborted", "message": "schema changed"}, 409, {"Tupl-Error-Reason": "schema_changed"})


def OK() -> httpx.Response:
    return reply(
        {"result": "RESULT_HAS_PERMISSION", "results": [{"result": "RESULT_HAS_PERMISSION"}], "writtenAt": "tok"}
    )


def client(make: Any, fake: Fake, **kw: Any) -> Any:
    return make("http://tupl.test", KEY, transport=fake.transport, retry_backoff=0.001, **kw)


@pytest.mark.parametrize(
    "result", ["RESULT_UNSPECIFIED", "RESULT_CONDITIONAL", "RESULT_NO_PERMISSION", "RESULT_SURPRISE", 7, None]
)
def test_deny_unless_explicit(make: Any, result: Any) -> None:
    """Only RESULT_HAS_PERMISSION allows, whatever allowed says: an unknown
    name, an unknown number and a missing result are denials."""

    def answer(_n: int, path: str, _b: dict[str, Any]) -> httpx.Response:
        item = {"allowed": True} if result is None else {"result": result, "allowed": True}
        return reply({"results": [item, item]} if path.endswith("/BulkCheck") else item)

    c = client(make, Fake(answer))
    assert c.check(ALICE_EDITS) is False
    assert c.explain(ALICE_EDITS)[0] is False
    assert c.check_all([ALICE_EDITS, ALICE_EDITS]) == [False, False]
    assert c.decide(ALICE_EDITS).result == ("conditional" if result == "RESULT_CONDITIONAL" else "denied")


def test_allowed(make: Any) -> None:
    assert client(make, Fake(lambda *_: reply({"result": "RESULT_HAS_PERMISSION"}))).check(ALICE_EDITS) is True


def closed_port() -> str:
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return f"http://127.0.0.1:{port}"


def test_key_never_printed(make: Any) -> None:
    """The key appears in no printed form of a client, and in nothing an
    error prints, its traceback's locals included."""
    denied = Fake(lambda *_: reply({"code": "unauthenticated", "message": "no such key"}, 401))
    c = client(make, denied)
    printed = []
    for v in (c, c.using(tupl.full()), {"holder": c}, [c]):
        printed += [repr(v), str(v), f"{v!r} {v!s}", pprint.pformat(v), repr(getattr(v, "__dict__", None))]
    real = c if isinstance(c, tupl.Client) else c._ac
    printed.append(repr(vars(real)))

    errors: list[TuplError] = []
    for call in (
        lambda: c.check(ALICE_EDITS),
        lambda: client(make, Fake(lambda *_: UNAVAILABLE())).grant(REL),
        lambda: client(make, Fake(lambda *_: (_ for _ in ()).throw(httpx.ReadTimeout("slow")))).check(ALICE_EDITS),
        lambda: c.check(ALICE_EDITS, deadline=time.time() - 1),
        lambda: make(closed_port(), KEY, retry_backoff=0.001).check(ALICE_EDITS),
    ):
        with pytest.raises(TuplError) as info:
            call()
        errors.append(info.value)
    for e in errors:
        printed += [str(e), repr(e), "".join(traceback.format_exception(e))]
        printed += list(traceback.TracebackException(type(e), e, e.__traceback__, capture_locals=True).format())
    for p in printed:
        assert "THISKEY" not in p, f"the key is printed: {p}"
    # It is sent, though.
    assert denied.requests[0].headers["authorization"] == f"Bearer {KEY}"


def refused(_n: int, _p: str, _b: dict[str, Any]) -> httpx.Response:
    raise httpx.ConnectError("[Errno 61] Connection refused")


WRITES: dict[str, Callable[[Any], Any]] = {
    "touch": lambda c: c.grant(REL),
    "delete": lambda c: c.revoke(REL),
    "create": lambda c: c.write(tupl.create(REL)),
    "require": lambda c: c.write(tupl.touch(REL), tupl.require(tupl.match("document", "x", "owner"))),
    "forbid": lambda c: c.write(tupl.touch(REL), tupl.forbid(tupl.match("document", "x", "owner"))),
    "ensure": lambda c: c.write(tupl.delete(REL), tupl.ensure(tupl.match("document", "x", "owner"))),
    "schema": lambda c: c.write_schema("definition user {}"),
}
READS: dict[str, Callable[[Any], Any]] = {
    "check": lambda c: c.check(ALICE_EDITS),
    "check_all": lambda c: c.check_all([ALICE_EDITS]),
}

# (name, reply for the nth request, requests the server gets, whether the call succeeds)
READ_OUTCOMES = [
    ("recovers from unavailable", lambda n: UNAVAILABLE() if n <= 2 else OK(), 3, True),
    ("gives up after 3", lambda n: UNAVAILABLE(), 3, False),
    ("retries aborted", lambda n: ABORTED() if n <= 1 else OK(), 2, True),
    ("retries a refused connection", "refuse", 1, True),
    ("doesn't retry permission denied", lambda n: reply({"code": "permission_denied", "message": "no"}, 403), 1, False),
]
WRITE_OUTCOMES = [
    # The server applied the write and the reply was lost: a retry could
    # undo a revoke made in between.
    ("isn't retried after an unknown outcome", lambda n: UNAVAILABLE(), 1, False),
    ("is retried when never sent", "refuse", 1, True),
    ("is retried after aborted for a schema change", lambda n: ABORTED() if n <= 1 else OK(), 2, True),
    (
        "isn't retried after an aborted without the reason",
        lambda n: reply({"code": "aborted", "message": "x"}, 409),
        1,
        False,
    ),
]


def run_outcome(make: Any, call: Callable[[Any], Any], outcome: Any, received: int, succeeds: bool) -> None:
    sent = []

    def answer(n: int, _p: str, _b: dict[str, Any]) -> httpx.Response:
        if outcome == "refuse" and n <= 2:
            refused(n, _p, _b)
        sent.append(n)
        return OK() if outcome == "refuse" else outcome(len(sent))

    fake = Fake(answer)
    try:
        call(client(make, fake))
        ok = True
    except TuplError:
        ok = False
    assert (len(sent), ok) == (received, succeeds)


@pytest.mark.parametrize("name,outcome,received,succeeds", READ_OUTCOMES, ids=[o[0] for o in READ_OUTCOMES])
@pytest.mark.parametrize("call", READS.values(), ids=READS.keys())
def test_read_retries(make: Any, call: Any, name: str, outcome: Any, received: int, succeeds: bool) -> None:
    run_outcome(make, call, outcome, received, succeeds)


@pytest.mark.parametrize("name,outcome,received,succeeds", WRITE_OUTCOMES, ids=[o[0] for o in WRITE_OUTCOMES])
@pytest.mark.parametrize("call", WRITES.values(), ids=WRITES.keys())
def test_write_retries(make: Any, call: Any, name: str, outcome: Any, received: int, succeeds: bool) -> None:
    run_outcome(make, call, outcome, received, succeeds)


def test_retry_stops_at_deadline(make: Any) -> None:
    c = make("http://tupl.test", KEY, transport=Fake(lambda *_: UNAVAILABLE()).transport, retry_backoff=2.0)
    # The first wait is uniform up to 2s, so about 1 call in 20 sleeps less
    # than the 100ms and tries again with almost no time left: then
    # deadline_exceeded is as right as unavailable. What matters is the time,
    # over eight calls: a wait slept anyway runs past 0.8s on at least one of
    # them 99.9% of the time, while a shared CI machine can stall a call for
    # half a second.
    for i in range(8):
        start = time.time()
        with pytest.raises(TuplError) as info:
            c.check(ALICE_EDITS, deadline=time.time() + 0.1)
        assert info.value.code in ("unavailable", "deadline_exceeded")
        assert time.time() - start < 0.8, f"call {i}"


def test_timeout_header(make: Any) -> None:
    """The server is told the time left."""
    fake = Fake(lambda *_: reply({}))
    client(make, fake, timeout=0.2).check(ALICE_EDITS)
    ms = int(fake.requests[0].headers["connect-timeout-ms"])
    assert 0 < ms <= 200
    client(make, fake).check(ALICE_EDITS)
    assert 9000 < int(fake.requests[1].headers["connect-timeout-ms"]) <= 10000


def test_timeout_header_is_what_is_left(make: Any) -> None:
    """Connect-Timeout-Ms is what is left: of a deadline sooner than the
    timeout, and of the call on a retry."""
    fake = Fake(lambda *_: reply({}))
    client(make, fake).check(ALICE_EDITS, deadline=time.time() + 2)
    assert 1000 < int(fake.requests[0].headers["connect-timeout-ms"]) <= 2000

    def slow_then_ok(n: int, _p: str, _b: dict[str, Any]) -> httpx.Response:
        if n == 1:
            time.sleep(0.3)
            return UNAVAILABLE()
        return reply({})

    retried = Fake(slow_then_ok)
    client(make, retried, timeout=5).check(ALICE_EDITS)
    first, second = (int(r.headers["connect-timeout-ms"]) for r in retried.requests)
    assert 4500 < first <= 5000 and 0 < second <= 4700, (first, second)


@pytest.mark.parametrize("timeout", [200 * 86400.0, float("inf"), 1e12])
def test_a_very_long_timeout_works(make: Any, timeout: float) -> None:
    """A timeout past what a timer holds, or past 10 digits of ms, works as a
    long one: no header (as connect-go does), and no OverflowError."""
    fake = Fake(lambda *_: reply({"result": "RESULT_HAS_PERMISSION"}))
    assert client(make, fake, timeout=timeout).check(ALICE_EDITS) is True
    assert "connect-timeout-ms" not in fake.requests[0].headers
    assert client(make, fake, timeout=timeout).check(ALICE_EDITS, deadline=float("inf")) is True


def test_nan_is_refused(make: Any) -> None:
    fake = Fake(lambda *_: reply({}))
    for kw in ({"timeout": float("nan")}, {"retry_backoff": float("nan")}):
        with pytest.raises(TuplError) as info:
            make("http://tupl.test", KEY, transport=fake.transport, **kw)
        assert (info.value.code, info.value.reason) == ("invalid_argument", "invalid"), kw
    with pytest.raises(TuplError) as info:
        client(make, fake).check(ALICE_EDITS, deadline=float("nan"))
    assert info.value.code == "invalid_argument"
    assert fake.requests == []


def test_a_repeated_cursor_ends_the_read() -> None:
    """A server that answers with the cursor it was sent would page forever:
    the read ends with internal. An empty page with a new cursor goes on.
    (Both clients by hand: the make fixture's async wrapper collects a whole
    read, so it would drop what came before the error.)"""

    def answer(_n: int, _p: str, body: dict[str, Any]) -> httpx.Response:
        if body["cursor"] == "":
            return reply({"nextCursor": "a"})
        if body["cursor"] == "a":
            return reply({"resourceIds": ["x"], "nextCursor": "b"})
        return reply({"resourceIds": ["y"], "nextCursor": "b"})

    req = tupl.user("alice").can("view").all("document")
    fake = Fake(answer)
    got: list[str] = []
    with tupl.Client("http://tupl.test", KEY, transport=fake.transport) as c, pytest.raises(TuplError) as info:
        for x in c.lookup(req):
            got.append(x)
            assert len(got) < 10
    assert (got, info.value.code, len(fake.requests)) == (["x", "y"], "internal", 3)

    async def run() -> tuple[list[str], str, int]:
        afake = Fake(answer)
        agot: list[str] = []
        async with tupl.AsyncClient("http://tupl.test", KEY, transport=afake.transport) as c:
            with pytest.raises(TuplError) as ainfo:
                async for x in c.lookup(req):
                    agot.append(x)
                    assert len(agot) < 10
        return agot, ainfo.value.code, len(afake.requests)

    assert asyncio.run(run()) == (["x", "y"], "internal", 3)


def test_a_key_at_the_edges_is_sent_as_it_is(make: Any) -> None:
    """A key holding both ends of the range, 0x21 and 0x7E, is sent as it is."""
    fake = Fake(lambda *_: reply({}))
    make("http://tupl.test", "tupl_!x~", transport=fake.transport).check(ALICE_EDITS)
    assert fake.requests[0].headers["authorization"] == "Bearer tupl_!x~"


def test_trailing_slash_is_trimmed(make: Any) -> None:
    """A trailing slash is trimmed, not doubled before the path."""
    fake = Fake(lambda *_: reply({}))
    make("http://tupl.test/", KEY, transport=fake.transport).check(ALICE_EDITS)
    assert fake.requests[0].url.path == "/tupl.v1.PermissionsService/Check"


def test_expired_deadline_isnt_sent(make: Any) -> None:
    fake = Fake(lambda *_: reply({}))
    with pytest.raises(TuplError) as info:
        client(make, fake).check(ALICE_EDITS, deadline=time.time() - 1)
    assert info.value.code == "deadline_exceeded"
    assert fake.requests == []


def test_user_agent(make: Any) -> None:
    fake = Fake(lambda *_: reply({}))
    client(make, fake).check(ALICE_EDITS)
    assert fake.requests[0].headers["user-agent"] == f"tupl-python/{tupl.__version__}"


def test_version_is_the_package_version() -> None:
    assert tupl.__version__ == importlib.metadata.version("tupl-client")


def test_error_fields(make: Any) -> None:
    fake = Fake(
        lambda *_: reply(
            {"code": "failed_precondition", "message": "no schema"},
            400,
            {"Tupl-Error-Reason": "no_schema", "Tupl-Request-Id": "R1"},
        )
    )
    with pytest.raises(TuplError) as info:
        client(make, fake).check(ALICE_EDITS)
    e = info.value
    assert (e.code, e.reason, e.request_id) == ("failed_precondition", "no_schema", "R1")
    assert "R1" in str(e)
    item = Fake(
        lambda *_: reply({"results": [{"error": {"code": "invalid_argument", "message": "bad", "reason": "invalid"}}]})
    )
    with pytest.raises(TuplError) as info:
        client(make, item).check_all([ALICE_EDITS])
    assert (info.value.code, info.value.reason) == ("invalid_argument", "invalid")


def test_legacy_decision_is_sent_only_when_set(make: Any) -> None:
    """Another system's decision is sent only when it was given: False is a
    decision too, so an unset one must not go out as False."""

    def answer(_n: int, path: str, body: dict[str, Any]) -> httpx.Response:
        yes = {"result": "RESULT_HAS_PERMISSION"}
        return reply({"results": [yes for _ in body["items"]]} if path.endswith("/BulkCheck") else yes)

    fake = Fake(answer)
    c = client(make, fake)
    plain = {
        "resource": {"type": "document", "id": "readme"},
        "permission": "edit",
        "subject": {"type": "user", "id": "alice"},
    }
    assert c.check(ALICE_EDITS.compared_with(True)) is True
    assert c.check(ALICE_EDITS.compared_with(False)) is True
    assert c.check(ALICE_EDITS) is True
    assert c.check({**plain, "legacy_allowed": False}) is True
    assert c.check(plain) is True
    assert c.check_all([ALICE_EDITS.compared_with(True), ALICE_EDITS.compared_with(False), ALICE_EDITS]) == [True] * 3
    assert c.check_all([{**plain, "legacy_allowed": True}, plain]) == [True, True]

    def legacy(b: dict[str, Any]) -> Any:
        return b.get("legacyAllowed", "unset")

    sent = []
    for r in fake.requests:
        body = json.loads(r.content)
        sent.append([legacy(x) for x in body["items"]] if r.url.path.endswith("/BulkCheck") else legacy(body))
    assert sent == [True, False, "unset", False, "unset", [True, False, "unset"], [True, "unset"]]
    assert ALICE_EDITS.legacy_allowed is None, "compared_with changed the check it was called on"


def test_expiration_is_sent_only_when_set(make: Any) -> None:
    """An expiration goes out only when it is set, in UTC with no trailing
    zeros, whatever zone it was given in."""
    fake = Fake(lambda *_: OK())
    c = client(make, fake)
    rel = tupl.user("alice").as_("viewer").on("document", "readme")
    plain = {
        "resource": {"type": "document", "id": "readme"},
        "relation": "viewer",
        "subject": {"type": "user", "id": "bob"},
    }
    c.grant(rel)
    c.write(
        tupl.touch(
            rel.until(datetime(2100, 6, 1, 12, 30, tzinfo=UTC)),
            {**plain, "expires_at": datetime(2101, 2, 3, 4, 5, 6, 700000, tzinfo=UTC)},
        ),
        tupl.create(rel.until(datetime(2100, 1, 1, 0, 0, 0, 123456, tzinfo=UTC)), plain),
    )
    c.write(
        tupl.touch(rel.until(datetime(2100, 1, 1, 1, tzinfo=timezone(timedelta(hours=1))))),
        tupl.create(rel.until(datetime(2100, 1, 1, 0, 0, 0, 500000, tzinfo=timezone(timedelta(hours=-5))))),
    )
    sent = [
        [(u["op"], u["relationship"].get("expiresAt", "unset")) for u in json.loads(r.content)["updates"]]
        for r in fake.requests
    ]
    assert sent == [
        [("OP_TOUCH", "unset")],
        [
            ("OP_TOUCH", "2100-06-01T12:30:00Z"),
            ("OP_TOUCH", "2101-02-03T04:05:06.7Z"),
            ("OP_CREATE", "2100-01-01T00:00:00.123456Z"),
            ("OP_CREATE", "unset"),
        ],
        [("OP_TOUCH", "2100-01-01T00:00:00Z"), ("OP_CREATE", "2100-01-01T05:00:00.5Z")],
    ]
    assert rel.expires_at is None, "until changed the relationship it was called on"
    assert str(rel.until(datetime(2100, 1, 1, 1, tzinfo=timezone(timedelta(hours=1))))) == (
        "document:readme#viewer@user:alice[expiration:2100-01-01T00:00:00Z]"
    )


def _rel(id: str, **extra: Any) -> dict[str, Any]:
    return {
        "resource": {"type": "document", "id": "readme"},
        "relation": "viewer",
        "subject": {"type": "user", "id": id},
        **extra,
    }


def test_reply_expiration_is_read_to_the_microsecond(make: Any) -> None:
    """Every form the server may send is read exactly, as a datetime in UTC."""
    rels = [
        _rel("a", expiresAt="2100-01-01T00:00:00.123456Z"),
        _rel("b", expiresAt="2100-01-01T01:00:00.100+01:00"),
        _rel("c", expiresAt="2100-01-01T00:00:00.120000000Z"),
        _rel("d", expiresAt="2100-06-01T12:30:00Z"),
        _rel("e", expiresAt="2100-01-01T00:00:00.000001-00:30"),
        _rel("f", expiresAt=None),
        _rel("g"),
    ]

    def answer(_n: int, path: str, _b: dict[str, Any]) -> httpx.Response:
        if path.endswith("/ReadRelationships"):
            return reply({"relationships": rels})
        sample = [_rel("h", expiresAt="2100-01-01T00:00:00.5Z")]
        return reply({"writtenAt": "tok", "orphans": [{"reason": "r", "filter": {}, "count": 1, "sample": sample}]})

    c = client(make, Fake(answer))
    got = [(r.subject.id, r.expires_at) for r in c.read(tupl.match("document"))]
    assert got == [
        ("a", datetime(2100, 1, 1, 0, 0, 0, 123456, tzinfo=UTC)),
        ("b", datetime(2100, 1, 1, 0, 0, 0, 100000, tzinfo=UTC)),
        ("c", datetime(2100, 1, 1, 0, 0, 0, 120000, tzinfo=UTC)),
        ("d", datetime(2100, 6, 1, 12, 30, tzinfo=UTC)),
        ("e", datetime(2100, 1, 1, 0, 30, 0, 1, tzinfo=UTC)),
        ("f", None),
        ("g", None),
    ]
    assert all(t is None or t.tzinfo is UTC for _, t in got)
    sample = c.write_schema("definition user {}").orphans[0].sample[0]
    assert str(sample) == "document:readme#viewer@user:h[expiration:2100-01-01T00:00:00.5Z]"


MALFORMED_EXPIRATIONS = [
    "2100-01-01",
    "tomorrow",
    "",
    4102444800,
    {},
    True,
    "2100-01-01T00:00:00.123456789Z",
    "2100-01-01T00:00:60Z",
    "2100-02-30T00:00:00Z",
    "2100-01-01T24:00:00Z",
    "2100-01-01t00:00:00z",
    "2100-01-01T00:00:00",
    "2100-01-01T00:00:00+24:00",
    "2100-01-01T00:00:00.123456Z\n",
    "２１００-01-01T00:00:00Z",
    "1970-01-01T00:00:00Z",
    "1969-12-31T23:59:59Z",
    "9999-12-31T23:59:59-01:00",
]


@pytest.mark.parametrize("value", MALFORMED_EXPIRATIONS, ids=[repr(v) for v in MALFORMED_EXPIRATIONS])
def test_malformed_expiration_is_an_error(make: Any, value: Any) -> None:
    """A malformed expiration fails the read: read as none, it would show
    access that ends as access that never does."""
    fake = Fake(lambda *_: reply({"relationships": [_rel("a", expiresAt=value)]}))
    with pytest.raises(TuplError) as info:
        list(client(make, fake).read(tupl.match("document")))
    assert info.value.code == "internal", str(info.value)


ON_NET = {"cidr": "10.0.0.0/8"}


def test_explanation_marks_what_is_conditional(make: Any) -> None:
    """An explanation's nodes say which are conditional, at every depth;
    absent is not."""
    tree = {
        "kind": "permission",
        "conditional": True,
        "note": "needs user_ip",
        "children": [
            {"kind": "relationship", "allowed": False},
            {
                "kind": "union",
                "conditional": False,
                "children": [{"kind": "relationship", "conditional": True, "relationship": "doc:d#viewer@user:ann[c]"}],
            },
        ],
    }
    fake = Fake(lambda *_: reply({"result": "RESULT_CONDITIONAL", "explanation": tree}))
    allowed, exp = client(make, fake).explain(ALICE_EDITS.with_({"cidr": "10.0.0.0/8"}))
    assert allowed is False and exp is not None

    def walk(e: tupl.Explanation) -> list[Any]:
        return [e.kind, e.conditional, [walk(c) for c in e.children]]

    assert walk(exp) == [
        "permission",
        True,
        [["relationship", False, []], ["union", False, [["relationship", True, []]]]],
    ]
    assert json.loads(fake.requests[0].content)["context"] == {"cidr": "10.0.0.0/8"}
    # Built by hand, as before the field was added, it isn't conditional.
    assert tupl.Explanation("nil", False).conditional is False


def test_caveat_is_sent_only_when_set(make: Any) -> None:
    """A caveat goes out with its name, and with its context only when that
    has a parameter; a relationship without one sends none."""
    fake = Fake(lambda *_: OK())
    c = client(make, fake)
    rel = tupl.user("alice").as_("viewer").on("document", "readme")
    c.grant(rel)
    c.write(
        tupl.touch(
            rel.caveated("on_net", ON_NET),
            rel.caveated("on_net"),
            rel.caveated("on_net", {}),
            {**_rel("bob"), "caveat": {"name": "on_net", "context": {"cidr": "192.168.0.0/16"}}},
        ),
        tupl.create(rel.caveated("on_net", ON_NET).until(datetime(2100, 1, 1, tzinfo=UTC))),
    )
    sent = [[u["relationship"].get("caveat", "unset") for u in json.loads(r.content)["updates"]] for r in fake.requests]
    assert sent == [
        ["unset"],
        [
            {"name": "on_net", "context": {"cidr": "10.0.0.0/8"}},
            {"name": "on_net"},
            {"name": "on_net"},
            {"name": "on_net", "context": {"cidr": "192.168.0.0/16"}},
            {"name": "on_net", "context": {"cidr": "10.0.0.0/8"}},
        ],
    ]
    assert json.loads(fake.requests[1].content)["updates"][4]["relationship"] == {
        "resource": {"type": "document", "id": "readme"},
        "relation": "viewer",
        "subject": {"type": "user", "id": "alice"},
        "expiresAt": "2100-01-01T00:00:00Z",
        "caveat": {"name": "on_net", "context": {"cidr": "10.0.0.0/8"}},
    }
    assert rel.caveat is None, "caveated changed the relationship it was called on"


def test_caveat_text_form() -> None:
    """str(r) shows the caveat before the expiration, its context as compact
    JSON with the keys sorted at every depth, as the conformance cases write
    it."""
    rel = tupl.user("alice").as_("viewer").on("document", "readme")
    ctx = {"z": [3, "b", {"y": 1, "x": None}], "a": {"d": True, "c": "é"}, "m": 1.5}
    assert str(rel.caveated("c", ctx).until(datetime(2100, 1, 1, tzinfo=UTC))) == (
        'document:readme#viewer@user:alice[c:{"a":{"c":"é","d":true},"m":1.5,"z":[3,"b",{"x":null,"y":1}]}]'
        "[expiration:2100-01-01T00:00:00Z]"
    )
    assert str(rel.caveated("c")) == str(rel.caveated("c", {})) == "document:readme#viewer@user:alice[c]"
    # A context doesn't stop a relationship being hashed.
    assert len({rel.caveated("c", {"a": "1"}), rel.caveated("c", {"a": "1"}), rel.caveated("c", {"a": "2"}), rel}) == 3


def test_context_is_sent_only_when_set(make: Any) -> None:
    """A check, a decide, an explain, each check of a check_all and both
    lookups (on every page) send their context; none, or an empty one,
    sends none."""

    def answer(_n: int, path: str, body: dict[str, Any]) -> httpx.Response:
        more = "" if body.get("cursor") else "c"
        if path.endswith("/BulkCheck"):
            return reply({"results": [{"result": "RESULT_HAS_PERMISSION"} for _ in body["items"]]})
        if path.endswith("/LookupResources"):
            return reply({"resourceIds": ["x"], "nextCursor": more})
        if path.endswith("/LookupSubjects"):
            return reply({"subjectIds": ["a"], "nextCursor": more})
        return reply({"result": "RESULT_HAS_PERMISSION"})

    fake = Fake(answer)
    c = client(make, fake)
    ip = {"user_ip": "10.1.2.3"}
    both = {"user_ip": "10.1.2.3", "cidr": "10.0.0.0/8"}
    plain = {
        "resource": {"type": "document", "id": "readme"},
        "permission": "edit",
        "subject": {"type": "user", "id": "alice"},
    }
    assert c.check(ALICE_EDITS.with_(ip)) is True
    c.check(ALICE_EDITS)
    c.check(ALICE_EDITS.with_({}))
    c.check({**plain, "context": both})
    assert c.decide(ALICE_EDITS.with_(both)) == tupl.Decision("allowed")
    c.explain(ALICE_EDITS.with_(ip))
    c.check_all([ALICE_EDITS.with_(ip), ALICE_EDITS, ALICE_EDITS.with_({"n": ["a", True]}).compared_with(False)])
    resources = tupl.user("alice").can("view").all("document")
    assert list(c.lookup(resources.with_(ip))) == ["x", "x"]
    list(c.lookup(resources))
    holders = tupl.subjects("user").can("view").on("document", "readme")
    list(c.lookup_subjects(holders.with_(ip)))
    list(c.lookup_subjects(holders))

    def context(b: dict[str, Any]) -> Any:
        return b.get("context", "unset")

    sent = []
    for r in fake.requests:
        body = json.loads(r.content)
        sent.append([context(x) for x in body["items"]] if r.url.path.endswith("/BulkCheck") else context(body))
    assert sent == [
        ip,
        "unset",
        "unset",
        both,
        both,
        ip,
        [ip, "unset", {"n": ["a", True]}],
        ip,
        ip,
        "unset",
        "unset",
        ip,
        ip,
        "unset",
        "unset",
    ]
    assert ALICE_EDITS.context is None, "with_ changed the check it was called on"


def test_reply_caveat_is_read(make: Any) -> None:
    """A caveat comes back with its name and its context; no caveat, null,
    and no context or an empty one are none."""
    rels = [
        _rel("a", caveat={"name": "on_net", "context": {"cidr": "10.0.0.0/8"}}),
        _rel("b", caveat={"name": "on_net"}),
        _rel("c", caveat={"name": "on_net", "context": {}}),
        _rel("d", caveat={"name": "on_net", "context": None}),
        _rel("e", caveat=None),
        _rel("f"),
        _rel("g", caveat={"name": "on_net", "context": {"cidr": "10.0.0.0/8"}}, expiresAt="2100-01-01T00:00:00Z"),
        _rel("h", caveat={"name": "c", "context": {"z": ["b", {"y": True, "x": "1"}], "a": "é"}}),
    ]

    def answer(_n: int, path: str, _b: dict[str, Any]) -> httpx.Response:
        if path.endswith("/ReadRelationships"):
            return reply({"relationships": rels})
        sample = [_rel("i", caveat={"name": "on_net", "context": {"cidr": "10.0.0.0/8"}})]
        return reply({"writtenAt": "tok", "orphans": [{"reason": "r", "filter": {}, "count": 1, "sample": sample}]})

    c = client(make, Fake(answer))
    got = list(c.read(tupl.match("document")))
    assert [(r.subject.id, r.caveat) for r in got] == [
        ("a", tupl.Caveat("on_net", {"cidr": "10.0.0.0/8"})),
        ("b", tupl.Caveat("on_net")),
        ("c", tupl.Caveat("on_net")),
        ("d", tupl.Caveat("on_net")),
        ("e", None),
        ("f", None),
        ("g", tupl.Caveat("on_net", {"cidr": "10.0.0.0/8"})),
        ("h", tupl.Caveat("c", {"a": "é", "z": ["b", {"x": "1", "y": True}]})),
    ]
    assert [str(r) for r in got] == [
        'document:readme#viewer@user:a[on_net:{"cidr":"10.0.0.0/8"}]',
        "document:readme#viewer@user:b[on_net]",
        "document:readme#viewer@user:c[on_net]",
        "document:readme#viewer@user:d[on_net]",
        "document:readme#viewer@user:e",
        "document:readme#viewer@user:f",
        'document:readme#viewer@user:g[on_net:{"cidr":"10.0.0.0/8"}][expiration:2100-01-01T00:00:00Z]',
        'document:readme#viewer@user:h[c:{"a":"é","z":["b",{"x":"1","y":true}]}]',
    ]
    assert len(set(got)) == len(got)
    sample = c.write_schema("definition user {}").orphans[0].sample[0]
    assert str(sample) == 'document:readme#viewer@user:i[on_net:{"cidr":"10.0.0.0/8"}]'


MALFORMED_CAVEATS = [
    "on_net",
    "",
    1,
    True,
    [],
    {},
    {"name": ""},
    {"name": 1},
    {"name": None, "context": {"cidr": "10.0.0.0/8"}},
    {"context": {"cidr": "10.0.0.0/8"}},
    {"name": "on_net", "context": '{"cidr":"10.0.0.0/8"}'},
    {"name": "on_net", "context": ["cidr"]},
    {"name": "on_net", "context": 1},
]


@pytest.mark.parametrize("value", MALFORMED_CAVEATS, ids=[repr(v) for v in MALFORMED_CAVEATS])
def test_malformed_caveat_is_an_error(make: Any, value: Any) -> None:
    """A malformed caveat fails the read: read as none, it would show access
    under a condition as access without one."""
    fake = Fake(lambda *_: reply({"relationships": [_rel("a", caveat=value)]}))
    with pytest.raises(TuplError) as info:
        list(client(make, fake).read(tupl.match("document")))
    assert info.value.code == "internal", str(info.value)


DECISIONS = [
    ({"result": "RESULT_HAS_PERMISSION"}, tupl.Decision("allowed")),
    ({"result": "RESULT_NO_PERMISSION"}, tupl.Decision("denied")),
    (
        {"result": "RESULT_CONDITIONAL", "missingContext": ["cidr", "user_ip"]},
        tupl.Decision("conditional", ("cidr", "user_ip")),
    ),
    ({"result": "RESULT_CONDITIONAL", "allowed": True}, tupl.Decision("conditional")),
    ({"result": "RESULT_CONDITIONAL", "missingContext": []}, tupl.Decision("conditional")),
    ({"result": "RESULT_UNSPECIFIED", "missingContext": ["user_ip"]}, tupl.Decision("denied")),
    ({"missingContext": ["user_ip"]}, tupl.Decision("denied")),
]


@pytest.mark.parametrize("body,want", DECISIONS, ids=[json.dumps(d[0]) for d in DECISIONS])
def test_decide(make: Any, body: dict[str, Any], want: tupl.Decision) -> None:
    """decide tells allowed, denied and conditional apart, with what a
    conditional answer lacks; check, explain and check_all allow only what
    is allowed, never what is conditional."""

    def answer(_n: int, path: str, _b: dict[str, Any]) -> httpx.Response:
        return reply({"results": [body]} if path.endswith("/BulkCheck") else body)

    c = client(make, Fake(answer))
    assert c.decide(ALICE_EDITS) == want
    allowed = want.result == "allowed"
    assert c.check(ALICE_EDITS) is allowed
    assert c.explain(ALICE_EDITS)[0] is allowed
    assert c.check_all([ALICE_EDITS]) == [allowed]


MALFORMED_MISSING = ["user_ip", [1], [None], ["cidr", 2], {"user_ip": True}, 1, True]


@pytest.mark.parametrize("value", MALFORMED_MISSING, ids=[repr(v) for v in MALFORMED_MISSING])
def test_malformed_missing_context_is_an_error(make: Any, value: Any) -> None:
    fake = Fake(lambda *_: reply({"result": "RESULT_CONDITIONAL", "missingContext": value}))
    with pytest.raises(TuplError) as info:
        client(make, fake).decide(ALICE_EDITS)
    assert info.value.code == "internal", str(info.value)


def test_short_bulk_reply(make: Any) -> None:
    fake = Fake(lambda *_: reply({"results": [{"result": "RESULT_HAS_PERMISSION"}]}))
    with pytest.raises(TuplError) as info:
        client(make, fake).check_all([ALICE_EDITS, ALICE_EDITS])
    assert info.value.code == "internal"


BAD_INPUTS: dict[str, Callable[[Any], Any]] = {
    # Each of these, from a caller without types, would otherwise be ignored.
    "an unknown op kind drops a revoke": lambda c: c.write(tupl.touch(REL), tupl.WriteOp("remove", (REL,))),
    "a misspelled filter field widens a condition": lambda c: c.write(
        tupl.touch(REL), tupl.require({"resource_type": "document", "resource_ID": "x", "relation": "owner"})
    ),
    "an unknown field in a filter's subject": lambda c: c.read(
        {"resource_type": "document", "subject": {"type": "user", "ID": "a"}}
    ),
    "an unknown field in a relationship": lambda c: c.grant(
        {
            "resource": {"type": "d", "id": "x"},
            "relation": "owner",
            "subject": {"type": "user", "id": "a"},
            "condition": "x",
        }
    ),
    # A caveat that would be sent as none, or with its context dropped.
    "a caveat that is a str": lambda c: c.grant({**_rel("a"), "caveat": "on_net"}),
    "a caveat without a name": lambda c: c.grant(REL.caveated("")),
    "a caveat dict without a name": lambda c: c.grant({**_rel("a"), "caveat": {"context": ON_NET}}),
    "an unknown field in a caveat": lambda c: c.grant({**_rel("a"), "caveat": {"name": "on_net", "contxt": ON_NET}}),
    "a caveat's context that is a str": lambda c: c.grant(REL.caveated("on_net", '{"cidr":"10.0.0.0/8"}')),  # type: ignore[arg-type]
    "a caveat's context JSON can't encode": lambda c: c.grant(REL.caveated("on_net", {"cidr": object()})),
    "a context that is a list": lambda c: c.check(ALICE_EDITS.with_([("user_ip", "10.1.2.3")])),  # type: ignore[arg-type]
    "a context with NaN": lambda c: c.decide(ALICE_EDITS.with_({"n": float("nan")})),
    "a context with a set": lambda c: c.check_all([ALICE_EDITS.with_({"cidrs": {"10.0.0.0/8"}})]),
    "a context with a key that isn't a str": lambda c: c.lookup(
        tupl.user("a").can("view").all("document").with_({1: "10.1.2.3"})  # type: ignore[dict-item]
    ),
    "a subject lookup's context that is a str": lambda c: c.lookup_subjects(
        tupl.subjects("user").can("view").on("document", "readme").with_("user_ip=10.1.2.3")  # type: ignore[arg-type]
    ),
    "an unknown field in a relationship's subject": lambda c: c.grant(
        {
            "resource": {"type": "d", "id": "x"},
            "relation": "owner",
            "subject": {"type": "user", "id": "a", "relaton": "m"},
        }
    ),
    "a missing resource id": lambda c: c.grant(
        {"resource": {"type": "d"}, "relation": "owner", "subject": {"type": "user", "id": "a"}}
    ),
    "a number for an id": lambda c: c.grant(tupl.Relationship(tupl.ObjectRef("d", 1), "owner", tupl.user("a"))),  # type: ignore[arg-type]
    # An expiration without a zone, or one the server can't keep.
    "a naive expiration": lambda c: c.grant(REL.until(datetime(2100, 1, 1))),
    "a dict with a naive expiration": lambda c: c.grant(
        {
            "resource": {"type": "d", "id": "x"},
            "relation": "owner",
            "subject": {"type": "user", "id": "a"},
            "expires_at": datetime(2100, 1, 1),
        }
    ),
    "an expiration at the epoch": lambda c: c.grant(REL.until(datetime(1970, 1, 1, tzinfo=UTC))),
    "an expiration before the epoch": lambda c: c.grant(
        REL.until(datetime(1969, 12, 31, 23, 59, 59, 999999, tzinfo=UTC))
    ),
    "an expiration past the year 9999": lambda c: c.grant(
        REL.until(datetime(9999, 12, 31, 23, 59, 59, tzinfo=timezone(timedelta(hours=-1))))
    ),
    "an expiration that is a string": lambda c: c.grant(REL.until("2100-01-01T00:00:00Z")),  # type: ignore[arg-type]
    "an expiration that is a date": lambda c: c.grant(REL.until(date(2100, 1, 1))),  # type: ignore[arg-type]
    "an unknown field in a check": lambda c: c.check(
        {
            "resource": {"type": "d", "id": "x"},
            "permission": "view",
            "subject": {"type": "user", "id": "a"},
            "explain": True,
        }
    ),
    "a check that isn't one": lambda c: c.check("document:readme#view@user:alice"),
    "another system's decision that isn't a bool": lambda c: c.check_all([ALICE_EDITS.compared_with("false")]),  # type: ignore[arg-type]
    "an unknown consistency mode reads at latest": lambda c: c.using(tupl.Consistency("Exact", "t")),
    "a consistency dict with an unknown field": lambda c: c.using({"mode": "exact", "tok": "t"}),
    "a consistency without its token": lambda c: c.using(tupl.Consistency("at_least")),
    "an unknown field in a lookup": lambda c: c.lookup(
        {"resource_type": "d", "permission": "view", "subject": {"type": "user", "id": "a"}, "limit": 2}
    ),
    "a filter that isn't one": lambda c: c.read("document"),
    "a deadline that isn't a time": lambda c: c.check(ALICE_EDITS, deadline="soon"),
}


@pytest.mark.parametrize("call", BAD_INPUTS.values(), ids=BAD_INPUTS.keys())
def test_inputs_are_checked(make: Any, call: Callable[[Any], Any]) -> None:
    fake = Fake(lambda *_: OK())
    c = client(make, fake)
    with pytest.raises(TuplError) as info:
        r = call(c)
        if isinstance(r, list):
            list(r)
    assert (info.value.code, info.value.reason) == ("invalid_argument", "invalid"), str(info.value)
    assert fake.requests == [], "nothing is sent"


def test_good_dict_inputs_pass(make: Any) -> None:
    fake = Fake(lambda *_: OK())
    c = client(make, fake)
    c.write(tupl.touch(REL), tupl.ensure({"resource_type": "document", "resource_id": "x", "relation": "owner"}))
    c.using({"mode": "at_least", "token": "t"}).check(
        {"resource": {"type": "d", "id": "x"}, "permission": "view", "subject": {"type": "user", "id": "a"}}
    )
    assert len(fake.requests) == 2
    assert json.loads(fake.requests[0].content)["postconditions"][0]["filter"] == {
        "resourceType": "document",
        "resourceId": "x",
        "relation": "owner",
    }


def test_client_options_are_checked() -> None:
    with pytest.raises(TypeError):
        tupl.Client("http://tupl.test", timout=5)  # type: ignore[call-arg]
    for bad in ({"timeout": "5"}, {"timeout": 0}, {"page_size": -1}, {"retry_backoff": True}):
        with pytest.raises(TuplError):
            tupl.Client("http://tupl.test", **bad)


TABLE = json.loads((CONFORMANCE / "http-errors.json").read_text())["replies"]


@pytest.mark.parametrize("row", TABLE, ids=[r["name"] for r in TABLE])
def test_http_errors(make: Any, row: dict[str, Any]) -> None:
    """The replies every SDK must read the same way (sdk/conformance/http-errors.json)."""
    for what, sends, call in (
        ("a write", row["write_sends"], WRITES["touch"]),
        ("a read", row["read_sends"], READS["check"]),
    ):
        fake = Fake(lambda *_: httpx.Response(row["status"], headers=row["headers"], content=row["body"].encode()))
        with pytest.raises(TuplError) as info:
            call(client(make, fake))
        e = info.value
        assert (e.code, e.reason, len(fake.requests)) == (row["code"], row["reason"], sends), f"{what}: {e}"


DENIALS = json.loads((CONFORMANCE / "deny.json").read_text())["replies"]


@pytest.mark.parametrize("row", DENIALS, ids=[r["name"] for r in DENIALS])
def test_shared_denials(make: Any, row: dict[str, Any]) -> None:
    """The replies every SDK must deny (sdk/conformance/deny.json): a check
    returns false or fails, and is never allowed."""
    assert len(DENIALS) >= 10
    fake = Fake(
        lambda *_: httpx.Response(200, headers={"Content-Type": "application/json"}, content=row["body"].encode())
    )
    try:
        allowed = client(make, fake).check(ALICE_EDITS)
    except TuplError:
        allowed = False
    assert allowed is False
    try:
        decided = client(make, fake).decide(ALICE_EDITS).result
    except TuplError:
        decided = "an error"
    assert decided != "allowed"


class Raw:
    """A TCP server that reads one HTTP request per connection, counts it,
    then does what answer says with the socket."""

    def __init__(self, answer: Callable[[socket.socket], None]) -> None:
        self.requests = 0
        self._sock = socket.socket()
        self._sock.bind(("127.0.0.1", 0))
        self._sock.listen()
        self.url = f"http://127.0.0.1:{self._sock.getsockname()[1]}"
        self._answer = answer
        threading.Thread(target=self._serve, daemon=True).start()

    def _serve(self) -> None:
        while True:
            try:
                conn, _ = self._sock.accept()
            except OSError:
                return
            threading.Thread(target=self._one, args=(conn,), daemon=True).start()

    def _one(self, conn: socket.socket) -> None:
        with conn:
            data = b""
            while b"\r\n\r\n" not in data:
                chunk = conn.recv(65536)
                if not chunk:
                    return
                data += chunk
            head, _, body = data.partition(b"\r\n\r\n")
            length = next(
                (
                    int(line.split(b":")[1])
                    for line in head.split(b"\r\n")
                    if line.lower().startswith(b"content-length")
                ),
                0,
            )
            while len(body) < length:
                body += conn.recv(65536)
            self.requests += 1
            self._answer(conn)

    def close(self) -> None:
        self._sock.close()


def hang_up(_conn: socket.socket) -> None:
    pass


def cut_off(conn: socket.socket) -> None:
    conn.sendall(b'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{"writ')


def test_closed_port_is_retried(make: Any) -> None:
    """A write to a closed port was never sent, so it is sent 3 times."""
    attempts = []
    sync_t, async_t = httpx.HTTPTransport(), httpx.AsyncHTTPTransport()

    class Count(httpx.BaseTransport, httpx.AsyncBaseTransport):
        def handle_request(self, request: httpx.Request) -> httpx.Response:
            attempts.append(1)
            return sync_t.handle_request(request)

        async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
            attempts.append(1)
            return await async_t.handle_async_request(request)

    c = make(closed_port(), KEY, transport=Count(), retry_backoff=0.001)
    with pytest.raises(TuplError) as info:
        c.grant(REL)
    assert (info.value.code, len(attempts)) == ("unavailable", 3)


@pytest.mark.parametrize(
    "answer", [hang_up, cut_off], ids=["reads the request and hangs up", "cuts the reply off after its headers"]
)
def test_real_sockets(make: Any, answer: Callable[[socket.socket], None]) -> None:
    """A write that reached the server isn't retried; a read is."""
    for call, want in ((WRITES["touch"], 1), (READS["check"], 3)):
        server = Raw(answer)
        try:
            with pytest.raises(TuplError) as info:
                call(make(server.url, KEY, retry_backoff=0.001))
            assert (info.value.code, server.requests) == ("unavailable", want)
        finally:
            server.close()


def drip(head: bytes, tail: bytes) -> Callable[[socket.socket], None]:
    """Sends head at once, then tail one byte every 0.2s, as a slow server or
    a broken proxy might."""

    def answer(conn: socket.socket) -> None:
        conn.sendall(head)
        for b in tail:
            time.sleep(0.2)
            try:
                conn.sendall(bytes([b]))
            except OSError:
                return

    return answer


DRIPS = {
    "the body": drip(
        b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 60\r\n\r\n",
        b'{"result": "RESULT_HAS_PERMISSION"' + b" " * 25 + b"}",
    ),
    "the headers": drip(b"HTTP/1.1 200 OK\r\n", b"Content-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"),
}


@pytest.mark.parametrize("answer", DRIPS.values(), ids=DRIPS.keys())
def test_deadline_holds_against_a_slow_reply(make: Any, answer: Callable[[socket.socket], None]) -> None:
    """The timeout bounds the whole call, not each read: a reply that keeps
    coming, a byte at a time, still ends at the deadline."""
    server = Raw(answer)
    try:
        start = time.monotonic()
        with pytest.raises(TuplError) as info:
            make(server.url, KEY, timeout=0.5).check(ALICE_EDITS)
        took = time.monotonic() - start
        assert info.value.code == "deadline_exceeded", str(info.value)
        assert took < 0.8, f"took {took:.2f}s for a 0.5s timeout"
    finally:
        server.close()


def test_nothing_is_sent_after_the_deadline(make: Any, monkeypatch: pytest.MonkeyPatch) -> None:
    """A connect slower than the timeout: the call ends at the deadline, and
    the request isn't sent later, when the caller has already been told it
    failed. For the sync client, a slow socket.getaddrinfo, which httpx's
    connect timeout doesn't bound; for both, a transport that waits before
    it connects."""
    real = socket.getaddrinfo

    def slow_lookup(host: Any, *a: Any, **k: Any) -> Any:
        if host == "slow.tupl.test":
            time.sleep(0.8)
            return real("127.0.0.1", *a, **k)
        return real(host, *a, **k)

    monkeypatch.setattr(socket, "getaddrinfo", slow_lookup)
    sync_t, async_t = httpx.HTTPTransport(), httpx.AsyncHTTPTransport()

    class Slow(httpx.BaseTransport, httpx.AsyncBaseTransport):
        def handle_request(self, request: httpx.Request) -> httpx.Response:
            time.sleep(0.8)
            return sync_t.handle_request(request)

        async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
            await asyncio.sleep(0.8)
            return await async_t.handle_async_request(request)

    reply = b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"
    is_sync = isinstance(make("http://x"), tupl.Client)
    variants = [("a slow transport", "127.0.0.1", Slow())] + (
        [("a slow lookup", "slow.tupl.test", None)] if is_sync else []
    )
    for name, host, transport in variants:
        server = Raw(lambda conn: conn.sendall(reply))
        try:
            port = server.url.rsplit(":", 1)[1]
            start = time.monotonic()
            with pytest.raises(TuplError) as info:
                make(f"http://{host}:{port}", KEY, timeout=0.5, transport=transport).revoke(REL)
            assert info.value.code == "deadline_exceeded", f"{name}: {info.value}"
            assert time.monotonic() - start < 0.8, name
            time.sleep(1.0)
            assert server.requests == 0, f"{name}: the revoke was sent after its deadline"
        finally:
            server.close()


def test_pages_end_after_an_error() -> None:
    """A paged read ends after an error, so a loop that logs errors and goes
    on doesn't send the same page forever."""
    fake = Fake(lambda *_: reply({"code": "permission_denied", "message": "no"}, 403))
    with tupl.Client("http://tupl.test", KEY, transport=fake.transport) as c:
        it = c.read(tupl.match("document"))
        with pytest.raises(TuplError):
            next(it)
        assert next(it, "ended") == "ended"

    async def run() -> None:
        async with tupl.AsyncClient("http://tupl.test", KEY, transport=fake.transport) as c:
            it = c.read(tupl.match("document"))
            with pytest.raises(TuplError):
                await anext(it)
            assert await anext(it, "ended") == "ended"

    asyncio.run(run())
    assert len(fake.requests) == 2, "one request each"


@pytest.mark.parametrize(
    "url",
    [
        "localhost:8080",
        "not a url",
        "ftp://x",
        "",
        "http://",
        "http://127.0.0.1:1?x=1",
        "http://127.0.0.1:1#a",
        "http://127.0.0.1:1/p?",
        "http://zuser:zpass-123@127.0.0.1:1",
        "http://zuser@127.0.0.1:1",
        "http://@127.0.0.1:1",
        "HTTPS://zuser:zpass-123@127.0.0.1:1/p?x",
    ],
)
def test_bad_urls_are_refused(url: str) -> None:
    """A bad URL is the caller's mistake: invalid_argument when the client is
    built, never a retried unavailable. A user or password in it is shown
    nowhere."""
    for cls in (tupl.Client, tupl.AsyncClient):
        with pytest.raises(TuplError) as info:
            cls(url, KEY)
        assert (info.value.code, info.value.reason) == ("invalid_argument", "invalid"), f"{cls.__name__} {url!r}"
        for p in (str(info.value), repr(info.value), "".join(traceback.format_exception(info.value))):
            assert "zuser" not in p and "zpass" not in p, f"{url!r}: the credentials are printed: {p}"


def test_url_forms() -> None:
    """Schemes are case-insensitive, and a path prefix is fine."""
    # An @ in the path isn't a user.
    for url in ("HTTP://127.0.0.1:1", "http://127.0.0.1:1/prefix/", "http://127.0.0.1:1/at@path"):
        tupl.Client(url).close()


@pytest.mark.parametrize(
    "key",
    [
        "sekrit\nkey-456",
        "sekrit\rkey-456",
        "sekrit\x00key-456",
        "sekritkey-456\n",
        "sekrit\tkey-456",
        "sekrit key-456",
        "sekrit€key-456",
        "sekritékey-456",
        "sekrit\x7fkey-456",
    ],
)
def test_bad_keys_are_refused(key: str) -> None:
    """A key with a control character, as a key read from a file may end in a
    newline, is refused at construction, and nothing shows any part of it."""
    for cls in (tupl.Client, tupl.AsyncClient):
        with pytest.raises(TuplError) as info:
            cls("http://tupl.test", key, transport=Fake(lambda *_: OK()).transport)
        e = info.value
        assert (e.code, e.reason) == ("invalid_argument", "invalid")
        printed = [str(e), repr(e), "".join(traceback.format_exception(e))]
        # The SDK's frames, with their locals; this test's own frame holds the key, as a caller's would.
        tb = traceback.TracebackException(type(e), e, e.__traceback__, capture_locals=True)
        printed += [f"{f.filename}:{f.lineno} {f.locals}" for f in tb.stack if f.filename != __file__]
        assert any("_client.py" in p for p in printed), "the SDK's frames are in the traceback"
        for p in printed:
            assert "sekrit" not in p and "key-456" not in p, f"part of the key is printed: {p}"


def test_construction_errors_dont_show_the_key() -> None:
    """Any error from the constructor, a bad URL say, leaves no frame whose
    locals show the (good) key."""
    for cls in (tupl.Client, tupl.AsyncClient):
        with pytest.raises(TuplError) as info:
            cls("ftp://x", KEY)
        tb = traceback.TracebackException(type(info.value), info.value, info.value.__traceback__, capture_locals=True)
        for f in tb.stack:
            if f.filename != __file__:
                assert "THISKEY" not in str(f.locals), f"{f.filename}:{f.lineno} {f.locals}"


def test_timeouts_free_their_connections() -> None:
    """A sync call that times out mid-reply frees its connection: three of
    them fill a pool of three and the fourth call still works, and the slow
    server sees each connection close."""
    closed = []

    def slow(conn: socket.socket) -> None:
        conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n")
        try:
            for _ in range(100):
                time.sleep(0.1)
                conn.sendall(b" ")
        except OSError:
            closed.append(time.monotonic())

    fast_reply = b'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 35\r\n\r\n{"result": "RESULT_HAS_PERMISSION"}'
    slow_server, fast_server = Raw(slow), Raw(lambda conn: conn.sendall(fast_reply))
    pool = httpx.HTTPTransport(limits=httpx.Limits(max_connections=3))
    try:
        with tupl.Client(slow_server.url, KEY, timeout=0.5, transport=pool) as c:
            for _ in range(3):
                with pytest.raises(TuplError) as info:
                    c.check(ALICE_EDITS)
                assert info.value.code == "deadline_exceeded"
            deadline = time.monotonic() + 3
            while len(closed) < 3 and time.monotonic() < deadline:
                time.sleep(0.05)
            assert len(closed) == 3, f"the slow server saw {len(closed)} of 3 connections close"
        with tupl.Client(fast_server.url, KEY, timeout=0.5, transport=pool) as c:
            assert c.check(ALICE_EDITS) is True
    finally:
        slow_server.close()
        fast_server.close()
