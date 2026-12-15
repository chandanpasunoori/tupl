// Write a schema, grant, check and look up. Run it against a server:
//
//     TUPL_URL=http://localhost:8080 TUPL_KEY=tupl_... build/quickstart
#include <cstdio>
#include <cstdlib>
#include <string>

#include "tupl.hpp"

int main() {
    try {
        const char* url = std::getenv("TUPL_URL");
        tupl::Client z(url ? url : "http://localhost:8080", std::getenv("TUPL_KEY"));
        z.write_schema("definition user {}\n\n"
                       "definition document {\n"
                       "  relation editor: user\n"
                       "  relation viewer: user\n"
                       "  permission edit = editor\n"
                       "  permission view = viewer + edit\n"
                       "}\n");
        tupl::Token tok = z.grant({
            tupl::user("alice").as("editor").on("document", "readme"),
            tupl::user("bob").as("viewer").on("document", "readme"),
        });
        // Read at least as fresh as the grant, so the check sees it.
        tupl::Client fresh = z.using_(tupl::at_least(tok));
        for (const char* who : {"alice", "bob", "carol"}) {
            bool ok = fresh.check(tupl::user(who).can("edit").on("document", "readme"));
            std::printf("%s can edit readme: %s\n", who, ok ? "true" : "false");
        }
        for (const std::string& id : fresh.lookup(tupl::user("bob").can("view").all("document"))) {
            std::printf("bob can view document:%s\n", id.c_str());
        }
    } catch (const tupl::Error& e) {
        std::fprintf(stderr, "%s: %s\n", std::string(tupl::name(e.code())).c_str(), e.what());
        return 1;
    }
}
