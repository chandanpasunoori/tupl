//! What the tests share: the conformance test server, fake and raw servers,
//! and one API over both clients, so each test checks the async client and
//! the blocking one.
#![allow(dead_code, clippy::unwrap_used, clippy::expect_used)]

use std::io::{BufRead, BufReader, Read, Write};
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use serde_json::Value;
use tupl::*;

pub fn root() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../..")
        .canonicalize()
        .unwrap()
}

/// The conformance test server: $TUPL_TESTSERVER as make sets it, or else
/// built here with go, so the tests never skip.
pub fn helper() -> PathBuf {
    static HELPER: OnceLock<PathBuf> = OnceLock::new();
    HELPER
        .get_or_init(|| {
            if let Ok(p) = std::env::var("TUPL_TESTSERVER")
                && !p.is_empty()
            {
                return PathBuf::from(p);
            }
            let dir = std::env::temp_dir().join(format!("tupl-rust-test-{}", std::process::id()));
            for (out, pkg) in [
                ("tupl", "./cmd/tupl"),
                ("tupl-testserver", "./sdk/conformance/testserver"),
            ] {
                let ok = Command::new("go")
                    .args(["build", "-o"])
                    .arg(dir.join(out))
                    .arg(pkg)
                    .current_dir(root())
                    .status()
                    .unwrap()
                    .success();
                assert!(ok, "go build {pkg} failed");
            }
            dir.join("tupl-testserver")
        })
        .clone()
}

/// A running test server. stop() checks it stopped cleanly.
pub struct Server {
    pub url: String,
    /// The admin listener, which serves /metrics.
    pub admin: String,
    pub keys: std::collections::HashMap<String, String>,
    child: Option<Child>,
}

pub fn start(flags: &[(String, i64)]) -> Server {
    let mut args = vec!["--".to_string()];
    let mut flags = flags.to_vec();
    flags.sort();
    args.extend(flags.iter().map(|(k, v)| format!("--{k}={v}")));
    let mut child = Command::new(helper())
        .args(&args)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::inherit())
        .spawn()
        .unwrap();
    let mut line = String::new();
    BufReader::new(child.stdout.take().unwrap())
        .read_line(&mut line)
        .unwrap();
    let v: Value = serde_json::from_str(&line)
        .unwrap_or_else(|e| panic!("the test server printed {line:?}: {e}"));
    let mut keys: std::collections::HashMap<String, String> =
        serde_json::from_value(v["keys"].clone()).unwrap();
    keys.insert("none".into(), String::new());
    Server {
        url: v["url"].as_str().unwrap().into(),
        admin: v["admin"].as_str().unwrap().into(),
        keys,
        child: Some(child),
    }
}

impl Server {
    /// Closes the helper's stdin, its signal to stop, and checks it exits 0.
    pub fn stop(mut self) {
        let mut child = self.child.take().unwrap();
        drop(child.stdin.take());
        let deadline = Instant::now() + Duration::from_secs(10);
        loop {
            if let Some(status) = child.try_wait().unwrap() {
                assert!(status.success(), "the test server exited with {status}");
                return;
            }
            assert!(
                Instant::now() < deadline,
                "the test server didn't stop when its stdin closed"
            );
            std::thread::sleep(Duration::from_millis(20));
        }
    }
}

// When a test fails with a server up. Closing stdin is the helper's signal
// to stop its server; a kill is the last resort, after 5s. (Even then the
// server stops: it watches a pipe the helper holds.)
impl Drop for Server {
    fn drop(&mut self) {
        let Some(mut c) = self.child.take() else {
            return;
        };
        drop(c.stdin.take());
        let deadline = Instant::now() + Duration::from_secs(5);
        while Instant::now() < deadline {
            if let Ok(Some(_)) = c.try_wait() {
                return;
            }
            std::thread::sleep(Duration::from_millis(20));
        }
        let _ = c.kill();
        let _ = c.wait();
    }
}

/// A reply from a fake server.
pub struct Reply {
    pub status: u16,
    pub headers: Vec<(String, String)>,
    pub body: String,
}

pub fn json(status: u16, body: Value) -> Reply {
    Reply {
        status,
        headers: vec![("Content-Type".into(), "application/json".into())],
        body: body.to_string(),
    }
}

pub fn with_header(mut r: Reply, k: &str, v: &str) -> Reply {
    r.headers.push((k.into(), v.into()));
    r
}

/// A request a fake server got.
#[derive(Clone)]
pub struct Got {
    pub path: String,
    pub headers: Vec<(String, String)>,
    pub body: Value,
}

impl Got {
    pub fn header(&self, k: &str) -> Option<&str> {
        self.headers
            .iter()
            .find(|(n, _)| n.eq_ignore_ascii_case(k))
            .map(|(_, v)| v.as_str())
    }
}

/// An HTTP/1.1 server on a thread: it answers request n (from 1) with
/// reply(n, request), one request per connection, and records each.
pub struct Fake {
    pub url: String,
    pub got: Arc<Mutex<Vec<Got>>>,
}

impl Fake {
    pub fn count(&self) -> usize {
        self.got.lock().unwrap().len()
    }

    pub fn request(&self, i: usize) -> Got {
        self.got.lock().unwrap()[i].clone()
    }
}

pub fn fake(reply: impl Fn(usize, &Got) -> Reply + Send + Sync + 'static) -> Fake {
    let got = Arc::new(Mutex::new(Vec::new()));
    let g = got.clone();
    let r = raw(move |s, req| {
        let n = {
            let mut v = g.lock().unwrap();
            v.push(req.clone());
            v.len()
        };
        let r = reply(n, req);
        let mut out = format!(
            "HTTP/1.1 {} X\r\nContent-Length: {}\r\nConnection: close\r\n",
            r.status,
            r.body.len()
        );
        for (k, v) in &r.headers {
            out.push_str(&format!("{k}: {v}\r\n"));
        }
        out.push_str("\r\n");
        out.push_str(&r.body);
        let _ = s.write_all(out.as_bytes());
    });
    Fake { url: r.url, got }
}

/// Reads one HTTP request from a connection.
pub fn read_request(s: &mut TcpStream) -> Option<Got> {
    let mut data = Vec::new();
    let mut buf = [0u8; 65536];
    let end = loop {
        if let Some(i) = data.windows(4).position(|w| w == b"\r\n\r\n") {
            break i;
        }
        let n = s.read(&mut buf).ok()?;
        if n == 0 {
            return None;
        }
        data.extend_from_slice(&buf[..n]);
    };
    let head = String::from_utf8_lossy(&data[..end]).to_string();
    let mut lines = head.split("\r\n");
    let path = lines.next()?.split(' ').nth(1)?.to_string();
    let headers: Vec<(String, String)> = lines
        .filter_map(|l| l.split_once(':'))
        .map(|(k, v)| (k.trim().into(), v.trim().into()))
        .collect();
    let len: usize = headers
        .iter()
        .find(|(k, _)| k.eq_ignore_ascii_case("content-length"))
        .and_then(|(_, v)| v.parse().ok())
        .unwrap_or(0);
    let mut body = data[end + 4..].to_vec();
    while body.len() < len {
        let n = s.read(&mut buf).ok()?;
        if n == 0 {
            return None;
        }
        body.extend_from_slice(&buf[..n]);
    }
    Some(Got {
        path,
        headers,
        body: serde_json::from_slice(&body).unwrap_or(Value::Null),
    })
}

/// A TCP server on a thread: for each connection it reads one request,
/// counts it, then hands the socket to answer.
pub struct Raw {
    pub url: String,
    pub requests: Arc<AtomicUsize>,
}

pub fn raw(answer: impl Fn(&mut TcpStream, &Got) + Send + Sync + 'static) -> Raw {
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = l.local_addr().unwrap();
    let requests = Arc::new(AtomicUsize::new(0));
    let (count, answer) = (requests.clone(), Arc::new(answer));
    std::thread::spawn(move || {
        for s in l.incoming() {
            let Ok(mut s) = s else { return };
            let (count, answer) = (count.clone(), answer.clone());
            std::thread::spawn(move || {
                if let Some(req) = read_request(&mut s) {
                    count.fetch_add(1, Ordering::SeqCst);
                    answer(&mut s, &req);
                }
            });
        }
    });
    Raw {
        url: format!("http://{addr}"),
        requests,
    }
}

/// A port nothing listens on.
pub fn closed_port() -> SocketAddr {
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    l.local_addr().unwrap()
}

/// The client API as both clients have it, blocking: the async client runs
/// each call on its own runtime.
pub trait Api {
    fn check(&self, r: &CheckRequest) -> Result<bool>;
    fn decide(&self, r: &CheckRequest) -> Result<Decision>;
    fn check_all(&self, r: &[CheckRequest]) -> Result<Vec<bool>>;
    fn explain(&self, r: &CheckRequest) -> Result<(bool, Option<Explanation>)>;
    fn grant(&self, r: &[Relationship]) -> Result<Token>;
    fn revoke(&self, r: &[Relationship]) -> Result<Token>;
    fn write(&self, ops: &[WriteOp]) -> Result<Token>;
    fn read(&self, f: &Filter) -> Result<Vec<Relationship>>;
    fn lookup(&self, r: &LookupRequest) -> Result<Vec<String>>;
    fn lookup_subjects(&self, r: &SubjectsRequest) -> Result<Vec<Subject>>;
    fn expand(&self, typ: &str, id: &str, rel: &str) -> Result<Tree>;
    fn read_schema(&self) -> Result<(String, Token)>;
    fn write_schema(&self, s: &str, o: SchemaOptions) -> Result<SchemaResult>;
    fn using(&self, c: Consistency) -> Box<dyn Api>;
    fn with_deadline(&self, d: Instant) -> Box<dyn Api>;
    /// The client's {:?} and {:#?}.
    fn printed(&self) -> Vec<String>;
}

impl Api for tupl::blocking::Client {
    fn check(&self, r: &CheckRequest) -> Result<bool> {
        tupl::blocking::Client::check(self, r)
    }
    fn decide(&self, r: &CheckRequest) -> Result<Decision> {
        tupl::blocking::Client::decide(self, r)
    }
    fn check_all(&self, r: &[CheckRequest]) -> Result<Vec<bool>> {
        tupl::blocking::Client::check_all(self, r)
    }
    fn explain(&self, r: &CheckRequest) -> Result<(bool, Option<Explanation>)> {
        tupl::blocking::Client::explain(self, r)
    }
    fn grant(&self, r: &[Relationship]) -> Result<Token> {
        tupl::blocking::Client::grant(self, r)
    }
    fn revoke(&self, r: &[Relationship]) -> Result<Token> {
        tupl::blocking::Client::revoke(self, r)
    }
    fn write(&self, ops: &[WriteOp]) -> Result<Token> {
        tupl::blocking::Client::write(self, ops)
    }
    fn read(&self, f: &Filter) -> Result<Vec<Relationship>> {
        tupl::blocking::Client::read(self, f).collect()
    }
    fn lookup(&self, r: &LookupRequest) -> Result<Vec<String>> {
        tupl::blocking::Client::lookup(self, r).collect()
    }
    fn lookup_subjects(&self, r: &SubjectsRequest) -> Result<Vec<Subject>> {
        tupl::blocking::Client::lookup_subjects(self, r).collect()
    }
    fn expand(&self, typ: &str, id: &str, rel: &str) -> Result<Tree> {
        tupl::blocking::Client::expand(self, typ, id, rel)
    }
    fn read_schema(&self) -> Result<(String, Token)> {
        tupl::blocking::Client::read_schema(self)
    }
    fn write_schema(&self, s: &str, o: SchemaOptions) -> Result<SchemaResult> {
        tupl::blocking::Client::write_schema(self, s, o)
    }
    fn using(&self, c: Consistency) -> Box<dyn Api> {
        Box::new(tupl::blocking::Client::using(self, c))
    }
    fn with_deadline(&self, d: Instant) -> Box<dyn Api> {
        Box::new(tupl::blocking::Client::with_deadline(self, d))
    }
    fn printed(&self) -> Vec<String> {
        vec![format!("{self:?}"), format!("{self:#?}")]
    }
}

pub struct Async {
    pub c: tupl::Client,
    pub rt: Arc<tokio::runtime::Runtime>,
}

async fn collect<T>(s: impl futures_core::Stream<Item = Result<T>>) -> Result<Vec<T>> {
    let mut s = std::pin::pin!(s);
    let mut out = Vec::new();
    while let Some(x) = std::future::poll_fn(|cx| s.as_mut().poll_next(cx)).await {
        out.push(x?);
    }
    Ok(out)
}

impl Api for Async {
    fn check(&self, r: &CheckRequest) -> Result<bool> {
        self.rt.block_on(self.c.check(r))
    }
    fn decide(&self, r: &CheckRequest) -> Result<Decision> {
        self.rt.block_on(self.c.decide(r))
    }
    fn check_all(&self, r: &[CheckRequest]) -> Result<Vec<bool>> {
        self.rt.block_on(self.c.check_all(r))
    }
    fn explain(&self, r: &CheckRequest) -> Result<(bool, Option<Explanation>)> {
        self.rt.block_on(self.c.explain(r))
    }
    fn grant(&self, r: &[Relationship]) -> Result<Token> {
        self.rt.block_on(self.c.grant(r))
    }
    fn revoke(&self, r: &[Relationship]) -> Result<Token> {
        self.rt.block_on(self.c.revoke(r))
    }
    fn write(&self, ops: &[WriteOp]) -> Result<Token> {
        self.rt.block_on(self.c.write(ops))
    }
    fn read(&self, f: &Filter) -> Result<Vec<Relationship>> {
        self.rt.block_on(collect(self.c.read(f)))
    }
    fn lookup(&self, r: &LookupRequest) -> Result<Vec<String>> {
        self.rt.block_on(collect(self.c.lookup(r)))
    }
    fn lookup_subjects(&self, r: &SubjectsRequest) -> Result<Vec<Subject>> {
        self.rt.block_on(collect(self.c.lookup_subjects(r)))
    }
    fn expand(&self, typ: &str, id: &str, rel: &str) -> Result<Tree> {
        self.rt.block_on(self.c.expand(typ, id, rel))
    }
    fn read_schema(&self) -> Result<(String, Token)> {
        self.rt.block_on(self.c.read_schema())
    }
    fn write_schema(&self, s: &str, o: SchemaOptions) -> Result<SchemaResult> {
        self.rt.block_on(self.c.write_schema(s, o))
    }
    fn using(&self, c: Consistency) -> Box<dyn Api> {
        Box::new(Async {
            c: self.c.using(c),
            rt: self.rt.clone(),
        })
    }
    fn with_deadline(&self, d: Instant) -> Box<dyn Api> {
        Box::new(Async {
            c: self.c.with_deadline(d),
            rt: self.rt.clone(),
        })
    }
    fn printed(&self) -> Vec<String> {
        vec![format!("{:?}", self.c), format!("{:#?}", self.c)]
    }
}

/// Options for test clients.
#[derive(Clone, Default)]
pub struct Opts {
    pub key: Option<String>,
    pub timeout: Option<Duration>,
    pub page_size: u32,
    pub backoff: Option<Duration>,
    pub dns: Option<Arc<Dns>>,
}

/// An async client and a blocking one, with the same options.
pub fn both(url: &str, o: &Opts) -> Vec<(&'static str, Box<dyn Api>)> {
    let rt = Arc::new(
        tokio::runtime::Builder::new_multi_thread()
            .worker_threads(2)
            .enable_all()
            .build()
            .unwrap(),
    );
    let mut a = tupl::Client::builder(url)
        .page_size(o.page_size)
        .retry_backoff(o.backoff.unwrap_or(Duration::from_millis(1)));
    let mut b = tupl::blocking::Client::builder(url)
        .page_size(o.page_size)
        .retry_backoff(o.backoff.unwrap_or(Duration::from_millis(1)));
    if let Some(k) = &o.key {
        a = a.key(k);
        b = b.key(k);
    }
    if let Some(t) = o.timeout {
        a = a.timeout(t);
        b = b.timeout(t);
    }
    if let Some(d) = &o.dns {
        a = a.http_client(
            reqwest::Client::builder()
                .dns_resolver(d.clone())
                .build()
                .unwrap(),
        );
        b = b.http_client(
            reqwest::blocking::Client::builder()
                .dns_resolver(d.clone())
                .build()
                .unwrap(),
        );
    }
    vec![
        (
            "async",
            Box::new(Async {
                c: a.build().unwrap(),
                rt,
            }),
        ),
        ("blocking", Box::new(b.build().unwrap())),
    ]
}

/// A resolver that counts the connections a client tries, fails the first
/// `refuse` before anything is sent, and sends the rest to addr.
pub struct Dns {
    pub resolved: AtomicUsize,
    refuse: usize,
    addr: SocketAddr,
}

pub fn dns(addr: SocketAddr, refuse: usize) -> Arc<Dns> {
    Arc::new(Dns {
        resolved: AtomicUsize::new(0),
        refuse,
        addr,
    })
}

impl reqwest::dns::Resolve for Dns {
    fn resolve(&self, _name: reqwest::dns::Name) -> reqwest::dns::Resolving {
        let n = self.resolved.fetch_add(1, Ordering::SeqCst) + 1;
        let (addr, refuse) = (self.addr, n <= self.refuse);
        Box::pin(async move {
            if refuse {
                return Err("no such host".into());
            }
            Ok(Box::new(std::iter::once(addr)) as reqwest::dns::Addrs)
        })
    }
}

/// A resolver that takes 0.8s, as a slow DNS server would.
pub struct SlowDns(pub SocketAddr);

impl reqwest::dns::Resolve for SlowDns {
    fn resolve(&self, _name: reqwest::dns::Name) -> reqwest::dns::Resolving {
        let addr = self.0;
        Box::pin(async move {
            tokio::time::sleep(Duration::from_millis(800)).await;
            Ok(Box::new(std::iter::once(addr)) as reqwest::dns::Addrs)
        })
    }
}
