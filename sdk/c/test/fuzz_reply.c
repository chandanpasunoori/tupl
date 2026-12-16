/* Fuzzes how the client reads replies: the decoder, and every call that
 * reads a message, through a transport that answers with the input.
 *
 * Input: a status byte, a Content-Type byte, an op byte, a flags byte, then
 * the body. The requests carry caveats' contexts, and the write a caveat. */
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
static bool transport(void *arg, const char *path, const char *request, tupl__reply *r) {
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

static void drain(tupl_iter *it) {
    const char *item;
    tupl_error err;
    for (int i = 0; i < 1000 && tupl_next(it, &item, &err) == TUPL_OK && item; i++) {
    }
    tupl_iter_free(it);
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
    tupl_error err;
    tupl__decode(in.status, in.content_type, in.reason, NULL, body, len, &m, &err);
    cJSON_Delete(m);

    tupl_options o = {0, 0, 1};
    tupl_client *z = tupl_client_new("http://fuzz.test", "k", &o, &err);
    if (!z) {
        abort();
    }
    tupl__set_transport(z, transport, &in);
    const char *context = "{\"user_ip\":\"10.1.2.3\"}";
    tupl_check_request req = {{"document", "readme"}, "edit", {"user", "alice", NULL}, TUPL_LEGACY_NONE, context};
    tupl_check_request reqs[3] = {req, req, req};
    tupl_relationship rel = {{"document", "readme"}, "editor", {"user", "bob", NULL}, TUPL_NO_EXPIRATION, {"on_net", "{\"cidr\":\"10.0.0.0/8\"}"}};
    bool allowed[3];
    tupl_token tok;
    char *text = NULL;
    tupl_explanation *e = NULL;
    tupl_tree *tree = NULL;
    tupl_schema_result *res = NULL;
    tupl_decision *d = NULL;
    switch (data[2] % 11) {
    case 0:
        tupl_check(z, NULL, &req, allowed, &err);
        break;
    case 1:
        tupl_check_all(z, NULL, reqs, (size_t)(data[3] >> 1) % 4, allowed, &err);
        break;
    case 2:
        tupl_explain(z, NULL, &req, allowed, &e, &err);
        break;
    case 3:
        tupl_grant(z, NULL, &rel, 1, &tok, &err);
        break;
    case 4:
        tupl_write_schema(z, NULL, "definition user {}", false, false, &res, &err);
        break;
    case 5:
        tupl_read_schema(z, NULL, &text, &tok, &err);
        break;
    case 6:
        tupl_expand(z, NULL, "document", "readme", "view", &tree, &err);
        break;
    case 7: {
        tupl_filter f = {"document", NULL, NULL, NULL};
        drain(tupl_read(z, NULL, &f));
        break;
    }
    case 8: {
        tupl_lookup_request lr = {"document", "view", {"user", "alice", NULL}, context};
        drain(tupl_lookup(z, NULL, &lr));
        break;
    }
    case 9: {
        tupl_subjects_request sr = {{"document", "readme"}, "view", "user", context};
        drain(tupl_lookup_subjects(z, NULL, &sr));
        break;
    }
    case 10:
        tupl_decide(z, NULL, &req, &d, &err);
        break;
    }
    tupl_free(text);
    tupl_explanation_free(e);
    tupl_tree_free(tree);
    tupl_schema_result_free(res);
    tupl_decision_free(d);
    tupl_client_free(z);
    free(body);
    return 0;
}
