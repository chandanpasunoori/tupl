//! The HTTP stack's own logs, at TRACE, never show the key. In its own test
//! binary, because it installs the global logger.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::io::Write;
use std::sync::{Arc, Mutex};

use common::*;
use serde_json::json;
use tupl::*;

const KEY: &str = "tupl_THISKEYMUSTNEVERBEPRINTED";

#[derive(Clone)]
struct Buf(Arc<Mutex<Vec<u8>>>);

impl Write for Buf {
    fn write(&mut self, b: &[u8]) -> std::io::Result<usize> {
        self.0.lock().unwrap().extend_from_slice(b);
        Ok(b.len())
    }
    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

#[test]
fn trace_logs_never_show_the_key() {
    let buf = Buf(Arc::new(Mutex::new(Vec::new())));
    let w = buf.clone();
    // Records from the log crate go to tracing too, so both are caught.
    tracing_log::LogTracer::init().unwrap();
    let sub = tracing_subscriber::fmt()
        .with_max_level(tracing::Level::TRACE)
        .with_writer(move || w.clone())
        .with_ansi(false)
        .finish();
    tracing::subscriber::set_global_default(sub).unwrap();

    let f = fake(|_, req| {
        if req.path.ends_with("/WriteSchema") {
            json(401, json!({"code": "unauthenticated", "message": "no"}))
        } else {
            json(
                200,
                json!({"result": "RESULT_HAS_PERMISSION", "writtenAt": "t"}),
            )
        }
    });
    for (_, z) in both(
        &f.url,
        &Opts {
            key: Some(KEY.into()),
            ..Opts::default()
        },
    ) {
        z.grant(&[user("a").as_("owner").on("document", "x")])
            .unwrap();
        assert!(z.check(&user("a").can("view").on("document", "x")).unwrap());
        z.write_schema("definition user {}", SchemaOptions::default())
            .unwrap_err();
    }
    let logs = String::from_utf8_lossy(&buf.0.lock().unwrap()).to_string();
    // Nothing logged would prove nothing.
    let lines = logs
        .lines()
        .filter(|l| l.contains("reqwest") || l.contains("hyper"))
        .count();
    assert!(lines > 0, "the HTTP stack logged nothing at TRACE:\n{logs}");
    assert!(
        !logs.contains("THISKEY") && !logs.contains("Bearer"),
        "the key is in the logs:\n{logs}"
    );
    // And the key was sent.
    assert_eq!(
        f.request(0).header("authorization"),
        Some(format!("Bearer {KEY}").as_str())
    );
}
