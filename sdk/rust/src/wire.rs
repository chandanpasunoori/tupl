//! The server's JSON, read and written field by field, and the rules both
//! clients share: how a reply becomes an error, and when to retry.

use std::hash::{BuildHasher, RandomState};
use std::time::{Duration, Instant};

use reqwest::header::{HeaderMap, HeaderValue};
use serde_json::{Map, Value, json};

use crate::rfc3339;
use crate::types::*;

pub(crate) const ATTEMPTS: u32 = 3;

pub(crate) const USER_AGENT: &str = concat!("tupl-rust/", env!("CARGO_PKG_VERSION"));

/// Reads are retried on unavailable and aborted; writes only when nothing was written.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Kind {
    Read,
    Write,
}

/// What both clients share: where the server is, the key, and how calls go.
#[derive(Clone)]
pub(crate) struct Settings {
    pub url: String,
    /// Marked sensitive, so the HTTP stack never logs or prints it.
    pub auth: Option<HeaderValue>,
    pub timeout: Duration,
    pub page_size: u32,
    pub backoff: Duration,
    pub consistency: Consistency,
    pub deadline: Option<Instant>,
}

/// A zero timeout or retry backoff is a mistake, not "none" or "no wait":
/// refused, as in the other SDKs.
pub(crate) fn check_durations(timeout: Duration, backoff: Duration) -> Result<()> {
    for (name, d) in [("timeout", timeout), ("retry backoff", backoff)] {
        if d.is_zero() {
            return Err(Error::full(
                "invalid_argument",
                format!("the {name} must be positive"),
                "invalid",
                "",
            ));
        }
    }
    Ok(())
}

/// Whether the URL has a user or a password: an @ between :// and the path.
fn has_credentials(url: &str) -> bool {
    url.split_once("://")
        .is_some_and(|(_, rest)| rest.split('/').next().unwrap_or("").contains('@'))
}

impl Settings {
    pub fn new(url: &str, key: Option<&str>) -> Result<Settings> {
        // A bad URL is the caller's mistake, not a server that's down: it
        // fails here, and is never retried.
        // A path prefix is fine; a query or a fragment would end up before
        // the path, and a user or password would stand in for the key. The
        // message never shows the URL, which may hold a password.
        let ok = reqwest::Url::parse(url)
            .is_ok_and(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some())
            && !url.contains(['?', '#'])
            && !has_credentials(url);
        if !ok {
            return Err(Error::full(
                "invalid_argument",
                "the URL must be http:// or https:// with a host, and no user, password, query or fragment",
                "invalid",
                "",
            ));
        }
        // A key is visible ASCII (0x21-0x7E), all the server puts in one; the
        // message never shows the key, nor where in it the bad character was.
        let bad_key = || {
            Error::full(
                "invalid_argument",
                "the key must be visible ASCII, with no space or control character; a key read from a file may end in a newline",
                "invalid",
                "",
            )
        };
        if key.is_some_and(|k| k.chars().any(|c| !c.is_ascii_graphic())) {
            return Err(bad_key());
        }
        let auth = match key {
            None | Some("") => None,
            Some(k) => {
                let mut v = HeaderValue::from_str(&format!("Bearer {k}")).map_err(|_| bad_key())?;
                v.set_sensitive(true);
                Some(v)
            }
        };
        Ok(Settings {
            url: url.trim_end_matches('/').into(),
            auth,
            timeout: Duration::from_secs(10),
            page_size: 0,
            backoff: Duration::from_millis(100),
            consistency: Consistency::Latest,
            deadline: None,
        })
    }

    /// The call's deadline: the timeout, or the view's deadline if sooner.
    /// A timeout past what an Instant holds, such as Duration::MAX,
    /// saturates at a century instead of panicking.
    pub fn deadline(&self) -> Instant {
        let now = Instant::now();
        let d = now
            .checked_add(self.timeout)
            .unwrap_or_else(|| now + Duration::from_secs(100 * 365 * 86_400));
        self.deadline.map_or(d, |v| v.min(d))
    }

    pub fn url(&self, path: &str) -> String {
        format!("{}/tupl.v1.{path}", self.url)
    }

    /// The request's headers, the key included, and the time left.
    pub fn headers(&self, left: Duration) -> HeaderMap {
        let mut h = HeaderMap::new();
        h.insert("content-type", HeaderValue::from_static("application/json"));
        h.insert("connect-protocol-version", HeaderValue::from_static("1"));
        h.insert("user-agent", HeaderValue::from_static(USER_AGENT));
        // Connect allows 10 digits; past that, as connect-go does, the
        // header is left off.
        if left.as_millis() <= 9_999_999_999
            && let Ok(v) = HeaderValue::from_str(&left.as_millis().max(1).to_string())
        {
            h.insert("connect-timeout-ms", v);
        }
        if let Some(a) = &self.auth {
            h.insert("authorization", a.clone());
        }
        h
    }

    /// Full jitter: a random wait up to base * 2^(attempt-1), capped at 2s.
    /// The base is capped first, so a huge one can't overflow.
    pub fn wait(&self, attempt: u32) -> Duration {
        let most = Duration::from_secs(2);
        let cap = (self.backoff.min(most) * 2u32.pow(attempt - 1)).min(most);
        let r = RandomState::new().hash_one(Instant::now()) as f64 / u64::MAX as f64;
        cap.mul_f64(r)
    }
}

/// Whether a failed request may be sent again. A read always may. A write
/// only when nothing was written: the server aborted it because the schema
/// changed, or no connection was made. An unavailable after a write was
/// sent is an unknown outcome: a retry could undo a revoke made in between.
pub(crate) fn retryable(kind: Kind, err: &Error, sent: bool) -> bool {
    if err.code() == Code::Aborted {
        return kind == Kind::Read || err.reason() == "schema_changed";
    }
    err.code() == Code::Unavailable && (kind == Kind::Read || !sent)
}

/// The error a failed exchange is, and whether the request was sent.
pub(crate) fn transport_error(e: &reqwest::Error) -> (Error, bool) {
    if e.is_timeout() {
        return (
            Error::new("deadline_exceeded", "the call's deadline passed"),
            true,
        );
    }
    // Only a connection that was never made means nothing was sent.
    let mut msg = e.to_string();
    let mut src = std::error::Error::source(e);
    while let Some(s) = src {
        msg.push_str(": ");
        msg.push_str(&s.to_string());
        src = s.source();
    }
    (Error::new("unavailable", msg), !e.is_connect())
}

/// Connect's code for an HTTP status without a Connect error.
fn status_code(status: u16) -> &'static str {
    match status {
        400 => "internal",
        401 => "unauthenticated",
        403 => "permission_denied",
        404 => "unimplemented",
        429 | 502 | 503 | 504 => "unavailable",
        _ => "unknown",
    }
}

/// The message of a reply, or the error it is, read as Connect reads it.
pub(crate) fn reply(status: u16, headers: &HeaderMap, body: &[u8]) -> Result<Map<String, Value>> {
    let get = |k: &str| headers.get(k).and_then(|v| v.to_str().ok()).unwrap_or("");
    let request_id = get("tupl-request-id");
    let is_json = get("content-type")
        .to_ascii_lowercase()
        .starts_with("application/json");
    let m: Option<Map<String, Value>> = if is_json {
        serde_json::from_slice::<Value>(body)
            .ok()
            .and_then(|v| v.as_object().cloned())
    } else {
        None
    };
    if !(200..300).contains(&status) {
        // A Connect error is a JSON object in a reply labelled JSON. Anything
        // else, such as a proxy's page, gets Connect's code for the status,
        // and its headers count for nothing.
        let Some(m) = m else {
            return Err(Error::full(
                status_code(status),
                format!("HTTP {status}"),
                "",
                request_id,
            ));
        };
        let code = m
            .get("code")
            .and_then(Value::as_str)
            .filter(|c| Code::known(c))
            .unwrap_or("unknown");
        let message = m
            .get("message")
            .and_then(Value::as_str)
            .map(String::from)
            .unwrap_or_else(|| format!("HTTP {status}"));
        return Err(Error::full(
            code,
            message,
            get("tupl-error-reason"),
            request_id,
        ));
    }
    if !is_json {
        return Err(Error::full(
            "unknown",
            format!(
                "the server sent HTTP {status} with Content-Type {}",
                get("content-type")
            ),
            "",
            request_id,
        ));
    }
    m.ok_or_else(|| {
        Error::full(
            "internal",
            "the server's reply isn't a JSON object",
            "",
            request_id,
        )
    })
}

/// The deny-unless-explicit rule: only RESULT_HAS_PERMISSION allows.
pub(crate) fn allowed(m: &Map<String, Value>) -> bool {
    m.get("result").and_then(Value::as_str) == Some("RESULT_HAS_PERMISSION")
}

/// A check's answer: allowed only as allowed() says, conditional only for
/// RESULT_CONDITIONAL, with the parameters missingContext names (none when
/// it is absent), and denied for anything else.
pub(crate) fn decision(m: &Map<String, Value>) -> Decision {
    if allowed(m) {
        Decision::Allowed
    } else if m.get("result").and_then(Value::as_str) == Some("RESULT_CONDITIONAL") {
        Decision::Conditional {
            missing: list(m, "missingContext")
                .iter()
                .filter_map(Value::as_str)
                .map(String::from)
                .collect(),
        }
    } else {
        Decision::Denied
    }
}

pub(crate) fn consistency(c: &Consistency) -> Value {
    match c {
        Consistency::AtLeast(t) => json!({"atLeastAsFresh": t}),
        Consistency::Exact(t) => json!({"atExactSnapshot": t}),
        Consistency::Full => json!({"fullyConsistent": true}),
        Consistency::Latest => json!({"minimizeLatency": true}),
    }
}

fn object_out(o: &ObjectRef) -> Value {
    json!({"type": o.typ, "id": o.id})
}

fn subject_out(s: &Subject) -> Value {
    if s.relation.is_empty() {
        json!({"type": s.typ, "id": s.id})
    } else {
        json!({"type": s.typ, "id": s.id, "relation": s.relation})
    }
}

/// A relationship on the wire, with a caveat only when it has one, its
/// context only when one is stored, and expiresAt only when it expires. An
/// expiration the server can't keep exactly is refused here.
fn relationship_out(r: &Relationship) -> Result<Value> {
    let mut v = json!({"resource": object_out(&r.resource), "relation": r.relation, "subject": subject_out(&r.subject)});
    if let Some(c) = &r.caveat {
        let mut caveat = json!({"name": c.name});
        if !c.context.is_empty() {
            caveat["context"] = Value::Object(c.context.clone());
        }
        v["caveat"] = caveat;
    }
    if let Some(t) = r.expires_at {
        rfc3339::micros(t)
            .map_err(|why| Error::full("invalid_argument", format!("{r}: {why}"), "invalid", ""))?;
        v["expiresAt"] = json!(rfc3339::format(t));
    }
    Ok(v)
}

fn filter_out(f: &Filter) -> Value {
    let mut out = Map::new();
    for (k, v) in [
        ("resourceType", &f.resource_type),
        ("resourceId", &f.resource_id),
        ("relation", &f.relation),
    ] {
        if !v.is_empty() {
            out.insert(k.into(), json!(v));
        }
    }
    if let Some(s) = &f.subject {
        let mut sub = Map::new();
        sub.insert("type".into(), json!(s.typ));
        if !s.id.is_empty() {
            sub.insert("id".into(), json!(s.id));
        }
        // An empty relation is meaningful: plain subjects only.
        if let Some(r) = &s.relation {
            sub.insert("relation".into(), json!(r));
        }
        if s.non_wildcard {
            sub.insert("nonWildcard".into(), json!(true));
        }
        out.insert("subject".into(), Value::Object(sub));
    }
    Value::Object(out)
}

fn str_of(v: &Value, k: &str) -> String {
    v.get(k).and_then(Value::as_str).unwrap_or("").into()
}

fn object_in(v: &Value) -> ObjectRef {
    ObjectRef {
        typ: str_of(v, "type"),
        id: str_of(v, "id"),
    }
}

fn subject_in(v: &Value) -> Subject {
    Subject {
        typ: str_of(v, "type"),
        id: str_of(v, "id"),
        relation: str_of(v, "relation"),
    }
}

/// A relationship's caveat from a reply: a name, and a context that is an
/// object, or missing or null for none. Anything else is an error, never a
/// relationship that silently holds without its condition.
fn caveat_in(c: &Value) -> Result<Caveat> {
    let bad = || {
        Error::new(
            "internal",
            format!("the server sent caveat {c}, not a name with an optional object context"),
        )
    };
    let name = c
        .get("name")
        .and_then(Value::as_str)
        .filter(|n| !n.is_empty())
        .ok_or_else(bad)?;
    let context = match c.get("context") {
        Some(Value::Object(m)) => m.clone(),
        Some(Value::Null) | None => Context::new(),
        Some(_) => return Err(bad()),
    };
    Ok(Caveat {
        name: name.into(),
        context,
    })
}

/// A relationship from a reply. A missing or null caveat or expiresAt is
/// none. A caveat that doesn't read, or an expiresAt that isn't an RFC 3339
/// time the server could have kept, is an error, never a relationship that
/// silently holds without its condition or doesn't expire.
fn relationship_in(v: &Value) -> Result<Relationship> {
    let caveat = v
        .get("caveat")
        .filter(|c| !c.is_null())
        .map(caveat_in)
        .transpose()?;
    let expires_at = match v.get("expiresAt") {
        None | Some(Value::Null) => None,
        Some(x) => Some(x.as_str().and_then(rfc3339::parse).ok_or_else(|| {
            Error::new(
                "internal",
                format!(
                    "the server sent expiresAt {x}, not an RFC 3339 time after 1970 to the microsecond"
                ),
            )
        })?),
    };
    Ok(Relationship {
        caveat,
        resource: object_in(&v["resource"]),
        relation: str_of(v, "relation"),
        subject: subject_in(&v["subject"]),
        expires_at,
    })
}

fn filter_in(v: &Value) -> Filter {
    let subject = v
        .get("subject")
        .filter(|s| s.is_object())
        .map(|s| SubjectFilter {
            typ: str_of(s, "type"),
            id: str_of(s, "id"),
            relation: s.get("relation").and_then(Value::as_str).map(String::from),
            non_wildcard: s
                .get("nonWildcard")
                .and_then(Value::as_bool)
                .unwrap_or(false),
        });
    Filter {
        resource_type: str_of(v, "resourceType"),
        resource_id: str_of(v, "resourceId"),
        relation: str_of(v, "relation"),
        subject,
    }
}

fn list<'a>(m: &'a Map<String, Value>, k: &str) -> &'a [Value] {
    m.get(k)
        .and_then(Value::as_array)
        .map(Vec::as_slice)
        .unwrap_or(&[])
}

fn explanation_in(v: &Value) -> Explanation {
    Explanation {
        kind: str_of(v, "kind"),
        allowed: v.get("allowed").and_then(Value::as_bool).unwrap_or(false),
        object: v.get("object").filter(|o| o.is_object()).map(object_in),
        relation: str_of(v, "relation"),
        expr: str_of(v, "expr"),
        relationship: str_of(v, "relationship"),
        note: str_of(v, "note"),
        children: v
            .get("children")
            .and_then(Value::as_array)
            .map(|c| c.iter().map(explanation_in).collect())
            .unwrap_or_default(),
        more: v.get("more").and_then(Value::as_i64).unwrap_or(0),
        conditional: v
            .get("conditional")
            .and_then(Value::as_bool)
            .unwrap_or(false),
    }
}

fn tree_in(v: &Value) -> Tree {
    Tree {
        kind: str_of(v, "kind"),
        object: v.get("object").filter(|o| o.is_object()).map(object_in),
        relation: str_of(v, "relation"),
        expr: str_of(v, "expr"),
        subjects: v
            .get("subjects")
            .and_then(Value::as_array)
            .map(|s| s.iter().map(subject_in).collect())
            .unwrap_or_default(),
        children: v
            .get("children")
            .and_then(Value::as_array)
            .map(|c| c.iter().map(tree_in).collect())
            .unwrap_or_default(),
    }
}

// The requests, and how their replies read.

pub(crate) fn check(c: &Consistency, r: &CheckRequest, explain: bool) -> Value {
    with_optional(
        json!({
            "consistency": consistency(c), "resource": object_out(&r.resource), "permission": r.permission,
            "subject": subject_out(&r.subject), "explain": explain,
        }),
        r,
    )
}

// with_optional adds what a check may carry. Its other decision: true and
// false are both decisions, so the field is there only when it was set. Its
// caveat context, only when it has a parameter.
fn with_optional(mut v: Value, r: &CheckRequest) -> Value {
    if let Some(allowed) = r.legacy_allowed {
        v["legacyAllowed"] = json!(allowed);
    }
    if !r.context.is_empty() {
        v["context"] = Value::Object(r.context.clone());
    }
    v
}

pub(crate) fn explanation(m: &Map<String, Value>) -> Option<Explanation> {
    m.get("explanation")
        .filter(|e| e.is_object())
        .map(explanation_in)
}

pub(crate) fn check_all(c: &Consistency, rs: &[CheckRequest]) -> Value {
    let items: Vec<Value> =
        rs.iter().map(|r| with_optional(json!({"resource": object_out(&r.resource), "permission": r.permission, "subject": subject_out(&r.subject)}), r)).collect();
    json!({"consistency": consistency(c), "items": items})
}

pub(crate) fn check_all_reply(m: &Map<String, Value>, n: usize) -> Result<Vec<bool>> {
    let results = list(m, "results");
    if results.len() != n {
        return Err(Error::new(
            "internal",
            format!("the server answered {} of {n} checks", results.len()),
        ));
    }
    results
        .iter()
        .enumerate()
        .map(|(i, r)| match r.get("error").filter(|e| e.is_object()) {
            Some(e) => {
                let code = e
                    .get("code")
                    .and_then(Value::as_str)
                    .filter(|c| !c.is_empty())
                    .unwrap_or("unknown");
                Err(Error::full(
                    code,
                    format!("check {i}: {}", str_of(e, "message")),
                    &str_of(e, "reason"),
                    "",
                ))
            }
            None => Ok(r.as_object().is_some_and(allowed)),
        })
        .collect()
}

/// The body of a write, or invalid_argument for an expiration the server
/// can't keep, before anything is sent.
pub(crate) fn write(ops: &[WriteOp]) -> Result<Value> {
    let (mut updates, mut pre, mut post) = (vec![], vec![], vec![]);
    for o in ops {
        match o {
            WriteOp::Touch(rs) | WriteOp::Create(rs) | WriteOp::Delete(rs) => {
                let op = match o {
                    WriteOp::Create(_) => "OP_CREATE",
                    WriteOp::Delete(_) => "OP_DELETE",
                    _ => "OP_TOUCH",
                };
                for r in rs {
                    updates.push(json!({"op": op, "relationship": relationship_out(r)?}));
                }
            }
            WriteOp::Require(f) => pre.push(json!({"filter": filter_out(f), "must": "MUST_MATCH"})),
            WriteOp::Forbid(f) => {
                pre.push(json!({"filter": filter_out(f), "must": "MUST_NOT_MATCH"}))
            }
            WriteOp::Ensure(f) => post.push(json!({"filter": filter_out(f), "must": "MUST_MATCH"})),
            WriteOp::EnsureNone(f) => {
                post.push(json!({"filter": filter_out(f), "must": "MUST_NOT_MATCH"}))
            }
        }
    }
    Ok(json!({"updates": updates, "preconditions": pre, "postconditions": post}))
}

pub(crate) fn token(m: &Map<String, Value>, k: &str) -> Token {
    m.get(k).and_then(Value::as_str).unwrap_or("").into()
}

/// A paged read: its path, its body without the paging fields, and how a
/// page's items read. A page with an item that doesn't read is an error.
pub(crate) struct Paged<T> {
    pub path: &'static str,
    pub body: Map<String, Value>,
    pub items: fn(&Map<String, Value>, &str) -> Result<Vec<T>>,
    /// Passed to items: the subject type of a subject lookup.
    pub arg: String,
}

impl<T> Paged<T> {
    pub fn page(&self, s: &Settings, cursor: &str) -> Value {
        let mut b = self.body.clone();
        b.insert("consistency".into(), consistency(&s.consistency));
        b.insert("limit".into(), json!(s.page_size));
        b.insert("cursor".into(), json!(cursor));
        Value::Object(b)
    }
}

pub(crate) fn next_cursor(m: &Map<String, Value>) -> String {
    str_of(&Value::Object(m.clone()), "nextCursor")
}

/// What follows a page sent with cursor `sent`: the next cursor, None at
/// the end, or an error for a server that answered with the cursor it was
/// sent, which would page forever. Ours always moves it: it encodes the
/// last key.
pub(crate) fn advance(sent: &str, m: &Map<String, Value>) -> Result<Option<String>> {
    let next = next_cursor(m);
    if next.is_empty() {
        Ok(None)
    } else if next == sent {
        Err(Error::new(
            "internal",
            "the server answered with the cursor it was sent, so the read would never end",
        ))
    } else {
        Ok(Some(next))
    }
}

pub(crate) fn read(f: &Filter) -> Paged<Relationship> {
    let mut body = Map::new();
    body.insert("filter".into(), filter_out(f));
    Paged {
        path: "RelationshipsService/ReadRelationships",
        body,
        items: |m, _| {
            list(m, "relationships")
                .iter()
                .map(relationship_in)
                .collect()
        },
        arg: String::new(),
    }
}

pub(crate) fn lookup(r: &LookupRequest) -> Paged<String> {
    let mut body = Map::new();
    body.insert("resourceType".into(), json!(r.resource_type));
    body.insert("permission".into(), json!(r.permission));
    body.insert("subject".into(), subject_out(&r.subject));
    if !r.context.is_empty() {
        body.insert("context".into(), Value::Object(r.context.clone()));
    }
    Paged {
        path: "PermissionsService/LookupResources",
        body,
        items: |m, _| {
            Ok(list(m, "resourceIds")
                .iter()
                .filter_map(Value::as_str)
                .map(String::from)
                .collect())
        },
        arg: String::new(),
    }
}

pub(crate) fn lookup_subjects(r: &SubjectsRequest) -> Paged<Subject> {
    let mut body = Map::new();
    body.insert("resource".into(), object_out(&r.resource));
    body.insert("permission".into(), json!(r.permission));
    body.insert("subjectType".into(), json!(r.subject_type));
    if !r.context.is_empty() {
        body.insert("context".into(), Value::Object(r.context.clone()));
    }
    Paged {
        path: "PermissionsService/LookupSubjects",
        body,
        items: |m, typ| {
            let mut out: Vec<Subject> = list(m, "subjectIds")
                .iter()
                .filter_map(Value::as_str)
                .map(|id| obj(typ, id))
                .collect();
            if next_cursor(m).is_empty()
                && m.get("everyoneElse")
                    .and_then(Value::as_bool)
                    .unwrap_or(false)
            {
                out.push(everyone(typ));
            }
            Ok(out)
        },
        arg: r.subject_type.clone(),
    }
}

pub(crate) fn expand(c: &Consistency, typ: &str, id: &str, relation: &str) -> Value {
    json!({"consistency": consistency(c), "resource": {"type": typ, "id": id}, "relation": relation})
}

pub(crate) fn tree(m: &Map<String, Value>) -> Tree {
    tree_in(m.get("tree").unwrap_or(&Value::Null))
}

pub(crate) fn read_schema(c: &Consistency) -> Value {
    json!({"consistency": consistency(c)})
}

pub(crate) fn schema_reply(m: &Map<String, Value>) -> (String, Token) {
    (token(m, "schema"), token(m, "readAt"))
}

pub(crate) fn write_schema(schema: &str, o: SchemaOptions) -> Value {
    json!({"schema": schema, "force": o.force, "dryRun": o.dry_run})
}

pub(crate) fn schema_result(m: &Map<String, Value>) -> Result<SchemaResult> {
    Ok(SchemaResult {
        token: token(m, "writtenAt"),
        warnings: list(m, "warnings")
            .iter()
            .filter_map(Value::as_str)
            .map(String::from)
            .collect(),
        orphans: list(m, "orphans")
            .iter()
            .map(|g| {
                Ok(Orphans {
                    reason: str_of(g, "reason"),
                    filter: filter_in(&g["filter"]),
                    count: g.get("count").and_then(Value::as_i64).unwrap_or(0),
                    sample: g
                        .get("sample")
                        .and_then(Value::as_array)
                        .map(|s| s.iter().map(relationship_in).collect())
                        .transpose()?
                        .unwrap_or_default(),
                })
            })
            .collect::<Result<_>>()?,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The key is marked sensitive, so a printed request shows it as such:
    /// the HTTP stack, and anyone logging headers, never sees its value.
    #[test]
    fn the_key_header_is_sensitive() {
        let s = Settings::new("http://x", Some("tupl_THISKEYMUSTNEVERBEPRINTED"))
            .unwrap_or_else(|e| panic!("{e}"));
        let h = s.headers(Duration::from_secs(1));
        assert!(
            h.get("authorization")
                .is_some_and(HeaderValue::is_sensitive)
        );
        let printed = format!("{h:?} {h:#?}");
        assert!(!printed.contains("THISKEY"), "{printed}");
    }
}
