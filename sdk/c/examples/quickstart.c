/* Write a schema, grant, check and look up. Run it against a server:
 *
 *     ZBAR_URL=http://localhost:8080 ZBAR_KEY=zbar_... build/quickstart
 */
#include <stdio.h>
#include <stdlib.h>

#include "zbar.h"

static int fail(const zbar_error *err) {
    fprintf(stderr, "%s: %s\n", zbar_code_name(err->code), err->message);
    return 1;
}

int main(void) {
    const char *url = getenv("ZBAR_URL") ? getenv("ZBAR_URL") : "http://localhost:8080";
    zbar_error err;
    zbar_client *z = zbar_client_new(url, getenv("ZBAR_KEY"), NULL, &err);
    if (!z) {
        return fail(&err);
    }
    zbar_schema_result *res;
    if (zbar_write_schema(z, NULL,
                          "definition user {}\n\n"
                          "definition document {\n"
                          "  relation editor: user\n"
                          "  relation viewer: user\n"
                          "  permission edit = editor\n"
                          "  permission view = viewer + edit\n"
                          "}\n",
                          false, false, &res, &err) != ZBAR_OK) {
        zbar_client_free(z);
        return fail(&err);
    }
    zbar_schema_result_free(res);
    zbar_relationship rels[] = {
        {{"document", "readme"}, "editor", {"user", "alice", NULL}},
        {{"document", "readme"}, "viewer", {"user", "bob", NULL}},
    };
    zbar_token tok;
    if (zbar_grant(z, NULL, rels, 2, &tok, &err) != ZBAR_OK) {
        zbar_client_free(z);
        return fail(&err);
    }
    /* Read at least as fresh as the grant, so the check sees it. */
    zbar_call fresh = {ZBAR_AT_LEAST, tok.s, 0};
    const char *who[] = {"alice", "bob", "carol"};
    for (int i = 0; i < 3; i++) {
        zbar_check_request req = {{"document", "readme"}, "edit", {"user", who[i], NULL}};
        bool allowed;
        if (zbar_check(z, &fresh, &req, &allowed, &err) != ZBAR_OK) {
            zbar_client_free(z);
            return fail(&err);
        }
        printf("%s can edit readme: %s\n", who[i], allowed ? "true" : "false");
    }
    zbar_lookup_request lr = {"document", "view", {"user", "bob", NULL}};
    zbar_iter *it = zbar_lookup(z, &fresh, &lr);
    const char *id;
    zbar_code c;
    while ((c = zbar_next(it, &id, &err)) == ZBAR_OK && id) {
        printf("bob can view document:%s\n", id);
    }
    zbar_iter_free(it);
    zbar_client_free(z);
    return c == ZBAR_OK ? 0 : fail(&err);
}
