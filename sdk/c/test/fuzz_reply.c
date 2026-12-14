/* Fuzzes how the client reads replies: the decoder, and every call that
 * reads a message, through a transport that answers with the input.
 *
 * Input: a status byte, a Content-Type byte, an op byte, a flags byte, then
 * the body. */
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "../src/internal.h"

typedef struct input {
    long status;
    const char *content_type;
    const char *reason;
    const char *body;
    size_t len;
    int calls;
} input;

static const long statuses[] = {200, 200, 200, 200, 200, 200, 400, 401, 403, 404, 409, 418, 429, 500, 503, 201};
static const char *const types[] = {"application/json", "application/json", NULL, "text/html", "application/json; charset=utf-8",
                                    "application/jsonx", "APPLICATION/JSON", ""};

/* Answers every request with the input, and fails after a few. (A backstop:
 * a reply that sends back its cursor already ends a read on its second
 * page.) */
static bool transport(void *arg, const char *path, const char *request, zbar__reply *r) {
    (void)path;
    (void)request;
    input *in = arg;
    if (++in->calls > 6) {
        return false;
    }
    r->status = in->status;
    r->content_type = in->content_type;
    r->reason = in->reason;
    r->body = in->body;
    r->len = in->len;
    return true;
}

static void drain(zbar_iter *it) {
    const char *item;
    zbar_error err;
    for (int i = 0; i < 1000 && zbar_next(it, &item, &err) == ZBAR_OK && item; i++) {
    }
    zbar_iter_free(it);
}

int LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) {
    if (size < 4) {
        return 0;
    }
    /* The body in a buffer of its own size, so ASan sees any read past it. */
    size_t len = size - 4;
    char *body = malloc(len ? len : 1);
    memcpy(body, data + 4, len);
    input in = {statuses[data[0] % 16], types[data[1] % 8], data[3] & 1 ? "schema_changed" : NULL, body, len, 0};

    cJSON *m = NULL;
    zbar_error err;
    zbar__decode(in.status, in.content_type, in.reason, NULL, body, len, &m, &err);
    cJSON_Delete(m);

    zbar_options o = {0, 0, 1};
    zbar_client *z = zbar_client_new("http://fuzz.test", "k", &o, &err);
    if (!z) {
        abort();
    }
    zbar__set_transport(z, transport, &in);
    zbar_check_request req = {{"document", "readme"}, "edit", {"user", "alice", NULL}};
    zbar_check_request reqs[3] = {req, req, req};
    zbar_relationship rel = {{"document", "readme"}, "editor", {"user", "bob", NULL}};
    bool allowed[3];
    zbar_token tok;
    char *text = NULL;
    zbar_explanation *e = NULL;
    zbar_tree *tree = NULL;
    zbar_schema_result *res = NULL;
    switch (data[2] % 10) {
    case 0:
        zbar_check(z, NULL, &req, allowed, &err);
        break;
    case 1:
        zbar_check_all(z, NULL, reqs, (size_t)(data[3] >> 1) % 4, allowed, &err);
        break;
    case 2:
        zbar_explain(z, NULL, &req, allowed, &e, &err);
        break;
    case 3:
        zbar_grant(z, NULL, &rel, 1, &tok, &err);
        break;
    case 4:
        zbar_write_schema(z, NULL, "definition user {}", false, false, &res, &err);
        break;
    case 5:
        zbar_read_schema(z, NULL, &text, &tok, &err);
        break;
    case 6:
        zbar_expand(z, NULL, "document", "readme", "view", &tree, &err);
        break;
    case 7: {
        zbar_filter f = {"document", NULL, NULL, NULL};
        drain(zbar_read(z, NULL, &f));
        break;
    }
    case 8: {
        zbar_lookup_request lr = {"document", "view", {"user", "alice", NULL}};
        drain(zbar_lookup(z, NULL, &lr));
        break;
    }
    case 9: {
        zbar_subjects_request sr = {{"document", "readme"}, "view", "user"};
        drain(zbar_lookup_subjects(z, NULL, &sr));
        break;
    }
    }
    zbar_free(text);
    zbar_explanation_free(e);
    zbar_tree_free(tree);
    zbar_schema_result_free(res);
    zbar_client_free(z);
    free(body);
    return 0;
}
