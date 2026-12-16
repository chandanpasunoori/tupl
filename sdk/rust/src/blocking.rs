//! The blocking client, with the `blocking` feature: [`crate::Client`]'s
//! methods, without async.
//!
//! Use it from a plain thread, or from async code through
//! `tokio::task::spawn_blocking`. On an async runtime's worker thread, in an
//! async fn or a `block_on`, reqwest's blocking client panics; use
//! [`crate::Client`] there.

use std::collections::VecDeque;
use std::fmt;
use std::time::{Duration, Instant};

use serde_json::{Map, Value};

use crate::types::*;
use crate::wire::{self, ATTEMPTS, Kind, Paged, Settings};

/// A blocking connection to a tupl server. See [`crate::Client`].
#[derive(Clone)]
pub struct Client {
    s: Settings,
    http: reqwest::blocking::Client,
}

// By hand: the key must never print.
impl fmt::Debug for Client {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("blocking::Client")
            .field("url", &self.s.url)
            .finish_non_exhaustive()
    }
}

/// Builds a blocking [`Client`].
pub struct Builder {
    url: String,
    key: Option<String>,
    timeout: Duration,
    page_size: u32,
    backoff: Duration,
    http: Option<reqwest::blocking::Client>,
}

impl fmt::Debug for Builder {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("blocking::Builder")
            .field("url", &self.url)
            .finish_non_exhaustive()
    }
}

impl Builder {
    pub fn key(mut self, key: &str) -> Builder {
        self.key = Some(key.into());
        self
    }

    pub fn timeout(mut self, d: Duration) -> Builder {
        self.timeout = d;
        self
    }

    pub fn page_size(mut self, n: u32) -> Builder {
        self.page_size = n;
        self
    }

    pub fn retry_backoff(mut self, d: Duration) -> Builder {
        self.backoff = d;
        self
    }

    pub fn http_client(mut self, http: reqwest::blocking::Client) -> Builder {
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
            None => reqwest::blocking::Client::builder()
                .build()
                .map_err(|e| Error::new("internal", e.to_string()))?,
        };
        Ok(Client { s, http })
    }
}

impl Client {
    pub fn new(url: &str, key: Option<&str>) -> Result<Client> {
        let b = Client::builder(url);
        match key {
            Some(k) => b.key(k).build(),
            None => b.build(),
        }
    }

    pub fn builder(url: &str) -> Builder {
        Builder {
            url: url.into(),
            key: None,
            timeout: Duration::from_secs(10),
            page_size: 0,
            backoff: Duration::from_millis(100),
            http: None,
        }
    }

    pub fn using(&self, c: Consistency) -> Client {
        let mut v = self.clone();
        v.s.consistency = c;
        v
    }

    pub fn with_deadline(&self, deadline: Instant) -> Client {
        let mut v = self.clone();
        v.s.deadline = Some(deadline);
        v
    }

    fn call(&self, kind: Kind, path: &str, body: &Value) -> Result<Map<String, Value>> {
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
            let (err, sent) = match self.exchange(path, &text, left) {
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
            std::thread::sleep(wait);
            attempt += 1;
        }
    }

    fn exchange(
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
            .map_err(|e| wire::transport_error(&e))?;
        let status = resp.status().as_u16();
        let headers = resp.headers().clone();
        let body = resp.bytes().map_err(|e| wire::transport_error(&e))?;
        wire::reply(status, &headers, &body).map_err(|e| (e, true))
    }

    pub fn check(&self, req: &CheckRequest) -> Result<bool> {
        let m = self.call(
            Kind::Read,
            "PermissionsService/Check",
            &wire::check(&self.s.consistency, req, false),
        )?;
        Ok(wire::allowed(&m))
    }

    pub fn decide(&self, req: &CheckRequest) -> Result<Decision> {
        let m = self.call(
            Kind::Read,
            "PermissionsService/Check",
            &wire::check(&self.s.consistency, req, false),
        )?;
        Ok(wire::decision(&m))
    }

    pub fn explain(&self, req: &CheckRequest) -> Result<(bool, Option<Explanation>)> {
        let m = self.call(
            Kind::Read,
            "PermissionsService/Check",
            &wire::check(&self.s.consistency, req, true),
        )?;
        Ok((wire::allowed(&m), wire::explanation(&m)))
    }

    pub fn check_all(&self, reqs: &[CheckRequest]) -> Result<Vec<bool>> {
        let m = self.call(
            Kind::Read,
            "PermissionsService/BulkCheck",
            &wire::check_all(&self.s.consistency, reqs),
        )?;
        wire::check_all_reply(&m, reqs.len())
    }

    pub fn grant(&self, rels: &[Relationship]) -> Result<Token> {
        self.write(&[touch(rels)])
    }

    pub fn revoke(&self, rels: &[Relationship]) -> Result<Token> {
        self.write(&[delete(rels)])
    }

    pub fn write(&self, ops: &[WriteOp]) -> Result<Token> {
        let m = self.call(
            Kind::Write,
            "RelationshipsService/WriteRelationships",
            &wire::write(ops)?,
        )?;
        Ok(wire::token(&m, "writtenAt"))
    }

    pub fn read(&self, f: &Filter) -> Pages<'_, Relationship> {
        Pages::new(self, wire::read(f))
    }

    pub fn lookup(&self, req: &LookupRequest) -> Pages<'_, String> {
        Pages::new(self, wire::lookup(req))
    }

    pub fn lookup_subjects(&self, req: &SubjectsRequest) -> Pages<'_, Subject> {
        Pages::new(self, wire::lookup_subjects(req))
    }

    pub fn expand(&self, typ: &str, id: &str, relation: &str) -> Result<Tree> {
        let m = self.call(
            Kind::Read,
            "PermissionsService/Expand",
            &wire::expand(&self.s.consistency, typ, id, relation),
        )?;
        Ok(wire::tree(&m))
    }

    pub fn read_schema(&self) -> Result<(String, Token)> {
        let m = self.call(
            Kind::Read,
            "SchemaService/ReadSchema",
            &wire::read_schema(&self.s.consistency),
        )?;
        Ok(wire::schema_reply(&m))
    }

    pub fn write_schema(&self, schema: &str, opts: SchemaOptions) -> Result<SchemaResult> {
        let m = self.call(
            Kind::Write,
            "SchemaService/WriteSchema",
            &wire::write_schema(schema, opts),
        )?;
        wire::schema_result(&m)
    }
}

/// The results of a paged read, fetched a page at a time.
pub struct Pages<'a, T> {
    c: &'a Client,
    p: Paged<T>,
    cursor: String,
    buf: VecDeque<T>,
    done: bool,
    // An error to give once the page's items are out.
    err: Option<Error>,
}

impl<'a, T> Pages<'a, T> {
    fn new(c: &'a Client, p: Paged<T>) -> Pages<'a, T> {
        Pages {
            c,
            p,
            cursor: String::new(),
            buf: VecDeque::new(),
            done: false,
            err: None,
        }
    }
}

impl<T> Iterator for Pages<'_, T> {
    type Item = Result<T>;

    fn next(&mut self) -> Option<Result<T>> {
        loop {
            if let Some(x) = self.buf.pop_front() {
                return Some(Ok(x));
            }
            if let Some(e) = self.err.take() {
                return Some(Err(e));
            }
            if self.done {
                return None;
            }
            let page = self
                .c
                .call(
                    Kind::Read,
                    self.p.path,
                    &self.p.page(&self.c.s, &self.cursor),
                )
                .and_then(|m| Ok(((self.p.items)(&m, &self.p.arg)?, m)));
            match page {
                Ok((items, m)) => {
                    self.buf.extend(items);
                    match wire::advance(&self.cursor, &m) {
                        Ok(Some(next)) => self.cursor = next,
                        Ok(None) => self.done = true,
                        Err(e) => {
                            self.done = true;
                            self.err = Some(e);
                        }
                    }
                }
                Err(e) => {
                    self.done = true;
                    return Some(Err(e));
                }
            }
        }
    }
}
