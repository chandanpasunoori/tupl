// Write a schema, grant, check and look up. Run it against a server:
//
//     ZBAR_URL=http://localhost:8080 ZBAR_KEY=zbar_... build/quickstart
#include <cstdio>
#include <cstdlib>
#include <string>

#include "zbar.hpp"

int main() {
    try {
        const char* url = std::getenv("ZBAR_URL");
        zbar::Client z(url ? url : "http://localhost:8080", std::getenv("ZBAR_KEY"));
        z.write_schema("definition user {}\n\n"
                       "definition document {\n"
                       "  relation editor: user\n"
                       "  relation viewer: user\n"
                       "  permission edit = editor\n"
                       "  permission view = viewer + edit\n"
                       "}\n");
        zbar::Token tok = z.grant({
            zbar::user("alice").as("editor").on("document", "readme"),
            zbar::user("bob").as("viewer").on("document", "readme"),
        });
        // Read at least as fresh as the grant, so the check sees it.
        zbar::Client fresh = z.using_(zbar::at_least(tok));
        for (const char* who : {"alice", "bob", "carol"}) {
            bool ok = fresh.check(zbar::user(who).can("edit").on("document", "readme"));
            std::printf("%s can edit readme: %s\n", who, ok ? "true" : "false");
        }
        for (const std::string& id : fresh.lookup(zbar::user("bob").can("view").all("document"))) {
            std::printf("bob can view document:%s\n", id.c_str());
        }
    } catch (const zbar::Error& e) {
        std::fprintf(stderr, "%s: %s\n", std::string(zbar::name(e.code())).c_str(), e.what());
        return 1;
    }
}
