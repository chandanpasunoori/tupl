package io.github.chandanpasunoori.tupl.examples;

import static io.github.chandanpasunoori.tupl.Tupl.*;

import io.github.chandanpasunoori.tupl.Client;

/** Write a schema, grant, check and look up, against the server in TUPL_URL with the key in TUPL_KEY. The tests run it. */
public final class Quickstart {
    private Quickstart() {}

    public static void main(String[] args) {
        String url = System.getenv().getOrDefault("TUPL_URL", "http://localhost:8080");
        try (Client z = Client.create(url, System.getenv("TUPL_KEY"))) {
            z.writeSchema("""
                    definition user {}

                    definition document {
                      relation editor: user
                      relation viewer: user
                      permission edit = editor
                      permission view = viewer + edit
                    }
                    """, SchemaOptions.NONE);
            String tok = z.grant(user("alice").as("editor").on("document", "readme"), user("bob").as("viewer").on("document", "readme"));
            // Read at least as fresh as the grant, so the check sees it.
            Client fresh = z.using(atLeast(tok));
            for (String who : new String[] {"alice", "bob", "carol"}) {
                System.out.println(who + " can edit readme: " + fresh.check(user(who).can("edit").on("document", "readme")));
            }
            fresh.lookup(user("bob").can("view").all("document")).forEach(id -> System.out.println("bob can view document:" + id));
        }
    }
}
