//! Write a schema, grant, check and look up. Run it against a server:
//!
//!     TUPL_URL=http://localhost:8080 TUPL_KEY=tupl_... cargo run --example quickstart

use std::pin::pin;

use tupl::{Client, Consistency, SchemaOptions, user};

#[tokio::main]
async fn main() -> tupl::Result<()> {
    let url = std::env::var("TUPL_URL").unwrap_or_else(|_| "http://localhost:8080".into());
    let z = Client::new(&url, std::env::var("TUPL_KEY").ok().as_deref())?;
    z.write_schema(
        "definition user {}

definition document {
  relation editor: user
  relation viewer: user
  permission edit = editor
  permission view = viewer + edit
}
",
        SchemaOptions::default(),
    )
    .await?;
    let tok = z
        .grant(&[
            user("alice").as_("editor").on("document", "readme"),
            user("bob").as_("viewer").on("document", "readme"),
        ])
        .await?;
    // Read at least as fresh as the grant, so the check sees it.
    let fresh = z.using(Consistency::at_least(&tok));
    for who in ["alice", "bob", "carol"] {
        println!(
            "{who} can edit readme: {}",
            fresh
                .check(&user(who).can("edit").on("document", "readme"))
                .await?
        );
    }
    let lookup = fresh.lookup(&user("bob").can("view").all("document"));
    let mut ids = pin!(lookup);
    while let Some(id) =
        std::future::poll_fn(|cx| futures_core::Stream::poll_next(ids.as_mut(), cx)).await
    {
        println!("bob can view document:{}", id?);
    }
    Ok(())
}
