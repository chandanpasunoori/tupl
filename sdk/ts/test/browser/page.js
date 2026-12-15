// The page browser.test.ts opens: the quickstart's steps, run by the client
// in the browser, against the tupl that config.json names. It sends what they
// print, or the error that stopped them, back to the server it came from.
import { Client, atLeast, user } from "./tupl.js";

const config = await (await fetch("./config.json")).json();
const out = [];
let error = null;
try {
  const z = new Client({ url: config.url, key: config.key });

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

  const fresh = z.using(atLeast(tok));
  for (const who of ["alice", "bob", "carol"]) {
    out.push(`${who} can edit readme: ${await fresh.check(user(who).can("edit").on("document", "readme"))}\n`);
  }
  for await (const id of fresh.lookup(user("bob").can("view").all("document"))) {
    out.push(`bob can view document:${id}\n`);
  }
} catch (e) {
  error = { code: e && typeof e.code === "string" ? e.code : "", message: String(e) };
}
await fetch("./result", { method: "POST", body: JSON.stringify({ out: out.join(""), error }) });
