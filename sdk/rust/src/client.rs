//! The async client.

use std::collections::VecDeque;
use std::fmt;
use std::time::{Duration, Instant};

use futures_core::Stream;
use serde_json::{Map, Value};

use crate::types::*;
use crate::wire::{self, ATTEMPTS, Kind, Paged, Settings};

/// A connection to a tupl server.
///
/// ```no_run
/// # async fn run() -> tupl::Result<()> {
/// use tupl::{Client, Consistency, user};
/// let z = Client::new("http://localhost:8080", std::env::var("TUPL_KEY").ok().as_deref())?;
/// let tok = z.grant(&[user("alice").as_("editor").on("document", "readme")]).await?;
/// let ok = z.using(Consistency::at_least(&tok)).check(&user("alice").can("edit").on("document", "readme")).await?;
/// # Ok(()) }
/// ```
///
/// A check is allowed only when the server answers RESULT_HAS_PERMISSION;
/// any other answer, an unknown one included, is a denial. Every request has
/// a timeout (10s by default; for a stream, each page), which bounds the
/// whole exchange. Reads are retried on unavailable and aborted; writes only
/// when nothing was written. Cloning is cheap and shares the connections.
#[derive(Clone)]
pub struct Client {
    pub(crate) s: Settings,
    http: reqwest::Client,
}

// By hand: the key must never print.
impl fmt::Debug for Client {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Client")
            .field("url", &self.s.url)
            .finish_non_exhaustive()
    }
}

/// Builds a [`Client`].
pub struct Builder {
    url: String,
    key: Option<String>,
    timeout: Duration,
    page_size: u32,
    backoff: Duration,
    http: Option<reqwest::Client>,
}

impl fmt::Debug for Builder {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Builder")
            .field("url", &self.url)
            .finish_non_exhaustive()
    }
}

impl Builder {
    /// The API key.
    pub fn key(mut self, key: &str) -> Builder {
        self.key = Some(key.into());
        self
    }

    /// The timeout of each request. Default 10s.
    pub fn timeout(mut self, d: Duration) -> Builder {
        self.timeout = d;
        self
    }

    /// How many results each page of read and the lookups asks for. Default: the server's maximum.
    pub fn page_size(mut self, n: u32) -> Builder {
        self.page_size = n;
        self
    }

    /// The first retry's maximum wait; later ones double it, up to 2s. Default 100ms.
    pub fn retry_backoff(mut self, d: Duration) -> Builder {
        self.backoff = d;
        self
    }

    /// The HTTP client requests go through.
    pub fn http_client(mut self, http: reqwest::Client) -> Builder {
        self.http = Some(http);
        self
    }

    pub fn build(self) -> Result<Client> {
        let mut s = Settings::new(&self.url, self.key.as_deref())?;
        wire::check_durations(self.timeout, self.backoff)?;
        s.timeout = self.timeout;
        s.page_size = self.page_size;
        s.backoff = self.backoff;
        let http = match self.http {
            Some(h) => h,
            None => reqwest::Client::builder()
                .build()
                .map_err(|e| Error::new("internal", e.to_string()))?,
        };
        Ok(Client { s, http })
    }
}

/// Builds a client of the server at `url`.
pub(crate) fn builder(url: &str) -> Builder {
    Builder {
        url: url.into(),
        key: None,
        timeout: Duration::from_secs(10),
        page_size: 0,
        backoff: Duration::from_millis(100),
        http: None,
    }
}

impl Client {
    /// A client of the server at `url`, with `key`.
    pub fn new(url: &str, key: Option<&str>) -> Result<Client> {
        let b = builder(url);
        match key {
            Some(k) => b.key(k).build(),
            None => b.build(),
        }
    }

    /// Builds a client with options.
    pub fn builder(url: &str) -> Builder {
        builder(url)
    }

    /// A view of the client whose reads have consistency `c`.
    pub fn using(&self, c: Consistency) -> Client {
        let mut v = self.clone();
        v.s.consistency = c;
        v
    }

    /// A view of the client whose calls end by `deadline`, or sooner at the timeout.
    pub fn with_deadline(&self, deadline: Instant) -> Client {
        let mut v = self.clone();
        v.s.deadline = Some(deadline);
        v
    }

    async fn call(&self, kind: Kind, path: &str, body: &Value) -> Result<Map<String, Value>> {
        let deadline = self.s.deadline();
        let text = body.to_string();
        let mut attempt = 1;
        loop {
            let left = deadline.saturating_duration_since(Instant::now());
            if left.is_zero() {
                return Err(Error::new(
                    "deadline_exceeded",
                    "the call's deadline passed",
                ));
            }
            let (err, sent) = match self.exchange(path, &text, left).await {
                Ok(m) => return Ok(m),
                Err(x) => x,
            };
            if attempt == ATTEMPTS || !wire::retryable(kind, &err, sent) {
                return Err(err);
            }
            let wait = self.s.wait(attempt);
            if Instant::now() + wait >= deadline {
                return Err(err);
            }
            tokio::time::sleep(wait).await;
            attempt += 1;
        }
    }

    // reqwest's per-request timeout covers the body too, so a reply that
    // drips in still ends at the deadline.
    async fn exchange(
        &self,
        path: &str,
        text: &str,
        left: Duration,
    ) -> Result<Map<String, Value>, (Error, bool)> {
        let resp = self
            .http
            .post(self.s.url(path))
            .headers(self.s.headers(left))
            .body(text.to_owned())
            .timeout(left)
            .send()
            .await
            .map_err(|e| wire::transport_error(&e))?;
        let status = resp.status().as_u16();
        let headers = resp.headers().clone();
        let body = resp.bytes().await.map_err(|e| wire::transport_error(&e))?;
        wire::reply(status, &headers, &body).map_err(|e| (e, true))
    }

    fn pages<T: 'static>(&self, p: Paged<T>) -> impl Stream<Item = Result<T>> + '_ {
        struct State<T> {
            p: Paged<T>,
            cursor: String,
            buf: VecDeque<T>,
            done: bool,
            // An error to give once the page's items are out.
            err: Option<Error>,
        }
        let start = State {
            p,
            cursor: String::new(),
            buf: VecDeque::new(),
            done: false,
            err: None,
        };
        futures_util::stream::try_unfold(start, move |mut st| async move {
            loop {
                if let Some(x) = st.buf.pop_front() {
                    return Ok(Some((x, st)));
                }
                if let Some(e) = st.err.take() {
                    return Err(e);
                }
                if st.done {
                    return Ok(None);
                }
                let m = self
                    .call(Kind::Read, st.p.path, &st.p.page(&self.s, &st.cursor))
                    .await?;
                st.buf.extend((st.p.items)(&m, &st.p.arg)?);
                match wire::advance(&st.cursor, &m) {
                    Ok(Some(next)) => st.cursor = next,
                    Ok(None) => st.done = true,
                    Err(e) => {
                        st.done = true;
                        st.err = Some(e);
                    }
                }
            }
        })
    }

    /// Whether the request is allowed. A conditional answer, one that rests
    /// on caveat context the request doesn't give, is false: [`Client::decide`]
    /// tells it from a denial.
    pub async fn check(&self, req: &CheckRequest) -> Result<bool> {
        let m = self
            .call(
                Kind::Read,
                "PermissionsService/Check",
                &wire::check(&self.s.consistency, req, false),
            )
            .await?;
        Ok(wire::allowed(&m))
    }

    /// The request's answer: allowed, denied, or conditional with the caveat
    /// parameters its context lacks.
    pub async fn decide(&self, req: &CheckRequest) -> Result<Decision> {
        let m = self
            .call(
                Kind::Read,
                "PermissionsService/Check",
                &wire::check(&self.s.consistency, req, false),
            )
            .await?;
        Ok(wire::decision(&m))
    }

    /// Whether the request is allowed, and why.
    pub async fn explain(&self, req: &CheckRequest) -> Result<(bool, Option<Explanation>)> {
        let m = self
            .call(
                Kind::Read,
                "PermissionsService/Check",
                &wire::check(&self.s.consistency, req, true),
            )
            .await?;
        Ok((wire::allowed(&m), wire::explanation(&m)))
    }

    /// Answers several requests at one revision. Fails if any fails.
    pub async fn check_all(&self, reqs: &[CheckRequest]) -> Result<Vec<bool>> {
        let m = self
            .call(
                Kind::Read,
                "PermissionsService/BulkCheck",
                &wire::check_all(&self.s.consistency, reqs),
            )
            .await?;
        wire::check_all_reply(&m, reqs.len())
    }

    /// Writes relationships, leaving existing ones in place. Returns the write's token.
    pub async fn grant(&self, rels: &[Relationship]) -> Result<Token> {
        self.write(&[touch(rels)]).await
    }

    /// Deletes relationships; missing ones are ignored. Returns the write's token.
    pub async fn revoke(&self, rels: &[Relationship]) -> Result<Token> {
        self.write(&[delete(rels)]).await
    }

    /// Applies updates and conditions atomically. Returns the write's token.
    pub async fn write(&self, ops: &[WriteOp]) -> Result<Token> {
        let m = self
            .call(
                Kind::Write,
                "RelationshipsService/WriteRelationships",
                &wire::write(ops)?,
            )
            .await?;
        Ok(wire::token(&m, "writtenAt"))
    }

    /// The relationships that match `f`, in key order.
    pub fn read(&self, f: &Filter) -> impl Stream<Item = Result<Relationship>> + '_ {
        self.pages(wire::read(f))
    }

    /// The ids of the resources the request's subject has the permission on, in id order.
    pub fn lookup(&self, req: &LookupRequest) -> impl Stream<Item = Result<String>> + '_ {
        self.pages(wire::lookup(req))
    }

    /// The subjects of the request's type with the permission on its
    /// resource, in id order. A last subject with id `*` means every other
    /// subject of the type has it too.
    pub fn lookup_subjects(
        &self,
        req: &SubjectsRequest,
    ) -> impl Stream<Item = Result<Subject>> + '_ {
        self.pages(wire::lookup_subjects(req))
    }

    /// The tree of a relation or permission on an object.
    pub async fn expand(&self, typ: &str, id: &str, relation: &str) -> Result<Tree> {
        let m = self
            .call(
                Kind::Read,
                "PermissionsService/Expand",
                &wire::expand(&self.s.consistency, typ, id, relation),
            )
            .await?;
        Ok(wire::tree(&m))
    }

    /// The schema's text, and the token it was read at.
    pub async fn read_schema(&self) -> Result<(String, Token)> {
        let m = self
            .call(
                Kind::Read,
                "SchemaService/ReadSchema",
                &wire::read_schema(&self.s.consistency),
            )
            .await?;
        Ok(wire::schema_reply(&m))
    }

    /// Stores a new schema. It fails if the change orphans stored relationships, unless forced.
    pub async fn write_schema(&self, schema: &str, opts: SchemaOptions) -> Result<SchemaResult> {
        let m = self
            .call(
                Kind::Write,
                "SchemaService/WriteSchema",
                &wire::write_schema(schema, opts),
            )
            .await?;
        wire::schema_result(&m)
    }
}
