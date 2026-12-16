"""The values the client takes and returns, their builders, and the checks of
inputs that come in as plain dicts."""

from __future__ import annotations

import dataclasses
from dataclasses import dataclass, field
from typing import Any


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
class Relationship:
    resource: ObjectRef
    relation: str
    subject: Subject

    def __str__(self) -> str:
        return f"{self.resource.type}:{self.resource.id}#{self.relation}@{self.subject}"


@dataclass(frozen=True)
class CheckRequest:
    resource: ObjectRef
    permission: str
    subject: Subject
    # Another system's decision for the same question; None sends none.
    legacy_allowed: bool | None = None

    def compared_with(self, allowed: bool) -> CheckRequest:
        """The check, carrying another system's decision for the same
        question, such as the system tupl replaces. The answer doesn't
        change: the server compares the two, counts the outcome and logs a
        disagreement."""
        return dataclasses.replace(self, legacy_allowed=allowed)


@dataclass(frozen=True)
class LookupRequest:
    resource_type: str
    permission: str
    subject: Subject


@dataclass(frozen=True)
class SubjectsRequest:
    resource: ObjectRef
    permission: str
    subject_type: str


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
    Relationship: {"resource": ObjectRef, "subject": Subject},
    CheckRequest: {"resource": ObjectRef, "subject": Subject},
    LookupRequest: {"subject": Subject},
    SubjectsRequest: {"resource": ObjectRef},
    Filter: {"subject": SubjectFilter},
}

_WHAT = {
    ObjectRef: "an object",
    Subject: "a subject",
    Relationship: "a relationship",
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
            if x is None and cls is Filter:
                continue
            coerce(nested, x)
        elif f.name == "non_wildcard":
            if not isinstance(x, bool):
                raise invalid(f"{what}: non_wildcard must be a bool")
        elif f.name == "legacy_allowed":
            if x is not None and not isinstance(x, bool):
                raise invalid(f"{what}: legacy_allowed must be a bool or None")
        elif f.name == "relation" and cls is SubjectFilter:
            if x is not None and not isinstance(x, str):
                raise invalid(f"{what}: relation must be a str or None")
        elif not isinstance(x, str):
            raise invalid(f"{what}: {f.name} must be a str")
    return v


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
