"""The values the client takes and returns, their builders, and the checks of
inputs that come in as plain dicts."""

from __future__ import annotations

import dataclasses
import json
import re
from dataclasses import dataclass, field
from datetime import UTC, datetime, timedelta, timezone
from typing import Any, Literal


class TuplError(Exception):
    """An error from the server, or from the call.

    code is the server's: invalid_argument, failed_precondition, unavailable,
    ... reason says which error it is when a code covers several:
    precondition, no_schema, orphans, ...
    """

    def __init__(self, code: str, message: str, reason: str = "", request_id: str = "") -> None:
        super().__init__(f"tupl: {code}: {message}" + (f" (request {request_id})" if request_id else ""))
        self.code = code
        self.message = message
        self.reason = reason
        self.request_id = request_id


def invalid(msg: str) -> TuplError:
    return TuplError("invalid_argument", msg, "invalid")


@dataclass(frozen=True)
class ObjectRef:
    type: str
    id: str


@dataclass(frozen=True)
class Subject:
    """A subject: an object, every object of a type (id "*"), or a subject set
    (with relation). It builds checks, relationships and lookups."""

    type: str
    id: str
    relation: str = ""

    def rel(self, relation: str) -> Subject:
        """The subject set of the holders of relation on this object, such as team:eng#member."""
        return Subject(self.type, self.id, relation)

    def can(self, permission: str) -> Asking:
        """Starts a check or a lookup: user("alice").can("edit").on("document", "readme")."""
        return Asking(self, permission)

    def as_(self, relation: str) -> Granting:
        """Starts a relationship: user("alice").as_("editor").on("document", "readme")."""
        return Granting(self, relation)

    def __str__(self) -> str:
        return f"{self.type}:{self.id}" + (f"#{self.relation}" if self.relation else "")


@dataclass(frozen=True)
class Caveat:
    """The condition a relationship holds under: a caveat the schema
    declares, by name, and the context stored with it, a JSON object of some
    of its parameters. None or {} stores none."""

    name: str
    context: dict[str, Any] | None = None

    # A dict can't be hashed; equal caveats have equal names.
    def __hash__(self) -> int:
        return hash(self.name)

    def __str__(self) -> str:
        """[name], or [name:{context}] with the context as compact JSON, its keys sorted."""
        if not self.context:
            return f"[{self.name}]"
        try:
            return f"[{self.name}:{format_context(check_context(self.context, 'a caveat'))}]"
        except TuplError:
            return f"[{self.name}:{self.context!r}]"


@dataclass(frozen=True)
class Relationship:
    resource: ObjectRef
    relation: str
    subject: Subject
    # When the relationship stops counting: a timezone-aware datetime, kept
    # to the microsecond. None never expires.
    expires_at: datetime | None = None
    # The condition it holds under; None for none.
    caveat: Caveat | None = None

    def until(self, t: datetime) -> Relationship:
        """The relationship, expiring at t, a timezone-aware datetime. The
        schema must allow its subject type "with expiration"."""
        return dataclasses.replace(self, expires_at=t)

    def caveated(self, name: str, context: dict[str, Any] | None = None) -> Relationship:
        """The relationship, holding only under caveat name, with context
        stored with it: some of the caveat's parameters. The schema must
        allow its subject type "with name"."""
        return dataclasses.replace(self, caveat=Caveat(name, context))

    def __str__(self) -> str:
        """document:readme#owner@user:alice, and
        document:readme#viewer@user:alice[on_net:{"cidr":"10.0.0.0/8"}][expiration:2026-12-31T00:00:00Z]
        for one under a caveat that expires."""
        key = f"{self.resource.type}:{self.resource.id}#{self.relation}@{self.subject}"
        if self.caveat is not None:
            key += str(self.caveat)
        if self.expires_at is None:
            return key
        try:
            return f"{key}[expiration:{format_expiration(check_expiration(self.expires_at, 'a relationship'))}]"
        except TuplError:
            return f"{key}[expiration:{self.expires_at!r}]"


@dataclass(frozen=True)
class CheckRequest:
    resource: ObjectRef
    permission: str
    subject: Subject
    # Another system's decision for the same question; None sends none.
    legacy_allowed: bool | None = None
    # Caveats' parameters; None sends none.
    context: dict[str, Any] | None = None

    def compared_with(self, allowed: bool) -> CheckRequest:
        """The check, carrying another system's decision for the same
        question, such as the system tupl replaces. The answer doesn't
        change: the server compares the two, counts the outcome and logs a
        disagreement."""
        return dataclasses.replace(self, legacy_allowed=allowed)

    def with_(self, context: dict[str, Any] | None) -> CheckRequest:
        """The check with caveats' parameters, a JSON object:
        .with_({"user_ip": ip}). Where a relationship stores a value for the
        same parameter, the stored one wins."""
        return dataclasses.replace(self, context=context)


@dataclass(frozen=True)
class Decision:
    """A check's answer. "conditional" is an answer that rests on a caveat
    the check's context doesn't decide; missing names the parameters it
    lacks, sorted."""

    result: Literal["allowed", "denied", "conditional"]
    missing: tuple[str, ...] = ()


@dataclass(frozen=True)
class LookupRequest:
    resource_type: str
    permission: str
    subject: Subject
    # Caveats' parameters; None sends none. A lookup returns only what is
    # allowed, never what is conditional.
    context: dict[str, Any] | None = None

    def with_(self, context: dict[str, Any] | None) -> LookupRequest:
        """The lookup with caveats' parameters, as CheckRequest.with_."""
        return dataclasses.replace(self, context=context)


@dataclass(frozen=True)
class SubjectsRequest:
    resource: ObjectRef
    permission: str
    subject_type: str
    # Caveats' parameters, as in LookupRequest.
    context: dict[str, Any] | None = None

    def with_(self, context: dict[str, Any] | None) -> SubjectsRequest:
        """The lookup with caveats' parameters, as CheckRequest.with_."""
        return dataclasses.replace(self, context=context)


@dataclass(frozen=True)
class Asking:
    subject: Subject
    permission: str

    def on(self, type: str, id: str) -> CheckRequest:
        return CheckRequest(ObjectRef(type, id), self.permission, self.subject)

    def all(self, resource_type: str) -> LookupRequest:
        """Every resource of a type the subject has the permission on."""
        return LookupRequest(resource_type, self.permission, self.subject)


@dataclass(frozen=True)
class Granting:
    subject: Subject
    relation: str

    def on(self, type: str, id: str) -> Relationship:
        return Relationship(ObjectRef(type, id), self.relation, self.subject)


@dataclass(frozen=True)
class SubjectsAsking:
    subject_type: str
    permission: str

    def on(self, type: str, id: str) -> SubjectsRequest:
        return SubjectsRequest(ObjectRef(type, id), self.permission, self.subject_type)


@dataclass(frozen=True)
class SubjectsOf:
    subject_type: str

    def can(self, permission: str) -> SubjectsAsking:
        return SubjectsAsking(self.subject_type, permission)


def user(id: str) -> Subject:
    """The subject user:id."""
    return Subject("user", id)


def obj(type: str, id: str) -> Subject:
    """The subject type:id."""
    return Subject(type, id)


def everyone(type: str) -> Subject:
    """type:*, every subject of a type. It can be granted where the schema allows it, and can't be checked."""
    return Subject(type, "*")


def subjects(type: str) -> SubjectsOf:
    """Starts a subject lookup: subjects("user").can("view").on("document", "readme")."""
    return SubjectsOf(type)


@dataclass(frozen=True)
class SubjectFilter:
    type: str
    id: str = ""
    # "" matches only plain subjects; None matches any.
    relation: str | None = None
    non_wildcard: bool = False


@dataclass(frozen=True)
class Filter:
    """Selects relationships; empty fields match anything."""

    resource_type: str = ""
    resource_id: str = ""
    relation: str = ""
    subject: SubjectFilter | None = None


def match(resource_type: str, resource_id: str = "", relation: str = "") -> Filter:
    """A filter on a resource type, id and relation; omitted parts match anything."""
    return Filter(resource_type, resource_id, relation)


UPDATES = ("touch", "create", "delete")
CONDITIONS = ("require", "forbid", "ensure", "ensure_none")


@dataclass(frozen=True)
class WriteOp:
    """One part of an atomic write: an update (relationships) or a condition (filter)."""

    kind: str
    relationships: tuple[Relationship, ...] = ()
    filter: Filter | None = None


def touch(*rels: Relationship) -> WriteOp:
    """Writes relationships, leaving existing ones in place."""
    return WriteOp("touch", rels)


def create(*rels: Relationship) -> WriteOp:
    """Writes relationships and fails if any exists."""
    return WriteOp("create", rels)


def delete(*rels: Relationship) -> WriteOp:
    """Removes relationships; missing ones are ignored."""
    return WriteOp("delete", rels)


def require(f: Filter) -> WriteOp:
    """The write fails unless f matches before it."""
    return WriteOp("require", filter=f)


def forbid(f: Filter) -> WriteOp:
    """The write fails if f matches before it."""
    return WriteOp("forbid", filter=f)


def ensure(f: Filter) -> WriteOp:
    """The write fails unless f matches after it, as in "the account still has an owner"."""
    return WriteOp("ensure", filter=f)


def ensure_none(f: Filter) -> WriteOp:
    """The write fails if f matches after it."""
    return WriteOp("ensure_none", filter=f)


@dataclass(frozen=True)
class Consistency:
    """How fresh a read must be: latest, at_least, exact or full."""

    mode: str = "latest"
    token: str = ""


def latest() -> Consistency:
    """A recent revision, at most the server's max staleness old. The default."""
    return Consistency("latest")


def at_least(token: str) -> Consistency:
    """At least as fresh as token, so a read after a write sees it."""
    return Consistency("at_least", token)


def exact(token: str) -> Consistency:
    """Exactly token's revision."""
    return Consistency("exact", token)


def full() -> Consistency:
    """The head."""
    return Consistency("full")


@dataclass(frozen=True)
class Explanation:
    """Why a check was decided."""

    kind: str
    allowed: bool
    object: ObjectRef | None = None
    relation: str = ""
    expr: str = ""
    relationship: str = ""
    note: str = ""
    children: tuple[Explanation, ...] = ()
    more: int = 0
    # When not allowed: neither allowed nor denied, as the node rests on a
    # caveat the context leaves undecided, or one that failed. The note
    # says which.
    conditional: bool = False


@dataclass(frozen=True)
class Tree:
    """The expansion of a relation or permission."""

    kind: str
    object: ObjectRef | None = None
    relation: str = ""
    expr: str = ""
    subjects: tuple[Subject, ...] = ()
    children: tuple[Tree, ...] = ()


@dataclass(frozen=True)
class Orphans:
    reason: str
    filter: Filter
    count: int
    sample: tuple[Relationship, ...] = ()


@dataclass(frozen=True)
class SchemaResult:
    # The new schema's token, or "" for a dry run.
    token: str
    warnings: tuple[str, ...] = ()
    orphans: tuple[Orphans, ...] = field(default_factory=tuple)


# Inputs are checked at run time, before anything is sent. A dict is taken
# in place of a value only with exactly its fields, so a typo can't turn a
# guard off: resource_ID for resource_id would otherwise widen a condition
# to every resource.

_NESTED: dict[type, dict[str, type]] = {
    Relationship: {"resource": ObjectRef, "subject": Subject, "caveat": Caveat},
    CheckRequest: {"resource": ObjectRef, "subject": Subject},
    LookupRequest: {"subject": Subject},
    SubjectsRequest: {"resource": ObjectRef},
    Filter: {"subject": SubjectFilter},
}

_WHAT = {
    ObjectRef: "an object",
    Subject: "a subject",
    Relationship: "a relationship",
    Caveat: "a caveat",
    CheckRequest: "a check",
    LookupRequest: "a lookup",
    SubjectsRequest: "a subject lookup",
    Filter: "a filter",
    SubjectFilter: "a filter's subject",
    Consistency: "a consistency",
}


def coerce(cls: type, v: Any) -> Any:
    """v as a cls: a cls, or a dict with only cls's fields. Field types are
    checked either way."""
    what = _WHAT[cls]
    names = [f.name for f in dataclasses.fields(cls)]
    if isinstance(v, dict):
        # The constructor refuses a name it doesn't have.
        nested = _NESTED.get(cls, {})
        try:
            v = cls(**{k: coerce(nested[k], x) if k in nested and x is not None else x for k, x in v.items()})
        except TypeError as e:
            raise invalid(f"{what}: {e}; its fields are {', '.join(names)}") from None
    elif not isinstance(v, cls):
        raise invalid(f"{what} must be a {cls.__name__} or a dict, not {type(v).__name__}")
    for f in dataclasses.fields(cls):
        x = getattr(v, f.name)
        nested = _NESTED.get(cls, {}).get(f.name)
        if nested is not None:
            if x is None and (cls is Filter or f.name == "caveat"):
                continue
            coerce(nested, x)
        elif f.name == "non_wildcard":
            if not isinstance(x, bool):
                raise invalid(f"{what}: non_wildcard must be a bool")
        elif f.name == "legacy_allowed":
            if x is not None and not isinstance(x, bool):
                raise invalid(f"{what}: legacy_allowed must be a bool or None")
        elif f.name == "expires_at":
            if x is not None:
                check_expiration(x, what)
        elif f.name == "context":
            if x is not None:
                check_context(x, what)
        elif f.name == "relation" and cls is SubjectFilter:
            if x is not None and not isinstance(x, str):
                raise invalid(f"{what}: relation must be a str or None")
        elif not isinstance(x, str):
            raise invalid(f"{what}: {f.name} must be a str")
    # A caveat without a name would be no caveat: the relationship would
    # hold without its condition.
    if cls is Caveat and not v.name:
        raise invalid(f"{what} needs a name")
    return v


def check_context(x: Any, what: str) -> dict[str, Any]:
    """x, a caveat context: a dict with str keys that JSON can encode, with
    no NaN or infinity, which JSON has no form for."""
    if not isinstance(x, dict) or not all(isinstance(k, str) for k in x):
        raise invalid(f"{what}: context must be a dict with str keys, or None")
    try:
        format_context(x)
    except (TypeError, ValueError) as e:
        raise invalid(f"{what}: context isn't a JSON object: {e}") from None
    return x


def format_context(x: dict[str, Any]) -> str:
    """x as compact JSON with its keys sorted, the form a relationship's
    text shows it in."""
    return json.dumps(x, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False)


def parse_caveat(v: Any) -> Caveat | None:
    """A reply's caveat; None (JSON null, or no field) is none. Anything the
    server couldn't send is an error, never read as no caveat: that would
    show access under a condition as access without one."""
    if v is None:
        return None
    if isinstance(v, dict) and isinstance(v.get("name"), str) and v["name"]:
        context = v.get("context")
        if context is None or isinstance(context, dict):
            return Caveat(v["name"], context or None)
    raise TuplError("internal", f"the server sent a caveat that isn't a name and a JSON object: {v!r}")


# Expirations: after the epoch, and at most the last microsecond RFC 3339
# can write, in the year 9999. The server keeps microseconds, as datetime
# does.
EPOCH = datetime(1970, 1, 1, tzinfo=UTC)
_LAST = datetime(9999, 12, 31, 23, 59, 59, 999999, tzinfo=UTC) - EPOCH
_RFC3339 = re.compile(
    r"([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]{1,9}))?(?:Z|([+-])([0-9]{2}):([0-9]{2}))"
)


def check_expiration(t: Any, what: str) -> datetime:
    """t, a timezone-aware datetime after 1970 and before the year 10000, in
    UTC. A naive datetime is refused: its zone would be a guess."""
    if not isinstance(t, datetime):
        raise invalid(f"{what}: expires_at must be a datetime or None, not {type(t).__name__}")
    if t.utcoffset() is None:
        raise invalid(f"{what}: expires_at has no timezone; give one, such as datetime(..., tzinfo=UTC)")
    since = t - EPOCH
    if since <= timedelta(0) or since > _LAST:
        raise invalid(f"{what}: expires_at {t.isoformat()} must be after 1970 and before the year 10000")
    return EPOCH + since


def format_expiration(u: datetime) -> str:
    """u, a datetime in UTC, as the server keeps it: RFC 3339 with no trailing
    zeros in the fraction, 2026-12-31T00:00:00.5Z."""
    frac = f"{u.microsecond:06d}".rstrip("0")
    return f"{u.year:04d}-{u.month:02d}-{u.day:02d}T{u.hour:02d}:{u.minute:02d}:{u.second:02d}" + (
        f".{frac}Z" if frac else "Z"
    )


def parse_expiration(v: Any) -> datetime | None:
    """A reply's expiresAt as a datetime in UTC, exact to the microsecond.
    None (JSON null, or no field) is no expiration. Anything that isn't a
    time the server could send is an error, never read as no expiration."""
    if v is None:
        return None
    m = _RFC3339.fullmatch(v) if isinstance(v, str) else None
    if m is not None:
        frac = (m[7] or "").ljust(9, "0")
        offset = timedelta(hours=int(m[9] or 0), minutes=int(m[10] or 0))
        # Digits past the microsecond would be lost, so they must be zeros.
        if frac[6:] == "000" and int(m[10] or 0) < 60 and offset < timedelta(days=1):
            try:
                t = datetime(
                    *(int(m[i]) for i in range(1, 7)),
                    int(frac[:6]),
                    tzinfo=timezone(-offset if m[8] == "-" else offset),
                )
            except ValueError:
                pass
            else:
                since = t - EPOCH
                if timedelta(0) < since <= _LAST:
                    return EPOCH + since
    raise TuplError(
        "internal",
        f"the server sent an expiresAt that isn't an RFC 3339 time after 1970 and before the year 10000, to the microsecond: {v!r}",
    )


def check_op(o: Any) -> WriteOp:
    if not isinstance(o, WriteOp):
        raise invalid(
            f"a write op must be made by touch, create, delete, require, forbid, ensure or ensure_none, not {type(o).__name__}"
        )
    if o.kind in UPDATES:
        if o.filter is not None:
            raise invalid(f"a {o.kind} op has relationships, not a filter")
        return WriteOp(o.kind, tuple(coerce(Relationship, r) for r in o.relationships))
    if o.kind in CONDITIONS:
        if o.relationships:
            raise invalid(f"a {o.kind} op has a filter, not relationships")
        return WriteOp(o.kind, filter=coerce(Filter, o.filter))
    raise invalid(f"unknown write op {o.kind!r}; use touch, create, delete, require, forbid, ensure or ensure_none")


def check_consistency(c: Any) -> Consistency:
    c = coerce(Consistency, c)
    if c.mode in ("at_least", "exact"):
        if not c.token:
            raise invalid(f"a {c.mode} consistency needs a token")
    elif c.mode in ("latest", "full"):
        if c.token:
            raise invalid(f"a {c.mode} consistency takes no token")
    else:
        raise invalid(f"unknown consistency mode {c.mode!r}; use latest(), at_least(tok), exact(tok) or full()")
    return c
