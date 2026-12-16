//! The values the client takes and returns, and their builders.

use std::fmt;
use std::time::SystemTime;

use serde_json::{Map, Value};

/// An opaque revision token: what a write returns.
pub type Token = String;

/// Caveats' parameters, a JSON object: given with a check or a lookup, or
/// stored with a relationship's caveat. Where both set a parameter, the
/// stored one wins.
pub type Context = Map<String, Value>;

/// An object: `document:readme`.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub struct ObjectRef {
    pub typ: String,
    pub id: String,
}

/// A subject: an object, every object of a type (id `*`), or a subject set
/// (with a relation, `team:eng#member`). It builds checks, relationships and
/// lookups.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub struct Subject {
    pub typ: String,
    pub id: String,
    /// Empty for a plain subject.
    pub relation: String,
}

impl Subject {
    /// The subject set of the holders of `relation` on this object.
    pub fn rel(&self, relation: &str) -> Subject {
        Subject {
            relation: relation.into(),
            ..self.clone()
        }
    }

    /// Starts a check or a lookup: `user("alice").can("edit").on("document", "readme")`.
    pub fn can(&self, permission: &str) -> Asking {
        Asking {
            subject: self.clone(),
            permission: permission.into(),
        }
    }

    /// Starts a relationship: `user("alice").as_("editor").on("document", "readme")`.
    pub fn as_(&self, relation: &str) -> Granting {
        Granting {
            subject: self.clone(),
            relation: relation.into(),
        }
    }
}

impl fmt::Display for Subject {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}:{}", self.typ, self.id)?;
        if !self.relation.is_empty() {
            write!(f, "#{}", self.relation)?;
        }
        Ok(())
    }
}

/// The subject `user:id`.
pub fn user(id: &str) -> Subject {
    obj("user", id)
}

/// The subject `typ:id`.
pub fn obj(typ: &str, id: &str) -> Subject {
    Subject {
        typ: typ.into(),
        id: id.into(),
        relation: String::new(),
    }
}

/// `typ:*`, every subject of a type. It can be granted where the schema
/// allows it, and can't be checked.
pub fn everyone(typ: &str) -> Subject {
    obj(typ, "*")
}

/// A relationship's caveat: a caveat of the schema, and the context stored
/// with it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Caveat {
    pub name: String,
    /// The parameters stored with the relationship; empty for none.
    pub context: Context,
}

/// `[name]`, or `[name:{"cidr":"10.0.0.0/8"}]` with the stored context as
/// compact JSON, its keys sorted at every level, as Go's json.Marshal writes
/// a map.
impl fmt::Display for Caveat {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.context.is_empty() {
            return write!(f, "[{}]", self.name);
        }
        let mut s = String::new();
        sorted_json(&Value::Object(self.context.clone()), &mut s);
        write!(f, "[{}:{s}]", self.name)
    }
}

/// Writes `v` as compact JSON with every object's keys sorted, whatever
/// order the map keeps (serde_json's preserve_order feature keeps insertion
/// order).
fn sorted_json(v: &Value, out: &mut String) {
    match v {
        Value::Object(m) => {
            let mut pairs: Vec<(&String, &Value)> = m.iter().collect();
            pairs.sort_by(|a, b| a.0.cmp(b.0));
            out.push('{');
            for (i, (k, v)) in pairs.into_iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                out.push_str(&Value::from(k.as_str()).to_string());
                out.push(':');
                sorted_json(v, out);
            }
            out.push('}');
        }
        Value::Array(a) => {
            out.push('[');
            for (i, v) in a.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                sorted_json(v, out);
            }
            out.push(']');
        }
        _ => out.push_str(&v.to_string()),
    }
}

/// The subject has the relation on the resource, under `caveat` and until
/// `expires_at` when they are set.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Relationship {
    pub resource: ObjectRef,
    pub relation: String,
    pub subject: Subject,
    /// The condition the relationship holds under; None for none. A
    /// relation accepts it only where its schema lists the subject type
    /// `with` that caveat.
    pub caveat: Option<Caveat>,
    /// When the relationship stops counting, kept to the microsecond; None
    /// for never. A write refuses a time with nanoseconds, one at or before
    /// 1970, and one past the year 9999, rather than round it.
    pub expires_at: Option<SystemTime>,
}

impl Relationship {
    /// The relationship, expiring at `t`:
    /// `user("alice").as_("viewer").on("document", "readme").until(t)`.
    pub fn until(mut self, t: SystemTime) -> Relationship {
        self.expires_at = Some(t);
        self
    }

    /// The relationship, under the schema's caveat `name` with `context`
    /// stored with it (empty for none):
    /// `user("alice").as_("viewer").on("document", "readme").caveated("on_net", ctx)`.
    pub fn caveated(mut self, name: &str, context: Context) -> Relationship {
        self.caveat = Some(Caveat {
            name: name.into(),
            context,
        });
        self
    }
}

/// The canonical form, `document:readme#viewer@user:alice`, ending in its
/// caveat, `[on_net]` or `[on_net:{"cidr":"10.0.0.0/8"}]`, and then
/// `[expiration:2026-12-31T00:00:00Z]` when it expires.
impl fmt::Display for Relationship {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(
            f,
            "{}:{}#{}@{}",
            self.resource.typ, self.resource.id, self.relation, self.subject
        )?;
        if let Some(c) = &self.caveat {
            write!(f, "{c}")?;
        }
        if let Some(t) = self.expires_at {
            let s = crate::rfc3339::format(t);
            write!(f, "[expiration:{}]", s.as_deref().unwrap_or("out of range"))?;
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct CheckRequest {
    pub resource: ObjectRef,
    pub permission: String,
    pub subject: Subject,
    /// Another system's decision for the same question; None sends none.
    pub legacy_allowed: Option<bool>,
    /// Caveats' parameters; empty sends none.
    pub context: Context,
}

impl CheckRequest {
    /// The check, with caveats' parameters:
    /// `user("alice").can("view").on("document", "readme").with(ctx)`. A
    /// caveat they don't decide makes the answer conditional, which
    /// [`crate::Client::check`] reads as a denial and
    /// [`crate::Client::decide`] tells apart.
    pub fn with(mut self, context: Context) -> CheckRequest {
        self.context = context;
        self
    }

    /// The check, carrying another system's decision for the same
    /// question, such as the system tupl replaces. The answer doesn't
    /// change: the server compares the two, counts the outcome and logs a
    /// disagreement.
    pub fn compared_with(mut self, allowed: bool) -> CheckRequest {
        self.legacy_allowed = Some(allowed);
        self
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct LookupRequest {
    pub resource_type: String,
    pub permission: String,
    pub subject: Subject,
    /// Caveats' parameters; empty sends none.
    pub context: Context,
}

impl LookupRequest {
    /// The lookup, with caveats' parameters. It returns only what they
    /// allow, never what is conditional.
    pub fn with(mut self, context: Context) -> LookupRequest {
        self.context = context;
        self
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SubjectsRequest {
    pub resource: ObjectRef,
    pub permission: String,
    pub subject_type: String,
    /// Caveats' parameters; empty sends none.
    pub context: Context,
}

impl SubjectsRequest {
    /// The lookup, with caveats' parameters. It returns only what they
    /// allow, never what is conditional.
    pub fn with(mut self, context: Context) -> SubjectsRequest {
        self.context = context;
        self
    }
}

/// A check's answer, from [`crate::Client::decide`].
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub enum Decision {
    /// The server answered RESULT_HAS_PERMISSION.
    Allowed,
    /// Any other answer but a conditional one, an unknown one included.
    Denied,
    /// A caveat the request's context doesn't decide stands in the way: not
    /// an allow.
    Conditional {
        /// The parameters the context lacks, sorted.
        missing: Vec<String>,
    },
}

/// A check or a lookup without its resource.
#[derive(Clone, Debug)]
pub struct Asking {
    subject: Subject,
    permission: String,
}

impl Asking {
    pub fn on(self, typ: &str, id: &str) -> CheckRequest {
        CheckRequest {
            resource: ObjectRef {
                typ: typ.into(),
                id: id.into(),
            },
            permission: self.permission,
            subject: self.subject,
            legacy_allowed: None,
            context: Context::new(),
        }
    }

    /// Every resource of a type the subject has the permission on.
    pub fn all(self, resource_type: &str) -> LookupRequest {
        LookupRequest {
            resource_type: resource_type.into(),
            permission: self.permission,
            subject: self.subject,
            context: Context::new(),
        }
    }
}

/// A relationship without its resource.
#[derive(Clone, Debug)]
pub struct Granting {
    subject: Subject,
    relation: String,
}

impl Granting {
    pub fn on(self, typ: &str, id: &str) -> Relationship {
        Relationship {
            resource: ObjectRef {
                typ: typ.into(),
                id: id.into(),
            },
            relation: self.relation,
            subject: self.subject,
            caveat: None,
            expires_at: None,
        }
    }
}

/// Starts a subject lookup: `subjects("user").can("view").on("document", "readme")`.
pub fn subjects(typ: &str) -> SubjectsOf {
    SubjectsOf { typ: typ.into() }
}

#[derive(Clone, Debug)]
pub struct SubjectsOf {
    typ: String,
}

impl SubjectsOf {
    pub fn can(self, permission: &str) -> SubjectsAsking {
        SubjectsAsking {
            typ: self.typ,
            permission: permission.into(),
        }
    }
}

#[derive(Clone, Debug)]
pub struct SubjectsAsking {
    typ: String,
    permission: String,
}

impl SubjectsAsking {
    pub fn on(self, typ: &str, id: &str) -> SubjectsRequest {
        SubjectsRequest {
            resource: ObjectRef {
                typ: typ.into(),
                id: id.into(),
            },
            permission: self.permission,
            subject_type: self.typ,
            context: Context::new(),
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct SubjectFilter {
    pub typ: String,
    /// Empty matches any id.
    pub id: String,
    /// `Some("")` matches only plain subjects; `None` matches any.
    pub relation: Option<String>,
    pub non_wildcard: bool,
}

/// Selects relationships; empty fields match anything.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Filter {
    pub resource_type: String,
    pub resource_id: String,
    pub relation: String,
    pub subject: Option<SubjectFilter>,
}

/// A filter on a resource type, id and relation; empty parts match anything.
/// (`match` is a keyword.)
pub fn match_(resource_type: &str, resource_id: &str, relation: &str) -> Filter {
    Filter {
        resource_type: resource_type.into(),
        resource_id: resource_id.into(),
        relation: relation.into(),
        subject: None,
    }
}

/// One part of an atomic write: an update or a condition.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum WriteOp {
    Touch(Vec<Relationship>),
    Create(Vec<Relationship>),
    Delete(Vec<Relationship>),
    Require(Filter),
    Forbid(Filter),
    Ensure(Filter),
    EnsureNone(Filter),
}

/// Writes relationships, leaving existing ones in place.
pub fn touch(rels: &[Relationship]) -> WriteOp {
    WriteOp::Touch(rels.to_vec())
}

/// Writes relationships and fails if any exists.
pub fn create(rels: &[Relationship]) -> WriteOp {
    WriteOp::Create(rels.to_vec())
}

/// Removes relationships; missing ones are ignored.
pub fn delete(rels: &[Relationship]) -> WriteOp {
    WriteOp::Delete(rels.to_vec())
}

/// The write fails unless `f` matches before it.
pub fn require(f: Filter) -> WriteOp {
    WriteOp::Require(f)
}

/// The write fails if `f` matches before it.
pub fn forbid(f: Filter) -> WriteOp {
    WriteOp::Forbid(f)
}

/// The write fails unless `f` matches after it, as in "the account still has an owner".
pub fn ensure(f: Filter) -> WriteOp {
    WriteOp::Ensure(f)
}

/// The write fails if `f` matches after it.
pub fn ensure_none(f: Filter) -> WriteOp {
    WriteOp::EnsureNone(f)
}

/// How fresh a read must be.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub enum Consistency {
    /// A recent revision, at most the server's max staleness old. The default.
    #[default]
    Latest,
    /// At least as fresh as the token, so a read after a write sees it.
    AtLeast(Token),
    /// Exactly the token's revision.
    Exact(Token),
    /// The head.
    Full,
}

impl Consistency {
    pub fn at_least(tok: &str) -> Consistency {
        Consistency::AtLeast(tok.into())
    }

    pub fn exact(tok: &str) -> Consistency {
        Consistency::Exact(tok.into())
    }
}

/// Why a check was decided.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Explanation {
    pub kind: String,
    pub allowed: bool,
    pub object: Option<ObjectRef>,
    pub relation: String,
    pub expr: String,
    pub relationship: String,
    pub note: String,
    pub children: Vec<Explanation>,
    pub more: i64,
    /// When not allowed: neither allowed nor denied, as the node rests on a
    /// caveat the context leaves undecided, or one that failed. The note
    /// says which.
    pub conditional: bool,
}

/// The expansion of a relation or permission.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Tree {
    pub kind: String,
    pub object: Option<ObjectRef>,
    pub relation: String,
    pub expr: String,
    pub subjects: Vec<Subject>,
    pub children: Vec<Tree>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Orphans {
    pub reason: String,
    pub filter: Filter,
    pub count: i64,
    pub sample: Vec<Relationship>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SchemaResult {
    /// The new schema's token, or empty for a dry run.
    pub token: Token,
    pub warnings: Vec<String>,
    pub orphans: Vec<Orphans>,
}

/// How a schema is written.
#[derive(Clone, Copy, Debug, Default)]
pub struct SchemaOptions {
    /// Write it even if it orphans stored relationships.
    pub force: bool,
    /// Report what it would do without writing it.
    pub dry_run: bool,
}

/// The kind of an error, as the server reports it. Displayed as its
/// snake_case name, such as `failed_precondition`.
#[non_exhaustive]
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum Code {
    Canceled,
    Unknown,
    InvalidArgument,
    DeadlineExceeded,
    NotFound,
    AlreadyExists,
    PermissionDenied,
    ResourceExhausted,
    FailedPrecondition,
    Aborted,
    OutOfRange,
    Unimplemented,
    Internal,
    Unavailable,
    DataLoss,
    Unauthenticated,
}

const CODES: [(Code, &str); 16] = [
    (Code::Canceled, "canceled"),
    (Code::Unknown, "unknown"),
    (Code::InvalidArgument, "invalid_argument"),
    (Code::DeadlineExceeded, "deadline_exceeded"),
    (Code::NotFound, "not_found"),
    (Code::AlreadyExists, "already_exists"),
    (Code::PermissionDenied, "permission_denied"),
    (Code::ResourceExhausted, "resource_exhausted"),
    (Code::FailedPrecondition, "failed_precondition"),
    (Code::Aborted, "aborted"),
    (Code::OutOfRange, "out_of_range"),
    (Code::Unimplemented, "unimplemented"),
    (Code::Internal, "internal"),
    (Code::Unavailable, "unavailable"),
    (Code::DataLoss, "data_loss"),
    (Code::Unauthenticated, "unauthenticated"),
];

impl Code {
    /// The code's name on the wire, such as `failed_precondition`.
    pub fn as_str(self) -> &'static str {
        CODES
            .iter()
            .find(|(c, _)| *c == self)
            .map_or("unknown", |(_, s)| s)
    }

    /// The code with this name; a name no client knows is `Unknown`.
    pub fn from_name(name: &str) -> Code {
        CODES
            .iter()
            .find(|(_, s)| *s == name)
            .map_or(Code::Unknown, |(c, _)| *c)
    }

    /// Whether a client knows this name.
    pub(crate) fn known(name: &str) -> bool {
        CODES.iter().any(|(_, s)| *s == name)
    }
}

impl fmt::Display for Code {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

/// An error from the server, or from the call.
#[derive(Clone, PartialEq, Eq)]
pub struct Error {
    code: Code,
    message: String,
    reason: String,
    request_id: String,
}

impl Error {
    pub(crate) fn new(code: &str, message: impl Into<String>) -> Error {
        Error {
            code: Code::from_name(code),
            message: message.into(),
            reason: String::new(),
            request_id: String::new(),
        }
    }

    pub(crate) fn full(
        code: &str,
        message: impl Into<String>,
        reason: &str,
        request_id: &str,
    ) -> Error {
        Error {
            code: Code::from_name(code),
            message: message.into(),
            reason: reason.into(),
            request_id: request_id.into(),
        }
    }

    /// The server's code.
    pub fn code(&self) -> Code {
        self.code
    }

    /// Which error it is when a code covers several: precondition, no_schema, orphans, ...
    pub fn reason(&self) -> &str {
        &self.reason
    }

    pub fn request_id(&self) -> &str {
        &self.request_id
    }

    pub fn message(&self) -> &str {
        &self.message
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "tupl: {}: {}", self.code, self.message)?;
        if !self.request_id.is_empty() {
            write!(f, " (request {})", self.request_id)?;
        }
        Ok(())
    }
}

// By hand, to say exactly what an error shows.
impl fmt::Debug for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Error")
            .field("code", &self.code)
            .field("message", &self.message)
            .field("reason", &self.reason)
            .field("request_id", &self.request_id)
            .finish()
    }
}

impl std::error::Error for Error {}

pub type Result<T, E = Error> = std::result::Result<T, E>;
