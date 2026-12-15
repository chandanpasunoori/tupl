// Write a schema, grant, check and look up. Run it against a server:
//   TUPL_URL=http://localhost:8080 TUPL_KEY=tupl_... node examples/quickstart.ts
import { Client, atLeast, user } from "tupl-client";

const z = new Client({ url: process.env.TUPL_URL ?? "http://localhost:8080", key: process.env.TUPL_KEY });

await z.writeSchema(`
definition user {}

definition document {
  relation editor: user
  relation viewer: user
  permission edit = editor
  permission view = viewer + edit
}
`);

const tok = await z.grant(
  user("alice").as("editor").on("document", "readme"),
  user("bob").as("viewer").on("document", "readme"),
);

// Read at least as fresh as the grant, so the check sees it.
const fresh = z.using(atLeast(tok));
for (const who of ["alice", "bob", "carol"]) {
  console.log(`${who} can edit readme: ${await fresh.check(user(who).can("edit").on("document", "readme"))}`);
}
for await (const id of fresh.lookup(user("bob").can("view").all("document"))) {
  console.log(`bob can view document:${id}`);
}
