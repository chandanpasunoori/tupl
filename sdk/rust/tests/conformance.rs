//! The SDK conformance cases (sdk/conformance/cases) against a real server,
//! for the async client and the blocking one. See sdk/conformance/README.md.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use common::*;
use serde::Deserialize;
use serde_json::{Value, json};
use tupl::*;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Case {
    name: String,
    #[serde(default)]
    skip: HashMap<String, String>,
    #[serde(default)]
    server: BTreeMap<String, i64>,
    #[serde(default)]
    limits: BTreeMap<String, i64>,
    #[serde(default)]
    schema: String,
    #[serde(default)]
    relationships: Vec<String>,
    steps: Vec<Step>,
}

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct Step {
    op: String,
    key: Option<String>,
    consistency: String,
    expired_deadline: bool,
    page_size: u32,
    error: String,
    reason: String,
    save: String,
    want: Option<Value>,
    legacy_allowed: Option<bool>,
    context: Context,
    missing: Option<Vec<String>>,
    resource: String,
    permission: String,
    subject: String,
    checks: Vec<CheckJson>,
    relationships: Vec<String>,
    touch: Vec<String>,
    create: Vec<String>,
    delete: Vec<String>,
    require: Vec<FilterJson>,
    forbid: Vec<FilterJson>,
    ensure: Vec<FilterJson>,
    ensure_none: Vec<FilterJson>,
    filter: Option<FilterJson>,
    resource_type: String,
    subject_type: String,
    relation: String,
    schema: String,
    force: bool,
    dry_run: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct CheckJson {
    resource: String,
    permission: String,
    subject: String,
    #[serde(default)]
    legacy_allowed: Option<bool>,
    #[serde(default)]
    context: Context,
}

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct FilterJson {
    resource_type: String,
    resource_id: String,
    relation: String,
    subject: Option<SubjectJson>,
}

#[derive(Deserialize, Default)]
#[serde(deny_unknown_fields, default)]
struct SubjectJson {
    #[serde(rename = "type")]
    typ: String,
    id: String,
    relation: Option<String>,
    non_wildcard: bool,
}

fn object(s: &str) -> ObjectRef {
    let (t, id) = s.split_once(':').expect("an object has a ':'");
    ObjectRef {
        typ: t.into(),
        id: id.into(),
    }
}

// Splits like the Go parser: the first ':', then '#' (never in ids).
fn subject(s: &str) -> Subject {
    let o = object(s);
    let (id, rel) = o.id.split_once('#').unwrap_or((&o.id, ""));
    Subject {
        typ: o.typ.clone(),
        id: id.into(),
        relation: rel.into(),
    }
}

/// A case's expiration, an RFC 3339 time in UTC: counted day by day here,
/// apart from the SDK's own conversion.
fn time(s: &str) -> SystemTime {
    let (date, clock) = s.split_once('T').expect("a time has a 'T'");
    let clock = clock.strip_suffix('Z').expect("a case's time is in UTC");
    let (hms, frac) = clock.split_once('.').unwrap_or((clock, ""));
    let num = |x: &str| -> u64 { x.parse().expect("a number") };
    let ymd: Vec<u64> = date.split('-').map(num).collect();
    let hms: Vec<u64> = hms.split(':').map(num).collect();
    let leap = |y: u64| y.is_multiple_of(4) && (!y.is_multiple_of(100) || y.is_multiple_of(400));
    let feb = if leap(ymd[0]) { 29 } else { 28 };
    let months = [31, feb, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
    let days = (1970..ymd[0])
        .map(|y| if leap(y) { 366 } else { 365 })
        .sum::<u64>()
        + months[..ymd[1] as usize - 1].iter().sum::<u64>()
        + ymd[2]
        - 1;
    assert!(frac.len() <= 6, "{s}: at most 6 fractional digits");
    UNIX_EPOCH
        + Duration::from_secs(days * 86_400 + hms[0] * 3600 + hms[1] * 60 + hms[2])
        + Duration::from_micros(num(&format!("{frac:0<6}")))
}

/// A case's relationship: `type:id#relation@subject`, then a caveat,
/// `[name]` or `[name:{...}]`, and an expiration, `[expiration:...]`, each at
/// most once and in either order. A context is a JSON object, which may hold
/// brackets of its own.
fn relationship(s: &str) -> Relationship {
    // '@' may appear in a subject id, but not before the relation ends; '['
    // never appears in one, so the suffixes start at the first after it.
    let h = s.find('#').expect("a relationship has a '#'");
    let at = h + s[h..].find('@').expect("a relationship has an '@'");
    let end = s[at..].find('[').map_or(s.len(), |i| at + i);
    let mut r = Relationship {
        resource: object(&s[..h]),
        relation: s[h + 1..at].into(),
        subject: subject(&s[at + 1..end]),
        caveat: None,
        expires_at: None,
    };
    let mut rest = &s[end..];
    while !rest.is_empty() {
        let body = rest
            .strip_prefix('[')
            .unwrap_or_else(|| panic!("{s}: a suffix starts with '['"));
        let (name, after) = body.split_at(
            body.find([':', ']'])
                .unwrap_or_else(|| panic!("{s}: a suffix has no ']'")),
        );
        let (context, after) = match after.strip_prefix(':') {
            None => (Context::new(), after),
            Some(t) if name == "expiration" => {
                let close = t.find(']').unwrap_or_else(|| panic!("{s}: no ']'"));
                assert!(r.expires_at.is_none(), "{s}: two expirations");
                r.expires_at = Some(time(&t[..close]));
                rest = &t[close + 1..];
                continue;
            }
            Some(json) => {
                let mut objects = serde_json::Deserializer::from_str(json).into_iter::<Context>();
                let context = objects
                    .next()
                    .unwrap_or_else(|| panic!("{s}: no context"))
                    .unwrap_or_else(|e| panic!("{s}: the context: {e}"));
                (context, &json[objects.byte_offset()..])
            }
        };
        assert!(r.caveat.is_none(), "{s}: two caveats");
        r.caveat = Some(Caveat {
            name: name.into(),
            context,
        });
        rest = after
            .strip_prefix(']')
            .unwrap_or_else(|| panic!("{s}: the caveat {name} has no ']'"));
    }
    r
}

fn rels(ss: &[String]) -> Vec<Relationship> {
    ss.iter().map(|s| relationship(s)).collect()
}

fn filter(f: &FilterJson) -> Filter {
    Filter {
        resource_type: f.resource_type.clone(),
        resource_id: f.resource_id.clone(),
        relation: f.relation.clone(),
        subject: f.subject.as_ref().map(|s| SubjectFilter {
            typ: s.typ.clone(),
            id: s.id.clone(),
            relation: s.relation.clone(),
            non_wildcard: s.non_wildcard,
        }),
    }
}

fn check_of(
    resource: &str,
    permission: &str,
    sub: &str,
    legacy: Option<bool>,
    context: &Context,
) -> CheckRequest {
    let r = object(resource);
    let c = subject(sub)
        .can(permission)
        .on(&r.typ, &r.id)
        .with(context.clone());
    match legacy {
        Some(allowed) => c.compared_with(allowed),
        None => c,
    }
}

/// The server's tupl_compared_checks_total summed by outcome over its other
/// labels, leaving out outcomes with no checks.
fn compared(admin: &str) -> Value {
    let text = reqwest::blocking::get(format!("{admin}/metrics"))
        .and_then(|r| r.error_for_status())
        .and_then(|r| r.text())
        .unwrap_or_else(|e| panic!("GET /metrics: {e}"));
    let mut out: BTreeMap<String, i64> = BTreeMap::new();
    for line in text.lines() {
        let Some(labels) = line.strip_prefix("tupl_compared_checks_total{") else {
            continue;
        };
        let outcome = labels
            .split_once("outcome=\"")
            .and_then(|(_, rest)| rest.split_once('"'))
            .map(|(o, _)| o)
            .unwrap_or_else(|| panic!("a metrics line without an outcome: {line}"));
        let n: f64 = line
            .rsplit(' ')
            .next()
            .and_then(|n| n.parse().ok())
            .unwrap_or_else(|| panic!("a metrics line without a count: {line}"));
        *out.entry(outcome.into()).or_default() += n as i64;
    }
    out.retain(|_, n| *n != 0);
    json!(out)
}

fn call(z: &dyn Api, s: &Step) -> Result<(Value, Token)> {
    Ok(match s.op.as_str() {
        // decide, so that false is a denial and a conditional answer is
        // "conditional", with what it lacks. Lacking anything else, it reads
        // as what no want can be.
        "check" => {
            let d = z.decide(&check_of(
                &s.resource,
                &s.permission,
                &s.subject,
                s.legacy_allowed,
                &s.context,
            ))?;
            let got = match d {
                Decision::Allowed => json!(true),
                Decision::Denied => json!(false),
                Decision::Conditional { missing } => match &s.missing {
                    Some(want) if *want != missing => {
                        json!({"conditional, lacking": missing, "want it to lack": want})
                    }
                    _ => json!("conditional"),
                },
            };
            (got, String::new())
        }
        "check_all" => {
            let cs: Vec<CheckRequest> = s
                .checks
                .iter()
                .map(|c| {
                    check_of(
                        &c.resource,
                        &c.permission,
                        &c.subject,
                        c.legacy_allowed,
                        &c.context,
                    )
                })
                .collect();
            (json!(z.check_all(&cs)?), String::new())
        }
        "explain" => {
            let (ok, exp) = z.explain(&check_of(
                &s.resource,
                &s.permission,
                &s.subject,
                None,
                &Context::new(),
            ))?;
            let mut found = BTreeSet::new();
            fn walk(e: &Explanation, found: &mut BTreeSet<String>) {
                if !e.relationship.is_empty() {
                    found.insert(e.relationship.clone());
                }
                for c in &e.children {
                    walk(c, found);
                }
            }
            if let Some(e) = &exp {
                walk(e, &mut found);
            }
            for r in &s.relationships {
                assert!(
                    found.contains(r),
                    "the explanation doesn't show {r}; it shows {found:?}"
                );
            }
            (json!(ok), String::new())
        }
        "grant" => (Value::Null, z.grant(&rels(&s.relationships))?),
        "revoke" => (Value::Null, z.revoke(&rels(&s.relationships))?),
        "write" => {
            let mut ops = Vec::new();
            for (v, op) in [
                (&s.touch, touch as fn(&[Relationship]) -> WriteOp),
                (&s.create, create),
                (&s.delete, delete),
            ] {
                if !v.is_empty() {
                    ops.push(op(&rels(v)));
                }
            }
            for (v, op) in [
                (&s.require, require as fn(Filter) -> WriteOp),
                (&s.forbid, forbid),
                (&s.ensure, ensure),
                (&s.ensure_none, ensure_none),
            ] {
                ops.extend(v.iter().map(|f| op(filter(f))));
            }
            (Value::Null, z.write(&ops)?)
        }
        "read" => (
            json!(
                z.read(&filter(s.filter.as_ref().expect("read has a filter")))?
                    .iter()
                    .map(|r| r.to_string())
                    .collect::<Vec<_>>()
            ),
            String::new(),
        ),
        "lookup" => {
            let l = subject(&s.subject)
                .can(&s.permission)
                .all(&s.resource_type)
                .with(s.context.clone());
            (json!(z.lookup(&l)?), String::new())
        }
        "lookup_subjects" => {
            let r = object(&s.resource);
            let l = subjects(&s.subject_type)
                .can(&s.permission)
                .on(&r.typ, &r.id)
                .with(s.context.clone());
            let got = z.lookup_subjects(&l)?;
            (
                json!(got.iter().map(|x| x.to_string()).collect::<Vec<_>>()),
                String::new(),
            )
        }
        "expand" => {
            let r = object(&s.resource);
            let tree = z.expand(&r.typ, &r.id, &s.relation)?;
            let mut found = BTreeSet::new();
            fn walk(t: &Tree, found: &mut BTreeSet<String>) {
                found.extend(t.subjects.iter().map(|x| x.to_string()));
                for c in &t.children {
                    walk(c, found);
                }
            }
            walk(&tree, &mut found);
            (json!(found), String::new())
        }
        "read_schema" => {
            let (text, tok) = z.read_schema()?;
            (json!(text), tok)
        }
        "write_schema" => {
            let r = z.write_schema(
                &s.schema,
                SchemaOptions {
                    force: s.force,
                    dry_run: s.dry_run,
                },
            )?;
            (
                json!({"orphans": r.orphans.iter().map(|o| o.count).sum::<i64>(), "warnings": r.warnings.len()}),
                r.token,
            )
        }
        other => panic!("unknown op {other}"),
    })
}

fn run(file: &str, c: &Case, admin_url: &str, make: impl Fn(&str, u32) -> Box<dyn Api>) {
    let mut tokens: HashMap<String, String> = HashMap::new();
    let admin = make("admin", 0);
    if !c.schema.is_empty() {
        tokens.insert(
            "schema".into(),
            admin
                .write_schema(&c.schema, SchemaOptions::default())
                .unwrap()
                .token,
        );
    }
    if !c.relationships.is_empty() {
        tokens.insert(
            "setup".into(),
            admin.grant(&rels(&c.relationships)).unwrap(),
        );
    }
    for (i, s) in c.steps.iter().enumerate() {
        let at = format!("{file} step {i} ({})", s.op);
        let (mode, tok) = s
            .consistency
            .split_once(':')
            .unwrap_or((&s.consistency, ""));
        let tok = tok.strip_prefix('$').map_or(tok.to_string(), |n| {
            tokens
                .get(n)
                .unwrap_or_else(|| panic!("{at}: no token {n}"))
                .clone()
        });
        let cons = match mode {
            "" | "full" => Consistency::Full,
            "latest" => Consistency::Latest,
            "at_least" => Consistency::AtLeast(tok),
            "exact" => Consistency::Exact(tok),
            m => panic!("{at}: unknown consistency {m}"),
        };
        let mut z = make(s.key.as_deref().unwrap_or("admin"), s.page_size).using(cons);
        if s.expired_deadline {
            z = z.with_deadline(
                Instant::now()
                    .checked_sub(Duration::from_secs(1))
                    .expect("a past instant"),
            );
        }
        let result = if s.op == "compared" {
            Ok((compared(admin_url), String::new()))
        } else {
            call(z.as_ref(), s)
        };
        match result {
            Err(e) => {
                assert!(!s.error.is_empty(), "{at}: {e}");
                assert_eq!(e.code().as_str(), s.error, "{at}: {e}");
                if !s.reason.is_empty() {
                    assert_eq!(e.reason(), s.reason, "{at}: reason of {e}");
                }
            }
            Ok((got, tok)) => {
                assert!(
                    s.error.is_empty(),
                    "{at}: got {got}; want error {}",
                    s.error
                );
                if !s.save.is_empty() {
                    tokens.insert(s.save.clone(), tok);
                }
                let want = s
                    .want
                    .clone()
                    .or_else(|| (s.op == "read_schema").then(|| json!(c.schema)));
                if let Some(want) = want {
                    assert_eq!(got, want, "{at}");
                }
            }
        }
    }
}

#[test]
fn conformance() {
    let dir = root().join("sdk/conformance/cases");
    let mut files: Vec<_> = std::fs::read_dir(&dir)
        .unwrap()
        .map(|e| e.unwrap().path())
        .filter(|p| p.extension().is_some_and(|x| x == "json"))
        .collect();
    files.sort();
    assert!(!files.is_empty());
    let mut ran = 0;
    for path in &files {
        let file = path.file_name().unwrap().to_string_lossy().to_string();
        let c: Case = serde_json::from_str(&std::fs::read_to_string(path).unwrap())
            .unwrap_or_else(|e| panic!("{file}: {e}"));
        if c.skip.contains_key("remote") {
            continue;
        }
        let flags: Vec<(String, i64)> = c
            .server
            .iter()
            .chain(c.limits.iter())
            .map(|(k, v)| (k.clone(), *v))
            .collect();
        for kind in ["async", "blocking"] {
            let server = start(&flags);
            run(&file, &c, &server.admin, |key, n| {
                let o = Opts {
                    key: Some(server.keys[key].clone()),
                    page_size: n,
                    ..Opts::default()
                };
                both(&server.url, &o)
                    .into_iter()
                    .find(|(k, _)| *k == kind)
                    .expect("a client")
                    .1
            });
            server.stop();
            ran += 1;
            // Seen with --show-output: which cases ran.
            println!("ran {file} on the {kind} client: {}", c.name);
        }
    }
    assert_eq!(ran, files.len() * 2, "every case ran on both clients");
}

/// A test that fails with a server up leaves no server running.
#[test]
fn a_failing_test_leaves_no_server() {
    let s = start(&[]);
    let url = s.url.clone();
    let r = std::panic::catch_unwind(std::panic::AssertUnwindSafe(move || {
        let _s = s;
        panic!("a failing test");
    }));
    assert!(r.is_err());
    let deadline = Instant::now() + Duration::from_secs(5);
    let addr = url.trim_start_matches("http://").to_string();
    while std::net::TcpStream::connect(&addr).is_ok() {
        assert!(
            Instant::now() < deadline,
            "the server is still up 5s after the test failed"
        );
        std::thread::sleep(Duration::from_millis(50));
    }
}
