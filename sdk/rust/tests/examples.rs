//! The examples run against a real server, so they can't rot. cargo test
//! builds them first.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod common;

use std::process::Command;

#[test]
fn quickstart() {
    let s = common::start(&[]);
    // cargo test builds the example; where it lands depends on the cargo
    // version, so look up from this test's own binary.
    let exe = std::env::current_exe().unwrap();
    let bin = exe
        .ancestors()
        .map(|d| d.join("examples").join("quickstart"))
        .find(|p| p.is_file())
        .expect("the quickstart example, built by cargo test");
    let out = Command::new(&bin)
        .env("ZBAR_URL", &s.url)
        .env("ZBAR_KEY", &s.keys["admin"])
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    assert_eq!(
        String::from_utf8_lossy(&out.stdout),
        "alice can edit readme: true\nbob can edit readme: false\ncarol can edit readme: false\nbob can view document:readme\n"
    );
    s.stop();
}
