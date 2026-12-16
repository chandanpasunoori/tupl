/* Write a schema, grant, check and look up. Run it against a server:
 *
 *     TUPL_URL=http://localhost:8080 TUPL_KEY=tupl_... build/quickstart
 */
#include <stdio.h>
#include <stdlib.h>

#include "tupl.h"

static int fail(const tupl_error *err) {
    fprintf(stderr, "%s: %s\n", tupl_code_name(err->code), err->message);
    return 1;
}

int main(void) {
    const char *url = getenv("TUPL_URL") ? getenv("TUPL_URL") : "http://localhost:8080";
    tupl_error err;
    tupl_client *z = tupl_client_new(url, getenv("TUPL_KEY"), NULL, &err);
    if (!z) {
        return fail(&err);
    }
    tupl_schema_result *res;
    if (tupl_write_schema(z, NULL,
                          "definition user {}\n\n"
                          "definition document {\n"
                          "  relation editor: user\n"
                          "  relation viewer: user\n"
                          "  permission edit = editor\n"
                          "  permission view = viewer + edit\n"
                          "}\n",
                          false, false, &res, &err) != TUPL_OK) {
        tupl_client_free(z);
        return fail(&err);
    }
    tupl_schema_result_free(res);
    tupl_relationship rels[] = {
        {{"document", "readme"}, "editor", {"user", "alice", NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT},
        {{"document", "readme"}, "viewer", {"user", "bob", NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT},
    };
    tupl_token tok;
    if (tupl_grant(z, NULL, rels, 2, &tok, &err) != TUPL_OK) {
        tupl_client_free(z);
        return fail(&err);
    }
    /* Read at least as fresh as the grant, so the check sees it. */
    tupl_call fresh = {TUPL_AT_LEAST, tok.s, 0};
    const char *who[] = {"alice", "bob", "carol"};
    for (int i = 0; i < 3; i++) {
        tupl_check_request req = {{"document", "readme"}, "edit", {"user", who[i], NULL}, TUPL_LEGACY_NONE, TUPL_NO_CONTEXT};
        bool allowed;
        if (tupl_check(z, &fresh, &req, &allowed, &err) != TUPL_OK) {
            tupl_client_free(z);
            return fail(&err);
        }
        printf("%s can edit readme: %s\n", who[i], allowed ? "true" : "false");
    }
    tupl_lookup_request lr = {"document", "view", {"user", "bob", NULL}, TUPL_NO_CONTEXT};
    tupl_iter *it = tupl_lookup(z, &fresh, &lr);
    const char *id;
    tupl_code c;
    while ((c = tupl_next(it, &id, &err)) == TUPL_OK && id) {
        printf("bob can view document:%s\n", id);
    }
    tupl_iter_free(it);
    tupl_client_free(z);
    return c == TUPL_OK ? 0 : fail(&err);
}
