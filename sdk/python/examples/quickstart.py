"""Write a schema, grant, check and look up. Run it against a server:

TUPL_URL=http://localhost:8080 TUPL_KEY=tupl_... uv run python examples/quickstart.py
"""

import os

from tupl import Client, at_least, user

with Client(os.environ.get("TUPL_URL", "http://localhost:8080"), key=os.environ.get("TUPL_KEY")) as z:
    z.write_schema("""
definition user {}

definition document {
  relation editor: user
  relation viewer: user
  permission edit = editor
  permission view = viewer + edit
}
""")
    tok = z.grant(
        user("alice").as_("editor").on("document", "readme"),
        user("bob").as_("viewer").on("document", "readme"),
    )
    # Read at least as fresh as the grant, so the check sees it.
    fresh = z.using(at_least(tok))
    for who in ("alice", "bob", "carol"):
        print(f"{who} can edit readme: {fresh.check(user(who).can('edit').on('document', 'readme'))}")
    for id in fresh.lookup(user("bob").can("view").all("document")):
        print(f"bob can view document:{id}")
