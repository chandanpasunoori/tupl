//! Both clients against fake servers and real sockets.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::io::Write;
use std::sync::atomic::Ordering;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use common::*;
use serde_json::{Value, json};
use tupl::*;

const KEY: &str = "tupl_THISKEYMUSTNEVERBEPRINTED";

fn alice_edits() -> CheckRequest {
    user("alice").can("edit").on("document", "readme")
}

fn rel() -> Relationship {
    user("a").as_("owner").on("document", "x")
}

fn opts() -> Opts {
    Opts {
        key: Some(KEY.into()),
        ..Opts::default()
    }
}

fn ok_reply() -> Reply {
    json(
        200,
        json!({"result": "RESULT_HAS_PERMISSION", "results": [{"result": "RESULT_HAS_PERMISSION"}], "writtenAt": "tok"}),
    )
}

fn unavailable() -> Reply {
    json(503, json!({"code": "unavailable", "message": "down"}))
}

fn aborted() -> Reply {
    with_header(
        json(409, json!({"code": "aborted", "message": "schema changed"})),
        "Tupl-Error-Reason",
        "schema_changed",
    )
}

/// Only RESULT_HAS_PERMISSION allows, whatever allowed says: an unknown
/// name, an unknown number and a missing result are denials.
#[test]
fn deny_unless_explicit() {
    for result in [
        json!("RESULT_UNSPECIFIED"),
        json!("RESULT_CONDITIONAL"),
        json!("RESULT_NO_PERMISSION"),
        json!("RESULT_SURPRISE"),
        json!(7),
        Value::Null,
    ] {
        let r = result.clone();
        let f = fake(move |_, req| {
            let mut item = json!({"allowed": true});
            if !r.is_null() {
                item["result"] = r.clone();
            }
            json(
                200,
                if req.path.ends_with("/BulkCheck") {
                    json!({"results": [item, item]})
                } else {
                    item
                },
            )
        });
        for (kind, z) in both(&f.url, &opts()) {
            assert!(
                !z.check(&alice_edits()).unwrap(),
                "{kind} check with {result}"
            );
            assert!(
                !z.explain(&alice_edits()).unwrap().0,
                "{kind} explain with {result}"
            );
            assert_ne!(
                z.decide(&alice_edits()).unwrap(),
                Decision::Allowed,
                "{kind} decide with {result}"
            );
            assert_eq!(
                z.check_all(&[alice_edits(), alice_edits()]).unwrap(),
                vec![false, false],
                "{kind} check_all with {result}"
            );
        }
    }
    let f = fake(|_, _| json(200, json!({"result": "RESULT_HAS_PERMISSION"})));
    for (kind, z) in both(&f.url, &opts()) {
        assert!(z.check(&alice_edits()).unwrap(), "{kind}");
        assert_eq!(
            z.decide(&alice_edits()).unwrap(),
            Decision::Allowed,
            "{kind}"
        );
    }
}

/// Another system's decision is sent only when it was given: false is a
/// decision too, so an unset one must not go out as false.
#[test]
fn legacy_decision_is_sent_only_when_set() {
    let f = fake(|_, req| {
        let yes = json!({"result": "RESULT_HAS_PERMISSION"});
        json(
            200,
            match req.body["items"].as_array() {
                Some(items) => json!({"results": vec![yes; items.len()]}),
                None => yes,
            },
        )
    });
    for (kind, z) in both(&f.url, &opts()) {
        let before = f.count();
        assert!(z.check(&alice_edits().compared_with(true)).unwrap());
        assert!(z.check(&alice_edits().compared_with(false)).unwrap());
        assert!(z.check(&alice_edits()).unwrap());
        let all = [
            alice_edits().compared_with(true),
            alice_edits().compared_with(false),
            alice_edits(),
        ];
        assert_eq!(z.check_all(&all).unwrap(), vec![true, true, true]);
        let legacy = |b: &Value| b.get("legacyAllowed").cloned().unwrap_or(json!("unset"));
        let sent: Vec<Value> = (before..f.count())
            .map(|i| {
                let b = f.request(i).body;
                match b["items"].as_array() {
                    Some(items) => Value::Array(items.iter().map(legacy).collect()),
                    None => legacy(&b),
                }
            })
            .collect();
        assert_eq!(
            sent,
            vec![
                json!(true),
                json!(false),
                json!("unset"),
                json!([true, false, "unset"])
            ],
            "{kind}"
        );
    }
}

/// The key appears in no printed form of a client or an error.
#[test]
fn key_never_printed() {
    let denied = fake(|_, _| {
        json(
            401,
            json!({"code": "unauthenticated", "message": "no such key"}),
        )
    });
    let lost = fake(|_, _| unavailable());
    let slow = raw(|s, _| {
        std::thread::sleep(Duration::from_secs(2));
        let _ = s.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n");
    });
    let mut printed = vec![
        format!("{:?}", Client::builder("http://x").key(KEY)),
        format!("{:#?}", Client::builder("http://x").key(KEY)),
        format!("{:?}", tupl::blocking::Client::builder("http://x").key(KEY)),
    ];
    for (kind, z) in both(&denied.url, &opts()) {
        printed.extend(z.printed());
        printed.extend(z.using(Consistency::Full).printed());
        let mut errs = vec![z.check(&alice_edits()).unwrap_err()];
        errs.push(
            z.with_deadline(Instant::now())
                .check(&alice_edits())
                .unwrap_err(),
        );
        let lost_client = &both(&lost.url, &opts())[if kind == "async" { 0 } else { 1 }].1;
        errs.push(lost_client.grant(&[rel()]).unwrap_err());
        let slow_client = &both(
            &slow.url,
            &Opts {
                timeout: Some(Duration::from_millis(50)),
                ..opts()
            },
        )[if kind == "async" { 0 } else { 1 }]
        .1;
        errs.push(slow_client.check(&alice_edits()).unwrap_err());
        let down = &both(&format!("http://{}", closed_port()), &opts())
            [if kind == "async" { 0 } else { 1 }]
        .1;
        errs.push(down.check(&alice_edits()).unwrap_err());
        for e in errs {
            printed.extend([format!("{e}"), format!("{e:?}"), format!("{e:#?}")]);
        }
    }
    for p in &printed {
        assert!(!p.contains("THISKEY"), "the key is printed: {p}");
    }
    // It is sent, though.
    assert_eq!(
        denied.request(0).header("authorization"),
        Some(format!("Bearer {KEY}").as_str())
    );
}

type Call = fn(&dyn Api) -> Result<()>;

fn reads() -> Vec<(&'static str, Call)> {
    vec![
        ("check", |z| z.check(&alice_edits()).map(|_| ())),
        ("check_all", |z| z.check_all(&[alice_edits()]).map(|_| ())),
    ]
}

fn writes() -> Vec<(&'static str, Call)> {
    vec![
        ("touch", |z| z.grant(&[rel()]).map(|_| ())),
        ("delete", |z| z.revoke(&[rel()]).map(|_| ())),
        ("create", |z| z.write(&[create(&[rel()])]).map(|_| ())),
        ("require", |z| {
            z.write(&[touch(&[rel()]), require(match_("document", "x", "owner"))])
                .map(|_| ())
        }),
        ("forbid", |z| {
            z.write(&[touch(&[rel()]), forbid(match_("document", "x", "owner"))])
                .map(|_| ())
        }),
        ("ensure", |z| {
            z.write(&[delete(&[rel()]), ensure(match_("document", "x", "owner"))])
                .map(|_| ())
        }),
        ("schema", |z| {
            z.write_schema("definition user {}", SchemaOptions::default())
                .map(|_| ())
        }),
    ]
}

/// One retry case: the server's reply to its nth request, connections the
/// client's resolver refuses first, the requests the server must get, and
/// whether the call succeeds.
fn run(
    call: Call,
    reply: fn(usize) -> Reply,
    refuse: usize,
    received: usize,
    succeeds: bool,
    name: &str,
) {
    let f = fake(move |n, _| reply(n));
    let addr = f.url.trim_start_matches("http://").parse().unwrap();
    let d = dns(addr, refuse);
    let o = Opts {
        dns: Some(d.clone()),
        ..opts()
    };
    for (kind, z) in both(
        &format!("http://tupl.test:{}", f.url.rsplit(':').next().unwrap()),
        &o,
    ) {
        let before = f.count();
        d.resolved.store(0, Ordering::SeqCst);
        let r = call(z.as_ref());
        assert_eq!(
            (f.count() - before, r.is_ok()),
            (received, succeeds),
            "{kind} {name}: {r:?}"
        );
    }
}

#[test]
fn read_retries() {
    for (name, call) in reads() {
        run(
            call,
            |n| {
                if n % 3 == 0 {
                    ok_reply()
                } else {
                    unavailable()
                }
            },
            0,
            3,
            true,
            &format!("{name} recovers from unavailable"),
        );
        run(
            call,
            |_| unavailable(),
            0,
            3,
            false,
            &format!("{name} gives up after 3"),
        );
        run(
            call,
            |n| if n % 2 == 1 { aborted() } else { ok_reply() },
            0,
            2,
            true,
            &format!("{name} retries aborted"),
        );
        run(
            call,
            |_| json(403, json!({"code": "permission_denied", "message": "no"})),
            0,
            1,
            false,
            &format!("{name} doesn't retry permission denied"),
        );
    }
}

#[test]
fn write_retries() {
    for (name, call) in writes() {
        // The server applied the write and the reply was lost: a retry
        // could undo a revoke made in between.
        run(
            call,
            |_| unavailable(),
            0,
            1,
            false,
            &format!("{name} isn't retried after an unknown outcome"),
        );
        run(
            call,
            |n| if n % 2 == 1 { aborted() } else { ok_reply() },
            0,
            2,
            true,
            &format!("{name} is retried after aborted for a schema change"),
        );
        run(
            call,
            |_| json(409, json!({"code": "aborted", "message": "x"})),
            0,
            1,
            false,
            &format!("{name} isn't retried after an aborted without the reason"),
        );
    }
}

/// A connection that was never made means nothing was sent: reads and
/// writes alike are sent again.
#[test]
fn never_sent_is_retried() {
    for (name, call) in reads().into_iter().chain(writes()) {
        let f = fake(|_, _| ok_reply());
        let port = f.url.rsplit(':').next().unwrap().to_string();
        for kind in ["async", "blocking"] {
            let d = dns(f.url.trim_start_matches("http://").parse().unwrap(), 2);
            let o = Opts {
                dns: Some(d.clone()),
                ..opts()
            };
            let (_, z) = both(&format!("http://tupl.test:{port}"), &o)
                .into_iter()
                .find(|(k, _)| *k == kind)
                .unwrap();
            let before = f.count();
            let r = call(z.as_ref());
            assert!(r.is_ok(), "{kind} {name}: {r:?}");
            assert_eq!(
                (d.resolved.load(Ordering::SeqCst), f.count() - before),
                (3, 1),
                "{kind} {name}: resolutions and requests"
            );
        }
    }
}

#[test]
fn retry_stops_at_deadline() {
    let f = fake(|_, _| unavailable());
    for (kind, z) in both(
        &f.url,
        &Opts {
            backoff: Some(Duration::from_secs(2)),
            ..opts()
        },
    ) {
        // The first wait is uniform up to 2s, so about 1 call in 20 sleeps
        // less than the 100ms and tries again with almost no time left: then
        // deadline_exceeded is as right as unavailable. What matters is the
        // time, over eight calls: a wait slept anyway runs past 800ms on at
        // least one of them 99.9% of the time, while a shared CI machine can
        // stall a call for 500ms.
        for i in 0..8 {
            let start = Instant::now();
            let e = z
                .with_deadline(Instant::now() + Duration::from_millis(100))
                .check(&alice_edits())
                .unwrap_err();
            assert!(
                matches!(e.code(), Code::Unavailable | Code::DeadlineExceeded),
                "{kind} {i}: {e}"
            );
            assert!(
                start.elapsed() < Duration::from_millis(800),
                "{kind} {i}: {:?}",
                start.elapsed()
            );
        }
    }
}

#[test]
fn timeout_header() {
    let f = fake(|_, _| json(200, json!({})));
    for (kind, z) in both(
        &f.url,
        &Opts {
            timeout: Some(Duration::from_millis(200)),
            ..opts()
        },
    ) {
        z.check(&alice_edits()).unwrap();
        let ms: u64 = f
            .request(f.count() - 1)
            .header("connect-timeout-ms")
            .unwrap()
            .parse()
            .unwrap();
        assert!(ms > 0 && ms <= 200, "{kind}: {ms}");
    }
    for (kind, z) in both(&f.url, &opts()) {
        z.check(&alice_edits()).unwrap();
        let ms: u64 = f
            .request(f.count() - 1)
            .header("connect-timeout-ms")
            .unwrap()
            .parse()
            .unwrap();
        assert!(ms > 9000 && ms <= 10000, "{kind} default: {ms}");
    }
}

/// Connect-Timeout-Ms is what is left: of a deadline sooner than the
/// timeout, and of the call on a retry.
#[test]
fn timeout_header_is_what_is_left() {
    let ms = |f: &Fake, i: usize| -> u64 {
        f.request(i)
            .header("connect-timeout-ms")
            .unwrap()
            .parse()
            .unwrap()
    };
    let f = fake(|_, _| json(200, json!({})));
    for (kind, z) in both(&f.url, &opts()) {
        z.with_deadline(Instant::now() + Duration::from_secs(2))
            .check(&alice_edits())
            .unwrap();
        let got = ms(&f, f.count() - 1);
        assert!(got > 1000 && got <= 2000, "{kind}: {got} with 2s left");
    }
    let f = fake(|n, _| {
        if n % 2 == 1 {
            std::thread::sleep(Duration::from_millis(300));
            json(503, json!({"code": "unavailable", "message": "down"}))
        } else {
            json(200, json!({}))
        }
    });
    let o = Opts {
        timeout: Some(Duration::from_secs(5)),
        ..opts()
    };
    for (kind, z) in both(&f.url, &o) {
        z.check(&alice_edits()).unwrap();
        let (first, second) = (ms(&f, f.count() - 2), ms(&f, f.count() - 1));
        assert!(
            first > 4500 && first <= 5000 && second > 0 && second <= 4700,
            "{kind}: a retry 300ms in sent {first}, then {second}"
        );
    }
}

/// A timeout past what an Instant holds, or past 10 digits of ms, works as a
/// long one: no panic, and no header (as connect-go does).
#[test]
fn a_very_long_timeout_works() {
    let f = fake(|_, _| json(200, json!({"result": "RESULT_HAS_PERMISSION"})));
    for t in [Duration::MAX, Duration::from_secs(200 * 86_400)] {
        let o = Opts {
            timeout: Some(t),
            ..opts()
        };
        for (kind, z) in both(&f.url, &o) {
            assert!(z.check(&alice_edits()).unwrap(), "{kind} {t:?}");
            assert_eq!(
                f.request(f.count() - 1).header("connect-timeout-ms"),
                None,
                "{kind} {t:?}"
            );
        }
    }
}

/// A key holding both ends of the range, 0x21 and 0x7E, is sent as it is.
#[test]
fn a_key_at_the_edges_is_sent_as_it_is() {
    let f = fake(|_, _| json(200, json!({})));
    let o = Opts {
        key: Some("tupl_!x~".into()),
        ..opts()
    };
    for (kind, z) in both(&f.url, &o) {
        z.check(&alice_edits()).unwrap();
        assert_eq!(
            f.request(f.count() - 1).header("authorization"),
            Some("Bearer tupl_!x~"),
            "{kind}"
        );
    }
}

/// A zero timeout or backoff is refused, as in the other SDKs.
#[test]
fn zero_durations_are_refused() {
    for (t, b) in [
        (Duration::ZERO, Duration::from_millis(1)),
        (Duration::from_secs(1), Duration::ZERO),
    ] {
        let e = Client::builder("http://127.0.0.1:1")
            .timeout(t)
            .retry_backoff(b)
            .build()
            .unwrap_err();
        assert_eq!(
            (e.code(), e.reason()),
            (Code::InvalidArgument, "invalid"),
            "{t:?} {b:?}"
        );
        let e = tupl::blocking::Client::builder("http://127.0.0.1:1")
            .timeout(t)
            .retry_backoff(b)
            .build()
            .unwrap_err();
        assert_eq!(e.code(), Code::InvalidArgument, "blocking {t:?} {b:?}");
    }
}

/// A huge retry backoff waits at most 2s, and doesn't overflow. The first
/// wait is at most 2s, so a 2.5s timeout always reaches the second, where
/// base * 2 would overflow.
#[test]
fn a_huge_backoff_is_capped() {
    let f = fake(|_, _| json(503, json!({"code": "unavailable", "message": "down"})));
    let o = Opts {
        timeout: Some(Duration::from_millis(2500)),
        backoff: Some(Duration::MAX),
        ..opts()
    };
    for (kind, z) in both(&f.url, &o) {
        let e = z.check(&alice_edits()).unwrap_err();
        assert_eq!(e.code(), Code::Unavailable, "{kind}: {e}");
    }
}

/// A server that answers with the cursor it was sent would page forever: the
/// read ends with internal, after the page's items. An empty page with a new
/// cursor goes on. (Both clients by hand: the Api helpers collect a whole
/// read, so they would drop what came before the error.)
#[test]
fn a_repeated_cursor_ends_the_read() {
    let f = fake(|_, got| match got.body["cursor"].as_str() {
        Some("") => json(200, json!({"nextCursor": "a"})),
        Some("a") => json(200, json!({"resourceIds": ["x"], "nextCursor": "b"})),
        _ => json(200, json!({"resourceIds": ["y"], "nextCursor": "b"})),
    });
    let req = user("alice").can("view").all("document");
    let shown = |items: Vec<Result<String>>| -> Vec<String> {
        items
            .into_iter()
            .map(|r| r.unwrap_or_else(|e| e.code().to_string()))
            .collect()
    };
    let b = tupl::blocking::Client::new(&f.url, None).unwrap();
    let got: Vec<Result<String>> = b.lookup(&req).take(10).collect();
    assert_eq!(shown(got), ["x", "y", "internal"], "blocking");
    assert_eq!(f.count(), 3, "blocking");

    let rt = tokio::runtime::Runtime::new().unwrap();
    let got = rt.block_on(async {
        let a = Client::new(&f.url, None).unwrap();
        let mut s = std::pin::pin!(a.lookup(&req));
        let mut out = Vec::new();
        while let Some(x) =
            std::future::poll_fn(|cx| futures_core::Stream::poll_next(s.as_mut(), cx)).await
        {
            out.push(x);
            assert!(out.len() < 10, "async: the read went on");
        }
        out
    });
    assert_eq!(shown(got), ["x", "y", "internal"], "async");
    assert_eq!(f.count(), 6, "async");
}

/// A trailing slash is trimmed, not doubled before the path.
#[test]
fn trailing_slash_is_trimmed() {
    let f = fake(|_, _| json(200, json!({})));
    for (kind, z) in both(&format!("{}/", f.url), &opts()) {
        z.check(&alice_edits()).unwrap();
        assert_eq!(
            f.request(f.count() - 1).path,
            "/tupl.v1.PermissionsService/Check",
            "{kind}"
        );
    }
}

#[test]
fn expired_deadline_isnt_sent() {
    let f = fake(|_, _| json(200, json!({})));
    for (kind, z) in both(&f.url, &opts()) {
        let e = z
            .with_deadline(Instant::now())
            .check(&alice_edits())
            .unwrap_err();
        assert_eq!(e.code(), Code::DeadlineExceeded, "{kind}");
    }
    assert_eq!(f.count(), 0);
}

#[test]
fn user_agent() {
    let f = fake(|_, _| json(200, json!({})));
    for (_, z) in both(&f.url, &opts()) {
        z.check(&alice_edits()).unwrap();
    }
    for i in 0..2 {
        assert_eq!(
            f.request(i).header("user-agent"),
            Some(concat!("tupl-rust/", env!("CARGO_PKG_VERSION")))
        );
    }
}

#[test]
fn error_fields() {
    let f = fake(|_, _| {
        with_header(
            with_header(
                json(
                    400,
                    json!({"code": "failed_precondition", "message": "no schema"}),
                ),
                "Tupl-Error-Reason",
                "no_schema",
            ),
            "Tupl-Request-Id",
            "R1",
        )
    });
    let item = fake(|_, _| {
        json(
            200,
            json!({"results": [{"error": {"code": "invalid_argument", "message": "bad", "reason": "invalid"}}]}),
        )
    });
    let short = fake(|_, _| {
        json(
            200,
            json!({"results": [{"result": "RESULT_HAS_PERMISSION"}]}),
        )
    });
    for (kind, z) in both(&f.url, &opts()) {
        let e = z.check(&alice_edits()).unwrap_err();
        assert_eq!(
            (e.code(), e.reason(), e.request_id()),
            (Code::FailedPrecondition, "no_schema", "R1"),
            "{kind}"
        );
        assert!(e.to_string().contains("R1"), "{kind}: {e}");
    }
    for (kind, z) in both(&item.url, &opts()) {
        let e = z.check_all(&[alice_edits()]).unwrap_err();
        assert_eq!(
            (e.code(), e.reason()),
            (Code::InvalidArgument, "invalid"),
            "{kind}"
        );
    }
    for (kind, z) in both(&short.url, &opts()) {
        assert_eq!(
            z.check_all(&[alice_edits(), alice_edits()])
                .unwrap_err()
                .code(),
            Code::Internal,
            "{kind}"
        );
    }
}

/// The replies every SDK must deny (sdk/conformance/deny.json): a check
/// returns false or fails, and is never allowed.
#[test]
fn shared_denials() {
    let t: Value = serde_json::from_str(
        &std::fs::read_to_string(root().join("sdk/conformance/deny.json")).unwrap(),
    )
    .unwrap();
    let rows = t["replies"].as_array().unwrap();
    assert!(rows.len() >= 10);
    for r in rows {
        let body = r["body"].as_str().unwrap().to_string();
        let f = fake(move |_, _| Reply {
            status: 200,
            headers: vec![("Content-Type".into(), "application/json".into())],
            body: body.clone(),
        });
        for (kind, z) in both(&f.url, &opts()) {
            assert!(
                !z.check(&alice_edits()).unwrap_or(false),
                "{kind}: {}",
                r["name"]
            );
            assert_ne!(
                z.decide(&alice_edits()).unwrap_or(Decision::Denied),
                Decision::Allowed,
                "{kind} decide: {}",
                r["name"]
            );
        }
    }
}

/// The replies every SDK must read the same way (sdk/conformance/http-errors.json).
#[test]
fn http_errors() {
    let table: Value = serde_json::from_str(
        &std::fs::read_to_string(root().join("sdk/conformance/http-errors.json")).unwrap(),
    )
    .unwrap();
    let rows = table["replies"].as_array().unwrap();
    assert!(!rows.is_empty());
    for r in rows {
        let row = r.clone();
        let f = fake(move |_, _| Reply {
            status: row["status"].as_u64().unwrap() as u16,
            headers: row["headers"]
                .as_object()
                .unwrap()
                .iter()
                .map(|(k, v)| (k.clone(), v.as_str().unwrap().into()))
                .collect(),
            body: row["body"].as_str().unwrap().into(),
        });
        for (kind, z) in both(&f.url, &opts()) {
            for (what, sends, call) in [
                ("a write", &r["write_sends"], writes()[0].1),
                ("a read", &r["read_sends"], reads()[0].1),
            ] {
                let before = f.count();
                let e = call(z.as_ref()).unwrap_err();
                let got = (
                    e.code().to_string(),
                    e.reason().to_string(),
                    (f.count() - before) as u64,
                );
                let want = (
                    r["code"].as_str().unwrap().to_string(),
                    r["reason"].as_str().unwrap().to_string(),
                    sends.as_u64().unwrap(),
                );
                assert_eq!(got, want, "{kind} {what}: {} ({e})", r["name"]);
            }
        }
    }
}

/// A write to a closed port was never sent, so it is tried 3 times.
#[test]
fn closed_port_is_retried() {
    let addr = closed_port();
    for kind in ["async", "blocking"] {
        let d = dns(addr, 0);
        let o = Opts {
            dns: Some(d.clone()),
            ..opts()
        };
        let (_, z) = both(&format!("http://tupl.test:{}", addr.port()), &o)
            .into_iter()
            .find(|(k, _)| *k == kind)
            .unwrap();
        let e = z.grant(&[rel()]).unwrap_err();
        assert_eq!(
            (e.code(), d.resolved.load(Ordering::SeqCst)),
            (Code::Unavailable, 3),
            "{kind}: {e}"
        );
    }
}

fn hang_up(_: &mut std::net::TcpStream, _: &Got) {}

fn cut_off(s: &mut std::net::TcpStream, _: &Got) {
    let _ = s.write_all(
        b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"writ",
    );
}

/// A write that reached the server isn't retried; a read is.
#[test]
fn real_sockets() {
    for (name, answer) in [
        ("hangs up", hang_up as fn(&mut std::net::TcpStream, &Got)),
        ("cuts the reply off", cut_off),
    ] {
        for (what, call, want) in [("a write", writes()[0].1, 1), ("a read", reads()[0].1, 3)] {
            for kind in ["async", "blocking"] {
                let r = raw(answer);
                let (_, z) = both(&r.url, &opts())
                    .into_iter()
                    .find(|(k, _)| *k == kind)
                    .unwrap();
                let e = call(z.as_ref()).unwrap_err();
                assert_eq!(
                    (e.code(), r.requests.load(Ordering::SeqCst)),
                    (Code::Unavailable, want),
                    "{kind}: a server that {name}, {what}: {e}"
                );
            }
        }
    }
}

/// The timeout bounds the whole call, not each read: a reply that keeps
/// coming, a byte at a time, still ends at the deadline.
#[test]
fn deadline_holds_against_a_slow_reply() {
    fn drip(
        head: &'static str,
        tail: &'static str,
    ) -> impl Fn(&mut std::net::TcpStream, &Got) + Send + Sync + 'static {
        move |s, _| {
            let _ = s.write_all(head.as_bytes());
            for b in tail.bytes() {
                std::thread::sleep(Duration::from_millis(200));
                if s.write_all(&[b]).is_err() {
                    return;
                }
            }
        }
    }
    for (name, head, tail) in [
        (
            "the body",
            "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 60\r\n\r\n",
            "{\"result\": \"RESULT_HAS_PERMISSION\"                         }",
        ),
        (
            "the headers",
            "HTTP/1.1 200 OK\r\n",
            "Content-Type: application/json\r\nContent-Length: 2\r\n\r\n{}",
        ),
    ] {
        for kind in ["async", "blocking"] {
            let r = raw(drip(head, tail));
            let (_, z) = both(
                &r.url,
                &Opts {
                    timeout: Some(Duration::from_millis(500)),
                    ..opts()
                },
            )
            .into_iter()
            .find(|(k, _)| *k == kind)
            .unwrap();
            let start = Instant::now();
            let e = z.check(&alice_edits()).unwrap_err();
            let took = start.elapsed();
            assert_eq!(
                e.code(),
                Code::DeadlineExceeded,
                "{kind}, a reply that drips {name}: {e}"
            );
            assert!(
                took < Duration::from_millis(800),
                "{kind}, a reply that drips {name}: took {took:?} for a 500ms timeout"
            );
        }
    }
}

/// From async code, the blocking client runs in spawn_blocking: built,
/// called and dropped there.
#[test]
fn blocking_works_in_spawn_blocking() {
    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .unwrap();
    let f = fake(|_, _| ok_reply());
    let url = f.url.clone();
    let ok = rt
        .block_on(async move {
            tokio::task::spawn_blocking(move || {
                let z = tupl::blocking::Client::new(&url, Some(KEY))?;
                let ok = z.check(&alice_edits());
                drop(z);
                ok
            })
            .await
        })
        .unwrap();
    assert!(ok.unwrap());
    assert_eq!(f.count(), 1);
}

/// A paged read ends after an error, so a loop that logs errors and goes on
/// doesn't send the same page forever.
#[test]
fn pages_end_after_an_error() {
    let f = fake(|_, _| json(403, json!({"code": "permission_denied", "message": "no"})));
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();
    let blocking = tupl::blocking::Client::new(&f.url, Some(KEY)).unwrap();
    let got: Vec<_> = blocking.read(&match_("document", "", "")).take(5).collect();
    assert!(matches!(got.as_slice(), [Err(_)]), "blocking: {got:?}");
    let z = Client::new(&f.url, Some(KEY)).unwrap();
    let got = rt.block_on(async {
        let s = z.read(&match_("document", "", ""));
        let mut s = std::pin::pin!(s);
        let mut out = Vec::new();
        while let Some(x) =
            std::future::poll_fn(|cx| futures_core::Stream::poll_next(s.as_mut(), cx)).await
        {
            out.push(x);
            if out.len() == 5 {
                break;
            }
        }
        out
    });
    assert!(matches!(got.as_slice(), [Err(_)]), "async: {got:?}");
    assert_eq!(f.count(), 2, "one request each");
}

/// A lookup slower than the timeout: the call ends at the deadline, and the
/// request isn't sent later, when the caller has been told it failed.
#[test]
fn nothing_is_sent_after_the_deadline() {
    let r = raw(|s, _| {
        let _ = s.write_all(
            b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}",
        );
    });
    let addr: std::net::SocketAddr = r.url.trim_start_matches("http://").parse().unwrap();
    let url = format!("http://slow.tupl.test:{}", addr.port());
    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
        .unwrap();
    let slow = std::sync::Arc::new(SlowDns(addr));
    let a = Client::builder(&url)
        .timeout(Duration::from_millis(500))
        .http_client(
            reqwest::Client::builder()
                .dns_resolver(slow.clone())
                .build()
                .unwrap(),
        )
        .build()
        .unwrap();
    let b = tupl::blocking::Client::builder(&url)
        .timeout(Duration::from_millis(500))
        .http_client(
            reqwest::blocking::Client::builder()
                .dns_resolver(slow)
                .build()
                .unwrap(),
        )
        .build()
        .unwrap();
    for (kind, call) in [
        (
            "async",
            Box::new(|| rt.block_on(a.revoke(&[rel()]))) as Box<dyn Fn() -> Result<Token>>,
        ),
        ("blocking", Box::new(|| b.revoke(&[rel()]))),
    ] {
        let start = Instant::now();
        let e = call().unwrap_err();
        assert_eq!(e.code(), Code::DeadlineExceeded, "{kind}: {e}");
        assert!(
            start.elapsed() < Duration::from_millis(800),
            "{kind}: {:?}",
            start.elapsed()
        );
    }
    std::thread::sleep(Duration::from_secs(1));
    assert_eq!(
        r.requests.load(Ordering::SeqCst),
        0,
        "a revoke was sent after its deadline"
    );
}

/// A bad URL is the caller's mistake: invalid_argument when the client is
/// built, never a retried unavailable.
#[test]
fn bad_urls_are_refused() {
    for url in [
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
    ] {
        let e = Client::new(url, Some(KEY)).unwrap_err();
        assert_eq!(
            (e.code(), e.reason()),
            (Code::InvalidArgument, "invalid"),
            "{url:?}: {e}"
        );
        let b = tupl::blocking::Client::new(url, Some(KEY)).unwrap_err();
        assert_eq!(b.code(), Code::InvalidArgument, "blocking {url:?}: {b}");
        // A user or password in the URL is shown nowhere.
        for p in [
            format!("{e}"),
            format!("{e:?}"),
            format!("{e:#?}"),
            format!("{b:?}"),
        ] {
            assert!(
                !p.contains("zuser") && !p.contains("zpass"),
                "{url:?}: the credentials are printed: {p}"
            );
        }
    }
}

/// Schemes are case-insensitive, and a path prefix is fine.
#[test]
fn url_forms() {
    // An @ in the path isn't a user.
    for url in [
        "HTTP://127.0.0.1:1",
        "http://127.0.0.1:1/prefix/",
        "http://127.0.0.1:1/at@path",
    ] {
        Client::new(url, None).unwrap();
        tupl::blocking::Client::new(url, None).unwrap();
    }
}

/// A key with a control character, as a key read from a file may end in a
/// newline, is refused, and nothing shows any part of it.
#[test]
fn bad_keys_are_refused() {
    for key in [
        "sekrit\nkey-456",
        "sekrit\rkey-456",
        "sekrit\0key-456",
        "sekritkey-456\n",
        "sekrit\tkey-456",
        "sekrit key-456",
        "sekrit€key-456",
        "sekritékey-456",
        "sekrit\u{7f}key-456",
    ] {
        for e in [
            Client::new("http://tupl.test", Some(key)).unwrap_err(),
            tupl::blocking::Client::new("http://tupl.test", Some(key)).unwrap_err(),
        ] {
            assert_eq!(
                (e.code(), e.reason()),
                (Code::InvalidArgument, "invalid"),
                "{key:?}"
            );
            for p in [format!("{e}"), format!("{e:?}"), format!("{e:#?}")] {
                assert!(
                    !p.contains("sekrit") && !p.contains("key-456"),
                    "part of the key is printed: {p}"
                );
            }
        }
    }
}

fn micros(us: u64) -> SystemTime {
    UNIX_EPOCH + Duration::from_micros(us)
}

/// rel() as a reply carries it, with this expiresAt, or none for Value::Null.
fn rel_json(expires_at: Value) -> Value {
    let mut r = json!({"resource": {"type": "document", "id": "x"}, "relation": "owner", "subject": {"type": "user", "id": "a"}});
    if !expires_at.is_null() {
        r["expiresAt"] = expires_at;
    }
    r
}

/// A fake server that answers reads with rels and a schema write with rels
/// as an orphan sample.
fn serving(rels: Vec<Value>) -> Fake {
    fake(move |_, got| {
        json(
            200,
            if got.path.ends_with("/WriteSchema") {
                json!({"orphans": [{"reason": "r", "count": rels.len(), "sample": rels}]})
            } else {
                json!({"relationships": rels})
            },
        )
    })
}

/// An expiration goes out as RFC 3339 in UTC, with no trailing zeros, and
/// only on the relationships that have one.
#[test]
fn expirations_are_sent_only_when_set() {
    let f = fake(|_, _| json(200, json!({"writtenAt": "tok"})));
    for (kind, z) in both(&f.url, &opts()) {
        let before = f.count();
        z.grant(&[rel(), rel().until(micros(4_115_536_200_000_000))])
            .unwrap();
        z.write(&[
            create(&[rel().until(micros(4_136_846_706_700_000)), rel()]),
            touch(&[rel().until(micros(4_102_444_800_123_456))]),
        ])
        .unwrap();
        let sent: Vec<Value> = (before..f.count())
            .flat_map(|i| f.request(i).body["updates"].as_array().unwrap().clone())
            .map(|u| {
                let at = u["relationship"].get("expiresAt").cloned();
                json!([u["op"], at.unwrap_or(json!("unset"))])
            })
            .collect();
        assert_eq!(
            sent,
            vec![
                json!(["OP_TOUCH", "unset"]),
                json!(["OP_TOUCH", "2100-06-01T12:30:00Z"]),
                json!(["OP_CREATE", "2101-02-03T04:05:06.7Z"]),
                json!(["OP_CREATE", "unset"]),
                json!(["OP_TOUCH", "2100-01-01T00:00:00.123456Z"]),
            ],
            "{kind}"
        );
    }
}

/// A time the server can't keep exactly is refused before anything is
/// sent, never rounded: nanoseconds, at or before 1970, past the year 9999.
#[test]
fn expirations_the_server_cant_keep_are_refused() {
    let f = fake(|_, _| json(200, json!({"writtenAt": "tok"})));
    for t in [
        micros(4_102_444_800_123_456) + Duration::from_nanos(1),
        UNIX_EPOCH,
        UNIX_EPOCH - Duration::from_secs(1),
        micros(253_402_300_800_000_000),
    ] {
        for (kind, z) in both(&f.url, &opts()) {
            for e in [
                z.grant(&[rel().until(t)]).unwrap_err(),
                z.write(&[touch(&[rel()]), create(&[rel().until(t)])])
                    .unwrap_err(),
            ] {
                assert_eq!(
                    (e.code(), e.reason()),
                    (Code::InvalidArgument, "invalid"),
                    "{kind} {t:?}"
                );
            }
        }
    }
    assert_eq!(f.count(), 0);
}

/// A reply's expiresAt reads to the exact microsecond, in the forms RFC 3339
/// allows: an offset, and fractions with zeros past the microseconds. One
/// that is missing or null is none.
#[test]
fn expirations_are_read_to_the_microsecond() {
    let forms = [
        ("2100-01-01T00:00:00.123456Z", 4_102_444_800_123_456),
        ("2100-01-01T00:00:00.123456000Z", 4_102_444_800_123_456),
        ("2100-01-01T01:00:00.123456+01:00", 4_102_444_800_123_456),
        ("2101-02-03T04:05:06.700Z", 4_136_846_706_700_000),
        ("2100-06-01T12:30:00Z", 4_115_536_200_000_000),
    ];
    let mut rels: Vec<Value> = forms.iter().map(|(t, _)| rel_json(json!(t))).collect();
    rels.push(rel_json(Value::Null));
    let mut null = rel_json(Value::Null);
    null["expiresAt"] = Value::Null;
    rels.push(null);
    let mut want: Vec<Option<SystemTime>> = forms.iter().map(|(_, us)| Some(micros(*us))).collect();
    want.extend([None, None]);
    let f = serving(rels);
    for (kind, z) in both(&f.url, &opts()) {
        let read = z.read(&match_("document", "", "")).unwrap();
        let got: Vec<_> = read.iter().map(|r| r.expires_at).collect();
        assert_eq!(got, want, "{kind} read");
        let res = z
            .write_schema("definition user {}", SchemaOptions::default())
            .unwrap();
        let got: Vec<_> = res.orphans[0].sample.iter().map(|r| r.expires_at).collect();
        assert_eq!(got, want, "{kind} orphan sample");
        assert_eq!(
            read[0].to_string(),
            "document:x#owner@user:a[expiration:2100-01-01T00:00:00.123456Z]",
            "{kind}"
        );
        assert_eq!(read[5].to_string(), "document:x#owner@user:a", "{kind}");
    }
}

/// An expiresAt that isn't an RFC 3339 time the server could have kept is an
/// error, never a relationship that silently doesn't expire.
#[test]
fn malformed_expirations_are_errors() {
    for bad in [
        json!("soon"),
        json!(4_102_444_800i64),
        json!({"seconds": 4_102_444_800i64}),
        json!(true),
        json!(""),
        json!("2100-01-01T00:00:00.123456789Z"),
        json!("2100-01-01T00:00:60Z"),
        json!("2101-02-30T00:00:00Z"),
        json!("1970-01-01T00:00:00Z"),
        json!("2100-01-01 00:00:00Z"),
        json!("2100-01-01T00:00:00"),
    ] {
        let f = serving(vec![rel_json(Value::Null), rel_json(bad.clone())]);
        for (kind, z) in both(&f.url, &opts()) {
            let e = z.read(&match_("document", "", "")).unwrap_err();
            assert_eq!(e.code(), Code::Internal, "{kind} read {bad}: {e}");
            let e = z
                .write_schema("definition user {}", SchemaOptions::default())
                .unwrap_err();
            assert_eq!(e.code(), Code::Internal, "{kind} schema {bad}: {e}");
        }
    }
}

/// A JSON object as a context.
fn ctx(v: Value) -> Context {
    v.as_object().cloned().expect("a JSON object")
}

/// A context with keys out of order at every level, and the canonical text
/// of it: compact, its keys sorted at every level.
fn unsorted() -> (Context, &'static str) {
    (
        ctx(json!({"z": "last", "a": {"y": [true, {"d": "x", "c": null}], "b": "s"}})),
        r#"{"a":{"b":"s","y":[true,{"c":null,"d":"x"}]},"z":"last"}"#,
    )
}

/// A caveat goes out as its name, with its context only when one is stored,
/// on the relationships that have one, beside an expiration.
#[test]
fn caveats_are_sent_only_when_set() {
    let f = fake(|_, _| json(200, json!({"writtenAt": "tok"})));
    let base = json!({"resource": {"type": "document", "id": "x"}, "relation": "owner", "subject": {"type": "user", "id": "a"}});
    let with = |extra: Value| {
        let mut r = base.clone();
        r.as_object_mut().unwrap().extend(ctx(extra));
        r
    };
    let (deep, _) = unsorted();
    for (kind, z) in both(&f.url, &opts()) {
        let before = f.count();
        z.grant(&[
            rel(),
            rel().caveated("on_net", Context::new()),
            rel()
                .caveated("on_net", ctx(json!({"cidr": "10.0.0.0/8"})))
                .until(micros(4_102_444_800_000_000)),
        ])
        .unwrap();
        z.write(&[
            create(&[rel().caveated("deep", deep.clone())]),
            delete(&[rel()]),
        ])
        .unwrap();
        let sent: Vec<Value> = (before..f.count())
            .flat_map(|i| f.request(i).body["updates"].as_array().unwrap().clone())
            .map(|u| u["relationship"].clone())
            .collect();
        assert_eq!(
            sent,
            vec![
                base.clone(),
                with(json!({"caveat": {"name": "on_net"}})),
                with(json!({
                    "caveat": {"name": "on_net", "context": {"cidr": "10.0.0.0/8"}},
                    "expiresAt": "2100-01-01T00:00:00Z",
                })),
                with(json!({"caveat": {"name": "deep", "context": deep.clone()}})),
                base.clone(),
            ],
            "{kind}"
        );
    }
}

/// A context goes with a check, a decide, an explain, each item of a bulk
/// check, and both lookups, and only when it has a parameter.
#[test]
fn contexts_are_sent_only_when_set() {
    let f = fake(|_, req| {
        let yes = json!({"result": "RESULT_HAS_PERMISSION"});
        json(
            200,
            match req.body["items"].as_array() {
                Some(items) => json!({"results": vec![yes; items.len()]}),
                None => yes,
            },
        )
    });
    let (c, _) = unsorted();
    let ip = ctx(json!({"user_ip": "10.1.2.3"}));
    for (kind, z) in both(&f.url, &opts()) {
        let before = f.count();
        z.check(&alice_edits().with(c.clone())).unwrap();
        z.check(&alice_edits()).unwrap();
        z.decide(&alice_edits().with(ip.clone())).unwrap();
        z.decide(&alice_edits().with(Context::new())).unwrap();
        z.explain(&alice_edits().with(ip.clone())).unwrap();
        z.check_all(&[
            alice_edits().with(ip.clone()),
            alice_edits(),
            alice_edits().with(c.clone()),
        ])
        .unwrap();
        z.lookup(&user("alice").can("view").all("document").with(ip.clone()))
            .unwrap();
        z.lookup(&user("alice").can("view").all("document"))
            .unwrap();
        z.lookup_subjects(
            &subjects("user")
                .can("view")
                .on("document", "readme")
                .with(c.clone()),
        )
        .unwrap();
        z.lookup_subjects(&subjects("user").can("view").on("document", "readme"))
            .unwrap();
        let context = |b: &Value| b.get("context").cloned().unwrap_or(json!("unset"));
        let sent: Vec<Value> = (before..f.count())
            .map(|i| {
                let b = f.request(i).body;
                match b["items"].as_array() {
                    Some(items) => Value::Array(items.iter().map(context).collect()),
                    None => context(&b),
                }
            })
            .collect();
        let (c, ip) = (Value::Object(c.clone()), Value::Object(ip.clone()));
        assert_eq!(
            sent,
            vec![
                c.clone(),
                json!("unset"),
                ip.clone(),
                json!("unset"),
                ip.clone(),
                json!([ip, "unset", c]),
                ip.clone(),
                json!("unset"),
                c.clone(),
                json!("unset"),
            ],
            "{kind}"
        );
    }
}

/// A reply's caveat reads back with its name and its context, in a read and
/// in an orphan sample; one that is missing or null is none. Display writes
/// it before the expiration, its context compact with its keys sorted at
/// every level.
#[test]
fn caveats_are_read_back() {
    let (deep, text) = unsorted();
    let caveated = |caveat: Value| {
        let mut r = rel_json(Value::Null);
        r["caveat"] = caveat;
        r
    };
    let mut expiring = caveated(json!({"name": "on_net", "context": {"cidr": "10.0.0.0/8"}}));
    expiring["expiresAt"] = json!("2100-01-01T00:00:00Z");
    let rels = vec![
        caveated(json!({"name": "on_net"})),
        caveated(json!({"name": "on_net", "context": null})),
        caveated(json!({"name": "deep", "context": deep.clone()})),
        expiring,
        caveated(Value::Null),
        rel_json(Value::Null),
    ];
    let want = vec![
        rel().caveated("on_net", Context::new()),
        rel().caveated("on_net", Context::new()),
        rel().caveated("deep", deep.clone()),
        rel()
            .caveated("on_net", ctx(json!({"cidr": "10.0.0.0/8"})))
            .until(micros(4_102_444_800_000_000)),
        rel(),
        rel(),
    ];
    let shown = vec![
        "document:x#owner@user:a[on_net]".to_string(),
        "document:x#owner@user:a[on_net]".to_string(),
        format!("document:x#owner@user:a[deep:{text}]"),
        r#"document:x#owner@user:a[on_net:{"cidr":"10.0.0.0/8"}][expiration:2100-01-01T00:00:00Z]"#
            .to_string(),
        "document:x#owner@user:a".to_string(),
        "document:x#owner@user:a".to_string(),
    ];
    let f = serving(rels);
    for (kind, z) in both(&f.url, &opts()) {
        let read = z.read(&match_("document", "", "")).unwrap();
        assert_eq!(read, want, "{kind} read");
        let got: Vec<String> = read.iter().map(|r| r.to_string()).collect();
        assert_eq!(got, shown, "{kind} read, displayed");
        let res = z
            .write_schema("definition user {}", SchemaOptions::default())
            .unwrap();
        assert_eq!(res.orphans[0].sample, want, "{kind} orphan sample");
    }
}

/// A caveat that isn't a name with an optional object context is an error,
/// never a relationship that silently holds without its condition.
#[test]
fn malformed_caveats_are_errors() {
    for bad in [
        json!("on_net"),
        json!(true),
        json!(["on_net"]),
        json!({}),
        json!({"name": ""}),
        json!({"name": 7}),
        json!({"context": {"cidr": "10.0.0.0/8"}}),
        json!({"name": "on_net", "context": "{\"cidr\":\"10.0.0.0/8\"}"}),
        json!({"name": "on_net", "context": ["10.0.0.0/8"]}),
    ] {
        let mut r = rel_json(Value::Null);
        r["caveat"] = bad.clone();
        let f = serving(vec![rel_json(Value::Null), r]);
        for (kind, z) in both(&f.url, &opts()) {
            let e = z.read(&match_("document", "", "")).unwrap_err();
            assert_eq!(e.code(), Code::Internal, "{kind} read {bad}: {e}");
            let e = z
                .write_schema("definition user {}", SchemaOptions::default())
                .unwrap_err();
            assert_eq!(e.code(), Code::Internal, "{kind} schema {bad}: {e}");
        }
    }
}

/// decide tells a conditional answer from a denial, with the parameters it
/// lacks (none when missingContext is absent). check, explain and check_all
/// read it as a denial, whatever allowed says.
#[test]
fn conditional_answers_are_not_allowed() {
    for (reply, want) in [
        (
            json!({"result": "RESULT_CONDITIONAL", "allowed": true, "missingContext": ["cidr", "user_ip"]}),
            Decision::Conditional {
                missing: vec!["cidr".into(), "user_ip".into()],
            },
        ),
        (
            json!({"result": "RESULT_CONDITIONAL", "missingContext": ["user_ip"]}),
            Decision::Conditional {
                missing: vec!["user_ip".into()],
            },
        ),
        (
            json!({"result": "RESULT_CONDITIONAL", "allowed": true}),
            Decision::Conditional { missing: vec![] },
        ),
        (
            json!({"result": "RESULT_NO_PERMISSION", "missingContext": ["user_ip"]}),
            Decision::Denied,
        ),
        (
            json!({"result": "RESULT_SURPRISE", "allowed": true}),
            Decision::Denied,
        ),
        (
            json!({"result": "RESULT_HAS_PERMISSION"}),
            Decision::Allowed,
        ),
    ] {
        let r = reply.clone();
        let f = fake(move |_, req| {
            json(
                200,
                if req.path.ends_with("/BulkCheck") {
                    json!({"results": [r, r]})
                } else {
                    r.clone()
                },
            )
        });
        let allowed = want == Decision::Allowed;
        for (kind, z) in both(&f.url, &opts()) {
            assert_eq!(
                z.decide(&alice_edits()).unwrap(),
                want,
                "{kind} decide {reply}"
            );
            assert_eq!(
                z.check(&alice_edits()).unwrap(),
                allowed,
                "{kind} check {reply}"
            );
            assert_eq!(
                z.explain(&alice_edits()).unwrap().0,
                allowed,
                "{kind} explain {reply}"
            );
            assert_eq!(
                z.check_all(&[alice_edits(), alice_edits()]).unwrap(),
                vec![allowed, allowed],
                "{kind} check_all {reply}"
            );
        }
    }
}

/// An explanation node's conditional flag reads at every level; a missing
/// one is false.
#[test]
fn explanations_mark_what_is_conditional() {
    let f = fake(|_, _| {
        json(
            200,
            json!({"result": "RESULT_CONDITIONAL", "missingContext": ["user_ip"], "explanation": {
                "kind": "union", "conditional": true, "children": [
                    {"kind": "relationship", "relationship": "document:x#owner@user:a"},
                    {"kind": "relation", "conditional": false, "children": [
                        {"kind": "caveat", "conditional": true, "note": "lacks user_ip"},
                    ]},
                ],
            }}),
        )
    });
    for (kind, z) in both(&f.url, &opts()) {
        let (allowed, e) = z.explain(&alice_edits()).unwrap();
        assert!(!allowed, "{kind}");
        let e = e.expect("an explanation");
        let flags = (
            e.conditional,
            e.children[0].conditional,
            e.children[1].conditional,
            e.children[1].children[0].conditional,
        );
        assert_eq!(flags, (true, false, false, true), "{kind}");
        assert_eq!(e.children[1].children[0].note, "lacks user_ip", "{kind}");
    }
}
