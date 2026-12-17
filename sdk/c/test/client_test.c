#define _DARWIN_C_SOURCE

#include <arpa/inet.h>
#include <curl/curl.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

#include "../src/internal.h"
#include "fakeserver.h"

static int failures;
static const char *current;

#define CHECK(cond, ...)                                                                                                       \
    do {                                                                                                                       \
        if (!(cond)) {                                                                                                         \
            failures++;                                                                                                        \
            fprintf(stderr, "%s:%d: %s: %s: ", __FILE__, __LINE__, current, #cond);                                            \
            fprintf(stderr, __VA_ARGS__);                                                                                      \
            fputc('\n', stderr);                                                                                               \
        }                                                                                                                      \
    } while (0)

static const tupl_options fast = {0, 0, 1};

static const tupl_check_request ALICE_EDITS = {{"document", "readme"}, "edit", {"user", "alice", NULL}, TUPL_LEGACY_NONE, TUPL_NO_CONTEXT};
static const tupl_relationship BOB_EDITS = {{"document", "readme"}, "editor", {"user", "bob", NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT};

static tupl_client *client(fakeserver *s, const char *key) {
    tupl_error err;
    tupl_client *z = tupl_client_new(fs_url(s), key, &fast, &err);
    CHECK(z, "%s", err.message);
    return z;
}

static bool same_json(const char *got, const char *want) {
    cJSON *a = cJSON_Parse(got), *b = cJSON_Parse(want);
    bool same = a && b && cJSON_Compare(a, b, true);
    cJSON_Delete(a);
    cJSON_Delete(b);
    return same;
}

/* Handlers. */

static void reply_json(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    r->body = arg;
}

static void reply_json_keep(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    r->body = arg;
    r->keep_alive = true;
}

static void hang(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    (void)arg;
    r->hang = true;
}

static void hang_up(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    (void)arg;
    r->hang_up = true;
}

static void count_attempts(void *curl, void *arg) {
    (void)curl;
    (*(int *)arg)++;
}

/* The tests. */

static void test_libcurl_needs_async_dns_and_thread_safety(void) {
    long both = CURL_VERSION_ASYNCHDNS | CURL_VERSION_THREADSAFE;
    CHECK(tupl__usable(both, 0x075700), "a libcurl 7.87.0 with both is usable");
    CHECK(!tupl__usable(both, 0x075600), "a libcurl before 7.87.0, without CURLOPT_QUICK_EXIT, isn't");
    CHECK(!tupl__usable(CURL_VERSION_THREADSAFE, 0x080701), "a libcurl without an asynchronous resolver isn't");
    CHECK(!tupl__usable(CURL_VERSION_ASYNCHDNS, 0x080701), "a libcurl that isn't thread-safe isn't");
    curl_version_info_data *v = curl_version_info(CURLVERSION_NOW);
    CHECK(tupl__usable(v->features, v->version_num), "this system's libcurl %s is usable", v->version);
}

static void test_bad_urls(void) {
    const char *urls[] = {"localhost:8080",        "not a url",           "ftp://x",
                          "",                      "http://",             "http://127.0.0.1:1?x=1",
                          "http://127.0.0.1:1#a",  "http://127.0.0.1:1/p?", "http:/x",
                          "http:x",                "http://a b",          "http://a\n",
                          NULL,                    "http://zuser:zpass-123@127.0.0.1:1", "http://zuser@127.0.0.1:1",
                          "http://@127.0.0.1:1",   "HTTPS://zuser:zpass-123@127.0.0.1:1/p?x"};
    for (size_t i = 0; i < sizeof urls / sizeof urls[0]; i++) {
        tupl_error err;
        tupl_client *z = tupl_client_new(urls[i], NULL, NULL, &err);
        CHECK(!z, "%s was taken", urls[i] ? urls[i] : "NULL");
        CHECK(err.code == TUPL_INVALID_ARGUMENT && strcmp(err.reason, "invalid") == 0, "%s: %s %s",
              urls[i] ? urls[i] : "NULL", tupl_code_name(err.code), err.reason);
        /* A user or password in the URL is shown nowhere. */
        CHECK(!strstr(err.message, "zuser") && !strstr(err.message, "zpass"), "the credentials are printed: %s", err.message);
        tupl_client_free(z);
    }
}

static void test_url_forms(void) {
    tupl_error err;
    tupl_client *z = tupl_client_new("HTTP://127.0.0.1:1", NULL, NULL, &err);
    CHECK(z, "an uppercase scheme is refused: %s", err.message);
    tupl_client_free(z);
    z = tupl_client_new("http://127.0.0.1:1/at@path", NULL, NULL, &err);
    CHECK(z, "an @ in the path is refused: %s", err.message);
    tupl_client_free(z);

    fakeserver *s = fs_start(reply_json, "{\"result\":\"RESULT_HAS_PERMISSION\"}");
    char url[128];
    snprintf(url, sizeof url, "%s/prefix/", fs_url(s));
    z = tupl_client_new(url, NULL, NULL, &err);
    bool allowed;
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK && allowed, "%s", err.message);
    CHECK(fs_count_path(s, "/prefix/tupl.v1.PermissionsService/Check") == 1, "the path prefix isn't used");
    tupl_client_free(z);

    /* A trailing slash is trimmed. */
    snprintf(url, sizeof url, "%s/", fs_url(s));
    z = tupl_client_new(url, NULL, NULL, &err);
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK, "%s", err.message);
    char *path = fs_path(s, 1);
    CHECK(path && strcmp(path, "/tupl.v1.PermissionsService/Check") == 0, "%s/ sent %s", fs_url(s), path);
    free(path);
    tupl_client_free(z);
    fs_stop(s);
}

static void test_bad_keys(void) {
    const char *keys[] = {"sekrit\nkey-456", "sekrit\rkey-456", "sekrit\x01key-456", "sekritkey-456\n", "sekrit\tkey-456",
                          "sekrit key-456", "sekrit\xe2\x82\xackey-456", "sekrit\xc3\xa9key-456",
                          "sekrit\x7fkey-456", "sekrit\r\nX-Injected: 1"};
    fakeserver *s = fs_start(reply_json, "{}");
    for (size_t i = 0; i < sizeof keys / sizeof keys[0]; i++) {
        tupl_error err;
        tupl_client *z = tupl_client_new(fs_url(s), keys[i], NULL, &err);
        CHECK(!z, "key %zu was taken", i);
        CHECK(err.code == TUPL_INVALID_ARGUMENT && strcmp(err.reason, "invalid") == 0, "key %zu: %s %s", i,
              tupl_code_name(err.code), err.reason);
        const char *parts[] = {err.message, err.reason, err.request_id};
        for (size_t j = 0; j < 3; j++) {
            CHECK(!strstr(parts[j], "sekrit") && !strstr(parts[j], "key-456") && !strstr(parts[j], "Injected"),
                  "part of key %zu is in the error: %s", i, parts[j]);
        }
        tupl_client_free(z);
    }
    CHECK(fs_count(s) == 0, "a bad key reached the server");
    fs_stop(s);
}

static void test_headers_and_body(void) {
    fakeserver *s = fs_start(reply_json, "{\"result\":\"RESULT_HAS_PERMISSION\"}");
    tupl_client *z = client(s, "k-123");
    tupl_error err;
    bool allowed;
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK && allowed, "%s", err.message);
    struct {
        const char *name, *want;
    } hs[] = {{"Content-Type", "application/json"},
              {"Connect-Protocol-Version", "1"},
              {"User-Agent", "tupl-c/" TUPL_VERSION},
              {"Authorization", "Bearer k-123"}};
    for (size_t i = 0; i < sizeof hs / sizeof hs[0]; i++) {
        char *got = fs_header(s, 0, hs[i].name);
        CHECK(got && strcmp(got, hs[i].want) == 0, "%s: %s", hs[i].name, got ? got : "(none)");
        free(got);
    }
    char *t = fs_header(s, 0, "Connect-Timeout-Ms");
    long ms = t ? strtol(t, NULL, 10) : 0;
    CHECK(ms > 9000 && ms <= 10000, "Connect-Timeout-Ms %s", t ? t : "(none)");
    free(t);
    char *body = fs_body(s, 0);
    CHECK(same_json(body,
                    "{\"consistency\":{\"minimizeLatency\":true},\"resource\":{\"type\":\"document\",\"id\":\"readme\"},"
                    "\"permission\":\"edit\",\"subject\":{\"type\":\"user\",\"id\":\"alice\"},\"explain\":false}"),
          "%s", body);
    free(body);
    tupl_client_free(z);

    z = client(s, NULL);
    tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err);
    char *auth = fs_header(s, 1, "Authorization");
    CHECK(!auth, "no key sent Authorization: %s", auth);
    free(auth);
    tupl_client_free(z);

    /* A key holding both ends of the range, 0x21 and 0x7E, is sent as it is. */
    z = client(s, "tupl_!x~");
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK, "%s", err.message);
    auth = fs_header(s, 2, "Authorization");
    CHECK(auth && strcmp(auth, "Bearer tupl_!x~") == 0, "Authorization: %s", auth ? auth : "(none)");
    free(auth);
    tupl_client_free(z);
    fs_stop(s);
}

static long timeout_header(fakeserver *s, int i) {
    char *t = fs_header(s, i, "Connect-Timeout-Ms");
    long ms = t ? strtol(t, NULL, 10) : -1;
    free(t);
    return ms;
}

static void reply_503_then_ok(const fs_request *req, fs_reply *r, void *arg) {
    (void)arg;
    if (req->n == 1) {
        r->status = 503;
        r->headers = NULL;
        r->body = NULL;
        r->delay_ms = 300;
    } else {
        r->body = "{\"result\":\"RESULT_HAS_PERMISSION\"}";
    }
}

/* Connect-Timeout-Ms is what is left of the call, not the whole timeout. */
static void test_the_timeout_header_is_what_is_left(void) {
    fakeserver *s = fs_start(reply_json, "{\"result\":\"RESULT_HAS_PERMISSION\"}");
    tupl_client *z = client(s, NULL);
    tupl_call soon = {TUPL_LATEST, NULL, tupl_now_ms() + 2000};
    tupl_error err;
    bool allowed;
    CHECK(tupl_check(z, &soon, &ALICE_EDITS, &allowed, &err) == TUPL_OK, "%s", err.message);
    long ms = timeout_header(s, 0);
    CHECK(ms > 1000 && ms <= 2000, "a call with 2s left sent Connect-Timeout-Ms %ld", ms);
    tupl_client_free(z);
    fs_stop(s);

    s = fs_start(reply_503_then_ok, NULL);
    tupl_options o = {5000, 0, 1};
    z = tupl_client_new(fs_url(s), NULL, &o, &err);
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK && allowed, "%s", err.message);
    long first = timeout_header(s, 0), second = timeout_header(s, 1);
    CHECK(first > 4500 && first <= 5000 && second > 0 && second <= 4700, "a retry 300ms in sent %ld, then %ld", first, second);
    tupl_client_free(z);
    fs_stop(s);
}

static void test_consistency(void) {
    fakeserver *s = fs_start(reply_json, "{\"result\":\"RESULT_NO_PERMISSION\"}");
    tupl_client *z = client(s, NULL);
    struct {
        tupl_call call;
        const char *want;
    } cs[] = {
        {{TUPL_FULL, NULL, 0}, "{\"fullyConsistent\":true}"},
        {{TUPL_AT_LEAST, "t1", 0}, "{\"atLeastAsFresh\":\"t1\"}"},
        {{TUPL_EXACT, "t2", 0}, "{\"atExactSnapshot\":\"t2\"}"},
        {{TUPL_LATEST, NULL, 0}, "{\"minimizeLatency\":true}"},
    };
    for (size_t i = 0; i < sizeof cs / sizeof cs[0]; i++) {
        tupl_error err;
        bool allowed = true;
        CHECK(tupl_check(z, &cs[i].call, &ALICE_EDITS, &allowed, &err) == TUPL_OK && !allowed, "%s", err.message);
        char *body = fs_body(s, (int)i);
        cJSON *b = cJSON_Parse(body);
        char *c = cJSON_PrintUnformatted(cJSON_GetObjectItem(b, "consistency"));
        CHECK(c && same_json(c, cs[i].want), "%zu: %s", i, c ? c : body);
        cJSON_free(c);
        cJSON_Delete(b);
        free(body);
    }
    tupl_call no_token = {TUPL_AT_LEAST, NULL, 0};
    tupl_error err;
    bool allowed;
    CHECK(tupl_check(z, &no_token, &ALICE_EDITS, &allowed, &err) == TUPL_INVALID_ARGUMENT, "%s", tupl_code_name(err.code));
    CHECK(fs_count(s) == 4, "a call without its token was sent");
    tupl_client_free(z);
    fs_stop(s);
}

static void test_deny_unless_explicit(void) {
    struct {
        const char *reply;
        bool want;
    } rs[] = {
        {"{\"result\":\"RESULT_HAS_PERMISSION\"}", true},
        {"{\"result\":\"RESULT_NO_PERMISSION\",\"allowed\":true}", false},
        {"{\"result\":\"RESULT_CONDITIONAL\",\"allowed\":true}", false},
        {"{\"result\":\"RESULT_SOMETHING_NEW\",\"allowed\":true}", false},
        {"{\"allowed\":true}", false},
        {"{\"result\":2,\"allowed\":true}", false},
        {"{}", false},
    };
    for (size_t i = 0; i < sizeof rs / sizeof rs[0]; i++) {
        fakeserver *s = fs_start(reply_json, (void *)rs[i].reply);
        tupl_client *z = client(s, NULL);
        tupl_error err;
        bool allowed = !rs[i].want;
        CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK && allowed == rs[i].want, "%s", rs[i].reply);
        tupl_client_free(z);
        fs_stop(s);

        char bulk[256];
        snprintf(bulk, sizeof bulk, "{\"results\":[%s]}", rs[i].reply);
        s = fs_start(reply_json, bulk);
        z = client(s, NULL);
        allowed = !rs[i].want;
        CHECK(tupl_check_all(z, NULL, &ALICE_EDITS, 1, &allowed, &err) == TUPL_OK && allowed == rs[i].want, "bulk %s",
              rs[i].reply);
        tupl_client_free(z);
        fs_stop(s);
    }
}

typedef struct bytes {
    int status;
    const char *headers;
    const char *body;
    size_t len;
} bytes;

static void reply_bytes(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    const bytes *b = arg;
    r->status = b->status;
    r->headers = b->headers;
    r->body = b->body;
    r->len = b->len;
}

/* C strings stop at a NUL, so a reply holding one, as a byte or as \u0000,
 * isn't read: "RESULT_HAS_PERMISSION\u0000x" would read as allowed, and
 * "doc\u0000x" as the resource "doc". */
static void test_nuls_in_replies_are_refused(void) {
    const char *json = "Content-Type: application/json\r\n";
    static const char raw[] = "{\"result\":\"RESULT_HAS_PERMISSION\0x\"}";
    bytes checks[] = {
        {200, json, "{\"result\":\"RESULT_HAS_PERMISSION\\u0000x\"}", 0},
        {200, json, raw, sizeof raw - 1},
    };
    for (size_t i = 0; i < 2; i++) {
        checks[i].len = checks[i].len ? checks[i].len : strlen(checks[i].body);
        fakeserver *s = fs_start(reply_bytes, &checks[i]);
        tupl_client *z = client(s, NULL);
        bool allowed = true;
        tupl_error err;
        tupl_code c = tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err);
        CHECK(c == TUPL_INTERNAL && !allowed, "form %zu: %s, allowed %d", i, tupl_code_name(c), allowed);
        tupl_client_free(z);
        fs_stop(s);
    }

    bytes lookup = {200, json, "{\"resourceIds\":[\"doc\\u0000x\"]}", 0};
    lookup.len = strlen(lookup.body);
    fakeserver *s = fs_start(reply_bytes, &lookup);
    tupl_client *z = client(s, NULL);
    tupl_lookup_request lr = {"document", "view", {"user", "alice", NULL}, TUPL_NO_CONTEXT};
    tupl_iter *it = tupl_lookup(z, NULL, &lr);
    const char *item = "x";
    tupl_error err;
    CHECK(tupl_next(it, &item, &err) == TUPL_INTERNAL && !item, "a lookup gave %s", item ? item : tupl_code_name(err.code));
    tupl_iter_free(it);
    tupl_client_free(z);
    fs_stop(s);

    bytes explain = {200, json, "{\"result\":\"RESULT_NO_PERMISSION\",\"explanation\":{\"relationship\":\"a\\u0000b\"}}", 0};
    explain.len = strlen(explain.body);
    s = fs_start(reply_bytes, &explain);
    z = client(s, NULL);
    tupl_explanation *e = (tupl_explanation *)1;
    bool allowed = true;
    CHECK(tupl_explain(z, NULL, &ALICE_EDITS, &allowed, &e, &err) == TUPL_INTERNAL && !e && !allowed, "an explanation: %s",
          tupl_code_name(err.code));
    tupl_client_free(z);
    fs_stop(s);

    /* An escaped backslash, then the text u0000, is no NUL. */
    bytes text = {200, json, "{\"result\":\"x\\\\u0000\"}", 0};
    text.len = strlen(text.body);
    s = fs_start(reply_bytes, &text);
    z = client(s, NULL);
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK && !allowed, "an escaped backslash: %s", err.message);
    tupl_client_free(z);
    fs_stop(s);

    /* An error with a NUL is read as if it weren't a Connect error: its
     * reason counts for nothing, so a write isn't sent again. */
    bytes aborted = {409, "Content-Type: application/json\r\nTupl-Error-Reason: schema_changed\r\n",
                     "{\"code\":\"aborted\",\"message\":\"x\\u0000\"}", 0};
    aborted.len = strlen(aborted.body);
    s = fs_start(reply_bytes, &aborted);
    z = client(s, NULL);
    tupl_token tok;
    CHECK(tupl_grant(z, NULL, &BOB_EDITS, 1, &tok, &err) == TUPL_UNKNOWN && fs_count(s) == 1, "%s, %d sends",
          tupl_code_name(err.code), fs_count(s));
    tupl_client_free(z);
    fs_stop(s);
}

static void test_check_all(void) {
    fakeserver *s = fs_start(reply_json, "{\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"},{\"error\":{\"code\":"
                                         "\"invalid_argument\",\"message\":\"m\",\"reason\":\"invalid\"}}]}");
    tupl_client *z = client(s, NULL);
    tupl_check_request reqs[2] = {ALICE_EDITS, ALICE_EDITS};
    bool allowed[2] = {true, true};
    tupl_error err;
    CHECK(tupl_check_all(z, NULL, reqs, 2, allowed, &err) == TUPL_INVALID_ARGUMENT && strcmp(err.reason, "invalid") == 0,
          "an item's error: %s %s", tupl_code_name(err.code), err.reason);
    CHECK(!allowed[0] && !allowed[1], "a failed check_all allowed something");
    tupl_client_free(z);
    fs_stop(s);

    s = fs_start(reply_json, "{\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"}]}");
    z = client(s, NULL);
    CHECK(tupl_check_all(z, NULL, reqs, 2, allowed, &err) == TUPL_INTERNAL, "1 answer for 2 checks: %s",
          tupl_code_name(err.code));
    CHECK(!allowed[0] && !allowed[1], "a short answer allowed something");
    tupl_client_free(z);
    fs_stop(s);
}

static void reply_allowed(const fs_request *req, fs_reply *r, void *arg) {
    (void)arg;
    size_t n = strlen(req->path);
    r->body = n >= 9 && strcmp(req->path + n - 9, "BulkCheck") == 0
                  ? "{\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"},{\"result\":\"RESULT_HAS_PERMISSION\"},"
                    "{\"result\":\"RESULT_HAS_PERMISSION\"}]}"
                  : "{\"result\":\"RESULT_HAS_PERMISSION\"}";
}

static const char *legacy_sent(const cJSON *o) {
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(o, "legacyAllowed");
    return !v ? "unset" : cJSON_IsTrue(v) ? "true" : cJSON_IsFalse(v) ? "false" : "not a bool";
}

/* Another system's decision is sent only when it was given: false is a
 * decision too, so an unset one must not go out as false. */
static void test_legacy_decision(void) {
    fakeserver *s = fs_start(reply_allowed, NULL);
    tupl_client *z = client(s, NULL);
    tupl_error err;
    tupl_check_request yes = ALICE_EDITS, no = ALICE_EDITS;
    yes.legacy = TUPL_LEGACY_ALLOWED;
    no.legacy = TUPL_LEGACY_DENIED;
    tupl_check_request reqs[3] = {yes, no, ALICE_EDITS};
    const char *want[3] = {"true", "false", "unset"};
    for (int i = 0; i < 3; i++) {
        bool allowed = false;
        CHECK(tupl_check(z, NULL, &reqs[i], &allowed, &err) == TUPL_OK && allowed, "check %d: %s", i, err.message);
    }
    bool allowed[3] = {false, false, false};
    CHECK(tupl_check_all(z, NULL, reqs, 3, allowed, &err) == TUPL_OK && allowed[0] && allowed[1] && allowed[2], "check_all: %s",
          err.message);
    for (int i = 0; i < 4; i++) {
        char *body = fs_body(s, i);
        cJSON *b = body ? cJSON_Parse(body) : NULL;
        const cJSON *items = cJSON_GetObjectItemCaseSensitive(b, "items");
        if (i < 3) {
            CHECK(strcmp(legacy_sent(b), want[i]) == 0, "check %d sent %s: %s", i, legacy_sent(b), body ? body : "(none)");
        } else {
            CHECK(cJSON_GetArraySize(items) == 3, "check_all sent %s", body ? body : "(none)");
            for (int j = 0; j < 3 && j < cJSON_GetArraySize(items); j++) {
                const char *got = legacy_sent(cJSON_GetArrayItem(items, j));
                CHECK(strcmp(got, want[j]) == 0, "check_all item %d sent %s: %s", j, got, body);
            }
        }
        cJSON_Delete(b);
        free(body);
    }
    tupl_client_free(z);
    fs_stop(s);
}

typedef struct row {
    int status;
    char headers[512];
    const char *body;
} row;

static void reply_row(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    const row *w = arg;
    r->status = w->status;
    r->headers = w->headers;
    r->body = w->body;
}

static char *slurp(const char *path) {
    FILE *f = fopen(path, "rb");
    if (!f) {
        return NULL;
    }
    fseek(f, 0, SEEK_END);
    long n = ftell(f);
    fseek(f, 0, SEEK_SET);
    char *s = malloc((size_t)n + 1);
    size_t got = fread(s, 1, (size_t)n, f);
    s[got] = '\0';
    fclose(f);
    return s;
}

static void test_http_errors(void) {
    char *text = slurp("../conformance/http-errors.json");
    CHECK(text, "can't read ../conformance/http-errors.json");
    cJSON *d = cJSON_Parse(text);
    const cJSON *rows = cJSON_GetObjectItem(d, "replies");
    CHECK(cJSON_GetArraySize(rows) > 10, "too few rows");
    const cJSON *w;
    cJSON_ArrayForEach(w, rows) {
        row r = {(int)cJSON_GetObjectItem(w, "status")->valuedouble, "", cJSON_GetObjectItem(w, "body")->valuestring};
        const cJSON *h;
        cJSON_ArrayForEach(h, cJSON_GetObjectItem(w, "headers")) {
            size_t n = strlen(r.headers);
            snprintf(r.headers + n, sizeof r.headers - n, "%s: %s\r\n", h->string, h->valuestring);
        }
        const char *name = cJSON_GetObjectItem(w, "name")->valuestring;
        const char *code = cJSON_GetObjectItem(w, "code")->valuestring;
        const char *reason = cJSON_GetObjectItem(w, "reason")->valuestring;
        int sends[2] = {(int)cJSON_GetObjectItem(w, "write_sends")->valuedouble,
                        (int)cJSON_GetObjectItem(w, "read_sends")->valuedouble};
        for (int k = 0; k < 2; k++) {
            fakeserver *s = fs_start(reply_row, &r);
            tupl_client *z = client(s, NULL);
            tupl_error err;
            tupl_code c;
            if (k == 0) {
                tupl_token tok;
                c = tupl_grant(z, NULL, &BOB_EDITS, 1, &tok, &err);
            } else {
                bool allowed = true;
                c = tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err);
                CHECK(!allowed, "%s: allowed on an error", name);
            }
            CHECK(strcmp(tupl_code_name(c), code) == 0 && c == err.code, "%s (%s): code %s, want %s", name,
                  k ? "read" : "write", tupl_code_name(c), code);
            CHECK(strcmp(err.reason, reason) == 0, "%s (%s): reason %s, want %s", name, k ? "read" : "write", err.reason,
                  reason);
            CHECK(fs_count(s) == sends[k], "%s (%s): %d sends, want %d", name, k ? "read" : "write", fs_count(s), sends[k]);
            tupl_client_free(z);
            fs_stop(s);
        }
    }
    cJSON_Delete(d);
    free(text);
}

/* The replies every SDK must deny (sdk/conformance/deny.json): a check
 * returns false or fails, and is never allowed; nor is a decision. */
static void test_shared_denials(void) {
    char *text = slurp("../conformance/deny.json");
    CHECK(text, "can't read ../conformance/deny.json");
    cJSON *d = cJSON_Parse(text ? text : "");
    const cJSON *w;
    int rows = 0;
    cJSON_ArrayForEach(w, cJSON_GetObjectItem(d, "replies")) {
        fakeserver *s = fs_start(reply_json, cJSON_GetObjectItem(w, "body")->valuestring);
        tupl_client *z = client(s, NULL);
        bool allowed = true;
        tupl_error err;
        tupl_code c = tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err);
        CHECK(!allowed, "%s: allowed (%s)", cJSON_GetObjectItem(w, "name")->valuestring, tupl_code_name(c));
        tupl_decision *dec = NULL;
        c = tupl_decide(z, NULL, &ALICE_EDITS, &dec, &err);
        CHECK(!dec || dec->result != TUPL_ALLOWED, "%s: decided allowed (%s)", cJSON_GetObjectItem(w, "name")->valuestring,
              tupl_code_name(c));
        CHECK((c == TUPL_OK) == (dec != NULL), "%s: %s with a decision of %p", cJSON_GetObjectItem(w, "name")->valuestring,
              tupl_code_name(c), (void *)dec);
        tupl_decision_free(dec);
        tupl_client_free(z);
        fs_stop(s);
        rows++;
    }
    CHECK(rows >= 10, "%d rows", rows);
    cJSON_Delete(d);
    free(text);
}

static void test_request_id(void) {
    row r = {503, "Content-Type: application/json\r\nTupl-Request-Id: req-9\r\n", "{\"code\":\"unavailable\",\"message\":\"down\"}"};
    fakeserver *s = fs_start(reply_row, &r);
    tupl_client *z = client(s, NULL);
    tupl_error err;
    bool allowed;
    tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err);
    CHECK(strcmp(err.request_id, "req-9") == 0 && strcmp(err.message, "down") == 0, "%s %s", err.request_id, err.message);
    tupl_client_free(z);
    fs_stop(s);
}

/* A write is sent again only when it can't have reached the server. */
static void test_never_sent_writes_are_retried(void) {
    char url[64];
    snprintf(url, sizeof url, "http://127.0.0.1:%d", fs_closed_port());
    tupl_error err;
    tupl_client *z = tupl_client_new(url, NULL, &fast, &err);
    int attempts = 0;
    tupl__set_hook(z, count_attempts, &attempts);
    tupl_token tok;
    CHECK(tupl_grant(z, NULL, &BOB_EDITS, 1, &tok, &err) == TUPL_UNAVAILABLE, "%s", tupl_code_name(err.code));
    CHECK(attempts == 3, "a write that never connected was tried %d times, want 3", attempts);
    tupl_client_free(z);
}

static void test_sent_writes_are_not_retried(void) {
    fakeserver *s = fs_start(hang_up, NULL);
    tupl_client *z = client(s, NULL);
    tupl_error err;
    tupl_token tok;
    CHECK(tupl_grant(z, NULL, &BOB_EDITS, 1, &tok, &err) == TUPL_UNAVAILABLE, "%s", tupl_code_name(err.code));
    CHECK(fs_count(s) == 1, "a write the server hung up on was sent %d times", fs_count(s));
    bool allowed;
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_UNAVAILABLE, "%s", tupl_code_name(err.code));
    CHECK(fs_count(s) == 4, "a read the server hung up on was sent %d times, want 3", fs_count(s) - 1);
    tupl_client_free(z);
    fs_stop(s);
}

/* libcurl sends a request again when the connection it reused turns out
 * dead. That's fine for a read, but a write must never go twice. */
static void hang_up_on_reuse(const fs_request *req, fs_reply *r, void *arg) {
    (void)arg;
    r->body = strstr(req->path, "Write") ? "{\"writtenAt\":\"t1\"}" : "{\"result\":\"RESULT_HAS_PERMISSION\"}";
    r->keep_alive = true;
    r->hang_up = req->on_conn > 1;
}

static void test_writes_never_reuse_a_connection(void) {
    fakeserver *s = fs_start(hang_up_on_reuse, NULL);
    tupl_client *z = client(s, NULL);
    tupl_error err;
    bool allowed;
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK, "%s", err.message);
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK, "%s", err.message);
    /* The second read reused the first's connection, the server hung up on
     * it, and libcurl sent it again: what a write must never see. */
    CHECK(fs_count_path(s, "/Check") == 3, "the second read was sent %d times, want 2: no reuse to test",
          fs_count_path(s, "/Check") - 1);
    tupl_token tok;
    CHECK(tupl_grant(z, NULL, &BOB_EDITS, 1, &tok, &err) == TUPL_OK, "%s", err.message);
    CHECK(fs_count_path(s, "/WriteRelationships") == 1, "the write was sent %d times",
          fs_count_path(s, "/WriteRelationships"));
    CHECK(strcmp(tok.s, "t1") == 0, "token %s", tok.s);
    tupl_client_free(z);
    fs_stop(s);
}

static void test_reads_reuse_connections(void) {
    fakeserver *s = fs_start(reply_json_keep, "{\"result\":\"RESULT_HAS_PERMISSION\"}");
    tupl_client *z = client(s, NULL);
    for (int i = 0; i < 5; i++) {
        tupl_error err;
        bool allowed;
        CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK && allowed, "%s", err.message);
    }
    CHECK(fs_connections(s) == 1, "5 reads made %d connections", fs_connections(s));
    tupl_client_free(z);
    fs_stop(s);
}

static int64_t elapsed_since(int64_t start) {
    return tupl_now_ms() - start;
}

static void test_the_timeout_bounds_the_call(void) {
    fakeserver *s = fs_start(hang, NULL);
    tupl_options o = {300, 0, 1};
    tupl_error err;
    tupl_client *z = tupl_client_new(fs_url(s), NULL, &o, &err);
    int64_t start = tupl_now_ms();
    bool allowed = true;
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_DEADLINE_EXCEEDED && !allowed, "%s",
          tupl_code_name(err.code));
    int64_t ms = elapsed_since(start);
    CHECK(ms >= 280 && ms < 1500, "a 300ms timeout took %lldms", (long long)ms);
    start = tupl_now_ms();
    tupl_token tok;
    CHECK(tupl_grant(z, NULL, &BOB_EDITS, 1, &tok, &err) == TUPL_DEADLINE_EXCEEDED, "%s", tupl_code_name(err.code));
    ms = elapsed_since(start);
    CHECK(ms >= 280 && ms < 1500, "a 300ms timeout took %lldms", (long long)ms);
    CHECK(fs_count(s) == 2, "%d sends, want 1 each", fs_count(s));

    tupl_call soon = {TUPL_LATEST, NULL, tupl_now_ms() + 100};
    start = tupl_now_ms();
    CHECK(tupl_check(z, &soon, &ALICE_EDITS, &allowed, &err) == TUPL_DEADLINE_EXCEEDED, "%s", tupl_code_name(err.code));
    ms = elapsed_since(start);
    CHECK(ms >= 80 && ms < 280, "a deadline 100ms out took %lldms", (long long)ms);
    tupl_client_free(z);
    fs_stop(s);
}

static void drip(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    r->body = "{\"result\":\"RESULT_HAS_PERMISSION\"}                                                            ";
    r->drip_ms = 20;
    r->drip_body = arg != NULL;
}

/* The timeout bounds the whole exchange, not each read: a reply that keeps
 * coming a byte at a time still ends at the deadline. */
static void test_a_dripping_reply_ends_at_the_timeout(void) {
    for (int body = 0; body < 2; body++) {
        fakeserver *s = fs_start(drip, body ? "body" : NULL);
        tupl_options o = {300, 0, 1};
        tupl_error err;
        tupl_client *z = tupl_client_new(fs_url(s), NULL, &o, &err);
        int64_t start = tupl_now_ms();
        bool allowed = true;
        CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_DEADLINE_EXCEEDED && !allowed, "%s: %s",
              body ? "body" : "headers", tupl_code_name(err.code));
        int64_t ms = elapsed_since(start);
        CHECK(ms >= 280 && ms < 1000, "dripping %s: %lldms for a 300ms timeout", body ? "the body" : "the headers", (long long)ms);
        tupl_client_free(z);
        fs_stop(s);
    }
}

/* A connect that never completes, to a listener whose backlog is full, ends
 * at the timeout, and nothing is sent. */
static void test_a_slow_dial_ends_at_the_timeout(void) {
    int l = socket(AF_INET, SOCK_STREAM, 0);
    struct sockaddr_in a = {0};
    a.sin_family = AF_INET;
    a.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    socklen_t alen = sizeof a;
    if (bind(l, (struct sockaddr *)&a, sizeof a) != 0 || listen(l, 0) != 0 || getsockname(l, (struct sockaddr *)&a, &alen) != 0) {
        abort();
    }
    int fill[8];
    for (int i = 0; i < 8; i++) {
        fill[i] = socket(AF_INET, SOCK_STREAM, 0);
        fcntl(fill[i], F_SETFL, O_NONBLOCK);
        connect(fill[i], (struct sockaddr *)&a, sizeof a);
    }
    char url[64];
    snprintf(url, sizeof url, "http://127.0.0.1:%d", ntohs(a.sin_port));
    tupl_options o = {300, 0, 1};
    tupl_error err;
    tupl_client *z = tupl_client_new(url, NULL, &o, &err);
    int attempts = 0;
    tupl__set_hook(z, count_attempts, &attempts);
    int64_t start = tupl_now_ms();
    tupl_token tok;
    CHECK(tupl_grant(z, NULL, &BOB_EDITS, 1, &tok, &err) == TUPL_DEADLINE_EXCEEDED, "%s: %s", tupl_code_name(err.code),
          err.message);
    int64_t ms = elapsed_since(start);
    CHECK(ms >= 280 && ms < 1000, "a dial that hangs took %lldms for a 300ms timeout", (long long)ms);
    CHECK(attempts == 1, "%d attempts; a deadline isn't retried", attempts);
    tupl_client_free(z);
    for (int i = 0; i < 8; i++) {
        close(fill[i]);
    }
    close(l);
}

/* A name lookup that stalls ends at the timeout: libcurl resolves on a
 * thread of its own. A .local name waits on mDNS, which answers "no such
 * host" only after seconds. */
static void test_a_slow_lookup_ends_at_the_timeout(void) {
    tupl_options o = {300, 0, 1};
    tupl_error err;
    tupl_client *z = tupl_client_new("http://tupl-no-such-host.local:1", NULL, &o, &err);
    int64_t start = tupl_now_ms();
    bool allowed;
    tupl_code c = tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err);
    int64_t ms = elapsed_since(start);
    CHECK(c == TUPL_DEADLINE_EXCEEDED, "%s (%s): this test needs a .local lookup that stalls, as macOS's does", tupl_code_name(c),
          err.message);
    CHECK(ms >= 280 && ms < 1000, "a stalled lookup took %lldms for a 300ms timeout", (long long)ms);
    tupl_client_free(z);
}

/* A timeout past 10 digits of ms works as a long one, with no header, as
 * connect-go does: a server refuses a longer one. */
static void test_a_very_long_timeout_works(void) {
    fakeserver *s = fs_start(reply_json, "{\"result\":\"RESULT_HAS_PERMISSION\"}");
    tupl_options o = {INT64_MAX, 0, 1};
    tupl_error err;
    tupl_client *z = tupl_client_new(fs_url(s), NULL, &o, &err);
    bool allowed;
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK && allowed, "%s", err.message);
    CHECK(timeout_header(s, 0) == -1, "a timeout of INT64_MAX ms sent Connect-Timeout-Ms %ld", timeout_header(s, 0));
    tupl_client_free(z);
    fs_stop(s);
}

static void slow_503(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    (void)arg;
    r->status = 503;
    r->headers = NULL;
    r->body = NULL;
    r->delay_ms = 150;
}

static void test_retries_stop_at_the_deadline(void) {
    fakeserver *s = fs_start(slow_503, NULL);
    tupl_options o = {400, 0, 100};
    tupl_error err;
    tupl_client *z = tupl_client_new(fs_url(s), NULL, &o, &err);
    int64_t start = tupl_now_ms();
    bool allowed;
    tupl_code c = tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err);
    int64_t ms = elapsed_since(start);
    CHECK(c == TUPL_UNAVAILABLE || c == TUPL_DEADLINE_EXCEEDED, "%s", tupl_code_name(c));
    CHECK(ms < 600, "retries ran %lldms past a 400ms timeout", (long long)(ms - 400));
    tupl_client_free(z);
    fs_stop(s);
}

static void bare_503(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    (void)arg;
    r->status = 503;
    r->headers = NULL;
    r->body = NULL;
}

/* A retry's wait that would pass the deadline isn't slept: the call ends
 * then. The first wait is up to 2s against 300ms left, so a wait slept
 * anyway runs past a second on at least one of eight calls almost always,
 * while a shared CI machine can stall a call by a tenth of one. */
static void test_waits_never_pass_the_deadline(void) {
    fakeserver *s = fs_start(bare_503, NULL);
    tupl_options o = {300, 0, 2000};
    tupl_error err;
    tupl_client *z = tupl_client_new(fs_url(s), NULL, &o, &err);
    for (int i = 0; i < 8; i++) {
        int64_t start = tupl_now_ms();
        bool allowed;
        tupl_code c = tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err);
        int64_t ms = elapsed_since(start);
        CHECK(c == TUPL_UNAVAILABLE || c == TUPL_DEADLINE_EXCEEDED, "%s", tupl_code_name(c));
        CHECK(ms < 1000, "call %d took %lldms under a 300ms timeout", i, (long long)ms);
    }
    tupl_client_free(z);
    fs_stop(s);
}

static void test_an_expired_deadline_sends_nothing(void) {
    fakeserver *s = fs_start(reply_json, "{}");
    tupl_client *z = client(s, NULL);
    tupl_call past = {TUPL_LATEST, NULL, tupl_now_ms() - 1};
    tupl_error err;
    bool allowed;
    CHECK(tupl_check(z, &past, &ALICE_EDITS, &allowed, &err) == TUPL_DEADLINE_EXCEEDED, "%s", tupl_code_name(err.code));
    tupl_token tok;
    CHECK(tupl_grant(z, &past, &BOB_EDITS, 1, &tok, &err) == TUPL_DEADLINE_EXCEEDED, "%s", tupl_code_name(err.code));
    CHECK(fs_count(s) == 0, "%d sends after the deadline", fs_count(s));
    tupl_client_free(z);
    fs_stop(s);
}

static void page_then_503(const fs_request *req, fs_reply *r, void *arg) {
    (void)arg;
    if (req->n == 1) {
        r->body = "{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"owner\","
                  "\"subject\":{\"type\":\"team\",\"id\":\"eng\",\"relation\":\"member\"}}],\"nextCursor\":\"c1\"}";
    } else {
        r->status = 503;
        r->headers = NULL;
        r->body = NULL;
    }
}

static void test_pages_end_after_an_error(void) {
    fakeserver *s = fs_start(page_then_503, NULL);
    tupl_client *z = client(s, NULL);
    tupl_filter f = {"document", NULL, NULL, NULL};
    tupl_iter *it = tupl_read(z, NULL, &f);
    const char *item;
    tupl_error err;
    CHECK(tupl_next(it, &item, &err) == TUPL_OK && item && strcmp(item, "document:readme#owner@team:eng#member") == 0, "%s",
          item ? item : err.message);
    const tupl_relationship *r = tupl_item_relationship(it);
    CHECK(r && strcmp(r->resource.type, "document") == 0 && strcmp(r->resource.id, "readme") == 0 && strcmp(r->relation, "owner") == 0 &&
              strcmp(r->subject.type, "team") == 0 && strcmp(r->subject.id, "eng") == 0 && strcmp(r->subject.relation, "member") == 0,
          "the item as a struct");
    CHECK(!tupl_item_subject(it), "a read's item as a subject");
    CHECK(tupl_next(it, &item, &err) == TUPL_UNAVAILABLE && !item, "%s", tupl_code_name(err.code));
    CHECK(tupl_next(it, &item, &err) == TUPL_OK && !item, "the iterator went on after an error");
    CHECK(!tupl_item_relationship(it), "an item after the end");
    CHECK(fs_count(s) == 4, "%d sends, want 1 + 3", fs_count(s));
    char *body = fs_body(s, 1);
    CHECK(body && strstr(body, "\"cursor\":\"c1\""), "the second page didn't send the cursor: %s", body);
    free(body);
    tupl_iter_free(it);
    tupl_client_free(z);
    fs_stop(s);
}

static void pages(const fs_request *req, fs_reply *r, void *arg) {
    (void)arg;
    bool subjects = strstr(req->path, "LookupSubjects") != NULL;
    if (strstr(req->body, "\"cursor\":\"\"")) {
        r->body = subjects ? "{\"subjectIds\":[\"alice\"],\"nextCursor\":\"n\"}" : "{\"resourceIds\":[\"a\",\"b\"],\"nextCursor\":\"n\"}";
    } else {
        r->body = subjects ? "{\"subjectIds\":[\"bob\"],\"everyoneElse\":true}" : "{\"resourceIds\":[\"c\"]}";
    }
}

static void test_lookups(void) {
    fakeserver *s = fs_start(pages, NULL);
    tupl_options o = {0, 2, 1};
    tupl_error err;
    tupl_client *z = tupl_client_new(fs_url(s), NULL, &o, &err);
    tupl_lookup_request lr = {"document", "view", {"user", "alice", NULL}, TUPL_NO_CONTEXT};
    tupl_iter *it = tupl_lookup(z, NULL, &lr);
    const char *item;
    char got[256] = "";
    while (tupl_next(it, &item, &err) == TUPL_OK && item) {
        strcat(got, item);
        strcat(got, " ");
    }
    CHECK(strcmp(got, "a b c ") == 0, "lookup gave %s (%s)", got, err.message);
    tupl_iter_free(it);
    char *body = fs_body(s, 0);
    CHECK(body && strstr(body, "\"limit\":2"), "the page size wasn't sent: %s", body);
    free(body);

    tupl_subjects_request sr = {{"document", "readme"}, "view", "user", TUPL_NO_CONTEXT};
    it = tupl_lookup_subjects(z, NULL, &sr);
    got[0] = '\0';
    while (tupl_next(it, &item, &err) == TUPL_OK && item) {
        const tupl_subject *sub = tupl_item_subject(it);
        char one[64];
        snprintf(one, sizeof one, "%s:%s%s", sub ? sub->type : "?", sub ? sub->id : "?", sub && !*sub->relation ? "" : "#?");
        CHECK(strcmp(one, item) == 0, "the subject %s as a struct is %s", item, one);
        CHECK(!tupl_item_relationship(it), "a subject as a relationship");
        strcat(got, item);
        strcat(got, " ");
    }
    CHECK(strcmp(got, "user:alice user:bob user:* ") == 0, "lookup_subjects gave %s (%s)", got, err.message);
    tupl_iter_free(it);

    /* An iterator freed partway leaks nothing. */
    it = tupl_lookup(z, NULL, &lr);
    tupl_next(it, &item, &err);
    tupl_iter_free(it);
    tupl_client_free(z);
    fs_stop(s);
}

static void repeated_cursor(const fs_request *req, fs_reply *r, void *arg) {
    (void)arg;
    if (strstr(req->body, "\"cursor\":\"\"")) {
        r->body = "{\"nextCursor\":\"a\"}";
    } else if (strstr(req->body, "\"cursor\":\"a\"")) {
        r->body = "{\"resourceIds\":[\"x\"],\"nextCursor\":\"b\"}";
    } else {
        r->body = "{\"resourceIds\":[\"y\"],\"nextCursor\":\"b\"}";
    }
}

/* A server that answers with the cursor it was sent would page forever: the
 * read ends with internal, after the page's items. An empty page with a new
 * cursor goes on. */
static void test_a_repeated_cursor_ends_the_read(void) {
    fakeserver *s = fs_start(repeated_cursor, NULL);
    tupl_client *z = client(s, NULL);
    tupl_lookup_request lr = {"document", "view", {"user", "alice", NULL}, TUPL_NO_CONTEXT};
    tupl_iter *it = tupl_lookup(z, NULL, &lr);
    char got[128] = "";
    const char *item;
    tupl_error err;
    tupl_code c;
    for (int i = 0; i < 10 && (c = tupl_next(it, &item, &err)) == TUPL_OK && item; i++) {
        strcat(got, item);
        strcat(got, " ");
    }
    CHECK(strcmp(got, "x y ") == 0 && c == TUPL_INTERNAL, "got %s then %s", got, tupl_code_name(c));
    CHECK(tupl_next(it, &item, &err) == TUPL_OK && !item, "the read went on after the error");
    CHECK(fs_count(s) == 3, "%d requests, want 3", fs_count(s));
    tupl_iter_free(it);
    tupl_client_free(z);
    fs_stop(s);
}

static void test_write_body(void) {
    fakeserver *s = fs_start(reply_json, "{\"writtenAt\":\"t9\"}");
    tupl_client *z = client(s, NULL);
    tupl_relationship team = {{"document", "readme"}, "editor", {"team", "eng", "member"}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT};
    tupl_subject_filter plain = {"user", NULL, "", true};
    tupl_filter f1 = {"document", "readme", "owner", NULL};
    tupl_filter f2 = {"document", NULL, NULL, &plain};
    tupl_write_op ops[] = {
        {TUPL_TOUCH, &BOB_EDITS, 1, NULL}, {TUPL_CREATE, &team, 1, NULL}, {TUPL_DELETE, &BOB_EDITS, 1, NULL},
        {TUPL_REQUIRE, NULL, 0, &f1},      {TUPL_FORBID, NULL, 0, &f2},   {TUPL_ENSURE, NULL, 0, &f1},
        {TUPL_ENSURE_NONE, NULL, 0, &f2},
    };
    tupl_token tok;
    tupl_error err;
    CHECK(tupl_write(z, NULL, ops, sizeof ops / sizeof ops[0], &tok, &err) == TUPL_OK && strcmp(tok.s, "t9") == 0, "%s",
          err.message);
    char *body = fs_body(s, 0);
    const char *bob = "{\"resource\":{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"editor\",\"subject\":{\"type\":\"user\","
                      "\"id\":\"bob\"}}";
    const char *f1j = "{\"resourceType\":\"document\",\"resourceId\":\"readme\",\"relation\":\"owner\"}";
    const char *f2j = "{\"resourceType\":\"document\",\"subject\":{\"type\":\"user\",\"relation\":\"\",\"nonWildcard\":true}}";
    char want[2048];
    snprintf(want, sizeof want,
             "{\"updates\":[{\"op\":\"OP_TOUCH\",\"relationship\":%s},{\"op\":\"OP_CREATE\",\"relationship\":{\"resource\":"
             "{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"editor\",\"subject\":{\"type\":\"team\",\"id\":\"eng\","
             "\"relation\":\"member\"}}},{\"op\":\"OP_DELETE\",\"relationship\":%s}],"
             "\"preconditions\":[{\"filter\":%s,\"must\":\"MUST_MATCH\"},{\"filter\":%s,\"must\":\"MUST_NOT_MATCH\"}],"
             "\"postconditions\":[{\"filter\":%s,\"must\":\"MUST_MATCH\"},{\"filter\":%s,\"must\":\"MUST_NOT_MATCH\"}]}",
             bob, bob, f1j, f2j, f1j, f2j);
    CHECK(same_json(body, want), "%s", body);
    free(body);
    tupl_client_free(z);
    fs_stop(s);
}

/* Expirations go out as RFC 3339 in UTC, without trailing zeros, and only
 * when set: on a touch, a create and a grant alike. */
static void test_expirations_are_sent(void) {
    fakeserver *s = fs_start(reply_json, "{\"writtenAt\":\"t1\"}");
    tupl_client *z = client(s, NULL);
    struct {
        int64_t us;
        const char *want; /* NULL: no expiresAt */
    } cases[] = {
        {TUPL_NO_EXPIRATION, NULL},
        {INT64_C(4115536200000000), "2100-06-01T12:30:00Z"},
        {INT64_C(4136846706700000), "2101-02-03T04:05:06.7Z"},
        {INT64_C(4102444800123456), "2100-01-01T00:00:00.123456Z"},
        {INT64_C(951782400000000), "2000-02-29T00:00:00Z"},
        {1, "1970-01-01T00:00:00.000001Z"},
        {INT64_C(253402300799999999), "9999-12-31T23:59:59.999999Z"},
    };
    size_t n = sizeof cases / sizeof cases[0];
    tupl_relationship rels[sizeof cases / sizeof cases[0]];
    for (size_t i = 0; i < n; i++) {
        rels[i] = BOB_EDITS;
        rels[i].expires_us = cases[i].us;
    }
    tupl_write_op ops[] = {{TUPL_TOUCH, rels, n, NULL}, {TUPL_CREATE, rels, n, NULL}};
    tupl_token tok;
    tupl_error err;
    CHECK(tupl_write(z, NULL, ops, 2, &tok, &err) == TUPL_OK, "%s", err.message);
    CHECK(tupl_grant(z, NULL, rels, n, &tok, &err) == TUPL_OK, "%s", err.message);
    for (int sent = 0; sent < 2; sent++) {
        char *body = fs_body(s, sent);
        cJSON *b = body ? cJSON_Parse(body) : NULL;
        const cJSON *updates = cJSON_GetObjectItemCaseSensitive(b, "updates");
        CHECK(cJSON_GetArraySize(updates) == (int)(sent == 0 ? 2 * n : n), "%s", body ? body : "(none)");
        for (int i = 0; i < cJSON_GetArraySize(updates); i++) {
            const cJSON *rel = cJSON_GetObjectItemCaseSensitive(cJSON_GetArrayItem(updates, i), "relationship");
            const cJSON *at = cJSON_GetObjectItemCaseSensitive(rel, "expiresAt");
            const char *want = cases[(size_t)i % n].want;
            if (!want) {
                CHECK(!at, "body %d update %d sent an expiresAt for none: %s", sent, i, body);
            } else {
                CHECK(cJSON_IsString(at) && strcmp(at->valuestring, want) == 0, "body %d update %d: want %s in %s", sent, i, want, body);
            }
        }
        cJSON_Delete(b);
        free(body);
    }
    tupl_client_free(z);
    fs_stop(s);
}

/* An expiration RFC 3339 can't write is refused before anything is sent. */
static void test_bad_expirations_are_not_sent(void) {
    fakeserver *s = fs_start(reply_json, "{\"writtenAt\":\"t1\"}");
    tupl_client *z = client(s, NULL);
    int64_t bad[] = {-1, INT64_MIN, INT64_C(253402300800000000), INT64_MAX};
    for (size_t i = 0; i < sizeof bad / sizeof bad[0]; i++) {
        tupl_relationship r = BOB_EDITS;
        r.expires_us = bad[i];
        tupl_token tok;
        tupl_error err;
        CHECK(tupl_grant(z, NULL, &r, 1, &tok, &err) == TUPL_INVALID_ARGUMENT && strcmp(err.reason, "invalid") == 0 &&
                  strstr(err.message, "expiration"),
              "%lld: %s %s", (long long)bad[i], tupl_code_name(err.code), err.message);
    }
    CHECK(fs_count(s) == 0, "%d sent", fs_count(s));
    tupl_client_free(z);
    fs_stop(s);
}

/* What the server's protojson writes (0, 3, 6 or 9 digits), and offsets,
 * which proto3 JSON accepts, read to the exact microsecond. */
static void test_expirations_are_read(void) {
    fakeserver *s = fs_start(reply_json, "{\"relationships\":["
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"user\",\"id\":\"alice\"},\"expiresAt\":\"2100-01-01T00:00:00.123456Z\"},"
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"user\",\"id\":\"alice\"},\"expiresAt\":\"2101-02-03T04:05:06.700Z\"},"
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"c\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"user\",\"id\":\"alice\"},\"expiresAt\":\"2101-02-03T05:35:06.700000000+01:30\"},"
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"d\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"team\",\"id\":\"eng\",\"relation\":\"member\"},\"expiresAt\":\"2100-06-01T12:30:00Z\"},"
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"e\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"user\",\"id\":\"bob\"}}]}");
    tupl_client *z = client(s, NULL);
    tupl_filter f = {"document", NULL, NULL, NULL};
    tupl_iter *it = tupl_read(z, NULL, &f);
    struct {
        int64_t us;
        const char *text;
    } want[] = {
        {INT64_C(4102444800123456), "document:a#viewer@user:alice[expiration:2100-01-01T00:00:00.123456Z]"},
        {INT64_C(4136846706700000), "document:b#viewer@user:alice[expiration:2101-02-03T04:05:06.7Z]"},
        {INT64_C(4136846706700000), "document:c#viewer@user:alice[expiration:2101-02-03T04:05:06.7Z]"},
        {INT64_C(4115536200000000), "document:d#viewer@team:eng#member[expiration:2100-06-01T12:30:00Z]"},
        {TUPL_NO_EXPIRATION, "document:e#viewer@user:bob"},
    };
    const char *item;
    tupl_error err;
    for (size_t i = 0; i < sizeof want / sizeof want[0]; i++) {
        CHECK(tupl_next(it, &item, &err) == TUPL_OK && item && strcmp(item, want[i].text) == 0, "item %zu: %s", i,
              item ? item : err.message);
        const tupl_relationship *r = tupl_item_relationship(it);
        CHECK(r && r->expires_us == want[i].us, "item %zu: %lld, want %lld", i, r ? (long long)r->expires_us : -1LL,
              (long long)want[i].us);
    }
    CHECK(tupl_next(it, &item, &err) == TUPL_OK && !item, "the read didn't end");
    tupl_iter_free(it);
    tupl_client_free(z);
    fs_stop(s);
}

/* A bad expiresAt is an error, never a relationship that doesn't expire:
 * on a read, after the items before it, and in a schema result's sample. */
static void test_bad_expirations_in_replies_are_internal(void) {
    const char *bad[] = {
        "\"not a time\"",
        "4102444800",
        "null",
        "{}",
        "\"\"",
        "\"2100-01-01T00:00:00.123456789Z\"",
        "\"2100-01-01T00:00:00.0000001Z\"",
        "\"2100-01-01T00:00:00.1234567890Z\"",
        "\"2100-01-01T00:00:00.Z\"",
        "\"2100-01-01T00:00:60Z\"",
        "\"2100-02-29T00:00:00Z\"",
        "\"2100-02-30T00:00:00Z\"",
        "\"2100-13-01T00:00:00Z\"",
        "\"2100-01-01T24:00:00Z\"",
        "\"2100-01-01T00:00:00z\"",
        "\"2100-01-01t00:00:00Z\"",
        "\"2100-01-01 00:00:00Z\"",
        "\"2100-01-01T00:00:00\"",
        "\"2100-01-01T00:00:00+0100\"",
        "\"2100-01-01T00:00:00+24:00\"",
        "\"2100-01-01T00:00:00Zx\"",
        "\"2100-1-01T00:00:00Z\"",
        "\"1970-01-01T00:00:00Z\"",
        "\"1970-01-01T01:00:00+01:00\"",
        "\"1969-12-31T23:59:59.999999Z\"",
        "\"9999-12-31T23:59:59-00:01\"",
        "\"+2100-01-01T00:00:00Z\"",
    };
    const char *good = "{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":"
                       "{\"type\":\"user\",\"id\":\"alice\"},\"expiresAt\":\"2100-01-01T00:00:00Z\"}";
    for (size_t i = 0; i < sizeof bad / sizeof bad[0]; i++) {
        char reply[1024];
        snprintf(reply, sizeof reply,
                 "{\"relationships\":[%s,{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":"
                 "{\"type\":\"user\",\"id\":\"bob\"},\"expiresAt\":%s},%s]}",
                 good, bad[i], good);
        fakeserver *s = fs_start(reply_json, reply);
        tupl_client *z = client(s, NULL);
        tupl_filter f = {"document", NULL, NULL, NULL};
        tupl_iter *it = tupl_read(z, NULL, &f);
        const char *item;
        tupl_error err;
        CHECK(tupl_next(it, &item, &err) == TUPL_OK && item, "%s: the good item before it: %s", bad[i], err.message);
        CHECK(tupl_next(it, &item, &err) == TUPL_INTERNAL && !item && strstr(err.message, "expiresAt"), "%s: %s %s", bad[i],
              tupl_code_name(err.code), item ? item : err.message);
        CHECK(!tupl_item_relationship(it), "%s: an item after the error", bad[i]);
        CHECK(tupl_next(it, &item, &err) == TUPL_OK && !item, "%s: the read went on after the error", bad[i]);
        tupl_iter_free(it);
        tupl_client_free(z);
        fs_stop(s);

        snprintf(reply, sizeof reply,
                 "{\"writtenAt\":\"w1\",\"orphans\":[{\"count\":1,\"sample\":[{\"resource\":{\"type\":\"document\","
                 "\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"},\"expiresAt\":%s}]}]}",
                 bad[i]);
        s = fs_start(reply_json, reply);
        z = client(s, NULL);
        tupl_schema_result *res = NULL;
        CHECK(tupl_write_schema(z, NULL, "definition user {}", true, false, &res, &err) == TUPL_INTERNAL && !res,
              "%s in a sample: %s", bad[i], tupl_code_name(err.code));
        tupl_schema_result_free(res);
        tupl_client_free(z);
        fs_stop(s);
    }
}

/* A sample's expiration is read too. */
static void test_samples_carry_expirations(void) {
    fakeserver *s = fs_start(reply_json, "{\"writtenAt\":\"w1\",\"orphans\":[{\"count\":2,\"sample\":[{\"resource\":"
                                         "{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":{\"type\":"
                                         "\"user\",\"id\":\"alice\"},\"expiresAt\":\"2100-01-01T00:00:00.123456Z\"},{\"resource\":"
                                         "{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":{\"type\":"
                                         "\"user\",\"id\":\"bob\"}}]}]}");
    tupl_client *z = client(s, NULL);
    tupl_schema_result *res = NULL;
    tupl_error err;
    CHECK(tupl_write_schema(z, NULL, "definition user {}", true, false, &res, &err) == TUPL_OK && res, "%s", err.message);
    if (res) {
        CHECK(res->n_orphans == 1 && res->orphans[0].n_sample == 2, "%zu groups", res->n_orphans);
        if (res->n_orphans == 1 && res->orphans[0].n_sample == 2) {
            CHECK(res->orphans[0].sample[0].expires_us == INT64_C(4102444800123456), "%lld", (long long)res->orphans[0].sample[0].expires_us);
            CHECK(res->orphans[0].sample[1].expires_us == TUPL_NO_EXPIRATION, "%lld", (long long)res->orphans[0].sample[1].expires_us);
        }
    }
    tupl_schema_result_free(res);
    tupl_client_free(z);
    fs_stop(s);
}

/* The calendar, against times worked out elsewhere: leap days, the first
 * and last microseconds there are, and a round trip of each. */
static void test_time_text(void) {
    struct {
        const char *text;
        int64_t us;
    } known[] = {
        {"1970-01-01T00:00:00.000001Z", 1},
        {"2000-02-29T00:00:00Z", INT64_C(951782400000000)},
        {"2026-12-31T00:00:00Z", INT64_C(1798675200000000)},
        {"2100-01-01T00:00:00.123456Z", INT64_C(4102444800123456)},
        {"2100-06-01T12:30:00Z", INT64_C(4115536200000000)},
        {"2101-02-03T04:05:06.7Z", INT64_C(4136846706700000)},
        {"9999-12-31T23:59:59.999999Z", INT64_C(253402300799999999)},
    };
    for (size_t i = 0; i < sizeof known / sizeof known[0]; i++) {
        int64_t us = -1;
        CHECK(tupl__parse_time(known[i].text, &us) && us == known[i].us, "%s: %lld, want %lld", known[i].text, (long long)us,
              (long long)known[i].us);
        char buf[32];
        tupl__format_time(known[i].us, buf);
        CHECK(strcmp(buf, known[i].text) == 0, "%lld: %s, want %s", (long long)known[i].us, buf, known[i].text);
    }
}

/* The JSON at path ("updates.0.relationship.caveat") in a request's body,
 * compact, or "(none)"; the caller's to free. */
static char *sent_at(fakeserver *s, int i, const char *path) {
    char *body = fs_body(s, i);
    cJSON *b = body ? cJSON_Parse(body) : NULL;
    const cJSON *v = b;
    char key[64];
    for (const char *p = path; v && *p;) {
        size_t n = strcspn(p, ".");
        snprintf(key, sizeof key, "%.*s", (int)n, p);
        v = cJSON_IsArray(v) ? cJSON_GetArrayItem(v, atoi(key)) : cJSON_GetObjectItemCaseSensitive(v, key);
        p += n + (p[n] == '.');
    }
    char *out = v ? cJSON_PrintUnformatted(v) : NULL;
    char *copy = strdup(out ? out : "(none)");
    cJSON_free(out);
    cJSON_Delete(b);
    free(body);
    return copy;
}

/* A caveat goes out with its name and its context as a JSON object, on a
 * touch, a create, a delete and a grant alike; none, no caveat at all. */
static void test_caveats_are_sent(void) {
    fakeserver *s = fs_start(reply_json, "{\"writtenAt\":\"t1\"}");
    tupl_client *z = client(s, NULL);
    tupl_relationship rels[5];
    for (int i = 0; i < 5; i++) {
        rels[i] = BOB_EDITS;
    }
    rels[1].caveat = (tupl_caveat){"on_net", NULL};
    rels[2].caveat = (tupl_caveat){"on_net", " {\"cidr\": \"10.0.0.0/8\", \"tags\": [\"a\", {\"b\": true}]}\n"};
    rels[3].caveat = (tupl_caveat){"on_net", ""};
    rels[4].caveat = (tupl_caveat){"", NULL};
    rels[4].expires_us = INT64_C(4102444800000000);
    tupl_relationship both = rels[2];
    both.expires_us = INT64_C(4102444800000000);
    const char *want[] = {
        "(none)",
        "{\"name\":\"on_net\"}",
        "{\"name\":\"on_net\",\"context\":{\"cidr\":\"10.0.0.0/8\",\"tags\":[\"a\",{\"b\":true}]}}",
        "{\"name\":\"on_net\"}",
        "(none)",
    };
    tupl_write_op ops[] = {{TUPL_TOUCH, rels, 5, NULL}, {TUPL_CREATE, &rels[2], 1, NULL}, {TUPL_DELETE, &rels[1], 1, NULL}};
    tupl_token tok;
    tupl_error err;
    CHECK(tupl_write(z, NULL, ops, 3, &tok, &err) == TUPL_OK, "%s", err.message);
    CHECK(tupl_grant(z, NULL, &both, 1, &tok, &err) == TUPL_OK, "%s", err.message);
    for (int i = 0; i < 7; i++) {
        char path[64];
        snprintf(path, sizeof path, "updates.%d.relationship.caveat", i);
        char *got = sent_at(s, 0, path);
        const char *w = i < 5 ? want[i] : i == 5 ? want[2] : want[1];
        CHECK(strcmp(got, w) == 0, "update %d sent %s, want %s", i, got, w);
        free(got);
    }
    char *got = sent_at(s, 1, "updates.0.relationship");
    CHECK(same_json(got, "{\"resource\":{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"editor\",\"subject\":{\"type\":\"user\","
                         "\"id\":\"bob\"},\"expiresAt\":\"2100-01-01T00:00:00Z\",\"caveat\":{\"name\":\"on_net\",\"context\":"
                         "{\"cidr\":\"10.0.0.0/8\",\"tags\":[\"a\",{\"b\":true}]}}}"),
          "a grant with both sent %s", got);
    free(got);
    tupl_client_free(z);
    fs_stop(s);
}

/* A context that isn't one JSON object, or one without a caveat's name, is
 * refused before anything is sent. */
static void test_bad_caveats_are_not_sent(void) {
    fakeserver *s = fs_start(reply_json, "{\"writtenAt\":\"t1\"}");
    tupl_client *z = client(s, NULL);
    const char *bad[] = {"[1]", "\"x\"", "1", "null", "true", "{", "{\"a\":1} x", "{}{}", "{\"a\":}", "x"};
    for (size_t i = 0; i < sizeof bad / sizeof bad[0]; i++) {
        tupl_relationship r = BOB_EDITS;
        r.caveat = (tupl_caveat){"on_net", bad[i]};
        tupl_token tok;
        tupl_error err;
        CHECK(tupl_grant(z, NULL, &r, 1, &tok, &err) == TUPL_INVALID_ARGUMENT && strcmp(err.reason, "invalid") == 0 &&
                  strstr(err.message, "context"),
              "%s: %s %s", bad[i], tupl_code_name(err.code), err.message);
    }
    tupl_caveat nameless[] = {{NULL, "{\"cidr\":\"10.0.0.0/8\"}"}, {"", "{}"}};
    for (size_t i = 0; i < 2; i++) {
        tupl_relationship r = BOB_EDITS;
        r.caveat = nameless[i];
        tupl_token tok;
        tupl_error err;
        CHECK(tupl_grant(z, NULL, &r, 1, &tok, &err) == TUPL_INVALID_ARGUMENT && strcmp(err.reason, "invalid") == 0 &&
                  strstr(err.message, "name"),
              "a context without a name: %s %s", tupl_code_name(err.code), err.message);
    }
    CHECK(fs_count(s) == 0, "%d sent", fs_count(s));
    tupl_client_free(z);
    fs_stop(s);
}

static void reply_by_path(const fs_request *req, fs_reply *r, void *arg) {
    (void)arg;
    if (strstr(req->path, "BulkCheck")) {
        r->body = "{\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"},{\"result\":\"RESULT_HAS_PERMISSION\"},"
                  "{\"result\":\"RESULT_HAS_PERMISSION\"}]}";
    } else if (strstr(req->path, "Lookup")) {
        bool subjects = strstr(req->path, "LookupSubjects") != NULL;
        bool first = strstr(req->body, "\"cursor\":\"\"") != NULL;
        r->body = subjects ? (first ? "{\"subjectIds\":[\"alice\"],\"nextCursor\":\"n\"}" : "{\"subjectIds\":[\"bob\"]}")
                           : (first ? "{\"resourceIds\":[\"a\"],\"nextCursor\":\"n\"}" : "{\"resourceIds\":[\"b\"]}");
    } else {
        r->body = "{\"result\":\"RESULT_HAS_PERMISSION\"}";
    }
}

static void drain_all(tupl_iter *it) {
    const char *item;
    tupl_error err;
    while (tupl_next(it, &item, &err) == TUPL_OK && item) {
    }
    CHECK(err.code == TUPL_OK, "%s", err.message);
    tupl_iter_free(it);
}

/* A request's context goes out as a JSON object: on a check, a decide, an
 * explain, each check of a check_all, and every page of both lookups. None,
 * NULL or "", sends no context at all. */
static void test_contexts_are_sent(void) {
    fakeserver *s = fs_start(reply_by_path, NULL);
    tupl_client *z = client(s, NULL);
    const char *ip = "{\"user_ip\": \"10.1.2.3\"}";
    const char *want = "{\"user_ip\":\"10.1.2.3\"}";
    tupl_check_request with = ALICE_EDITS, empty = ALICE_EDITS;
    with.context = ip;
    empty.context = "";
    tupl_error err;
    bool allowed;
    CHECK(tupl_check(z, NULL, &with, &allowed, &err) == TUPL_OK && allowed, "%s", err.message);
    tupl_decision *d = NULL;
    CHECK(tupl_decide(z, NULL, &with, &d, &err) == TUPL_OK && d, "%s", err.message);
    tupl_decision_free(d);
    tupl_explanation *e = NULL;
    CHECK(tupl_explain(z, NULL, &with, &allowed, &e, &err) == TUPL_OK, "%s", err.message);
    tupl_explanation_free(e);
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK, "%s", err.message);
    CHECK(tupl_check(z, NULL, &empty, &allowed, &err) == TUPL_OK, "%s", err.message);
    tupl_check_request reqs[3] = {with, ALICE_EDITS, with};
    reqs[2].context = "{\"cidr\":\"10.0.0.0/8\"}";
    bool all[3];
    CHECK(tupl_check_all(z, NULL, reqs, 3, all, &err) == TUPL_OK && all[0] && all[1] && all[2], "%s", err.message);
    const char *checks[] = {want, want, want, "(none)", "(none)"};
    for (int i = 0; i < 5; i++) {
        char *got = sent_at(s, i, "context");
        CHECK(strcmp(got, checks[i]) == 0, "check %d sent the context %s, want %s", i, got, checks[i]);
        free(got);
    }
    const char *items[] = {want, "(none)", "{\"cidr\":\"10.0.0.0/8\"}"};
    for (int i = 0; i < 3; i++) {
        char path[32];
        snprintf(path, sizeof path, "items.%d.context", i);
        char *got = sent_at(s, 5, path);
        CHECK(strcmp(got, items[i]) == 0, "check_all item %d sent the context %s, want %s", i, got, items[i]);
        free(got);
    }

    tupl_lookup_request lr = {"document", "view", {"user", "alice", NULL}, ip};
    drain_all(tupl_lookup(z, NULL, &lr));
    tupl_subjects_request sr = {{"document", "readme"}, "view", "user", ip};
    drain_all(tupl_lookup_subjects(z, NULL, &sr));
    lr.context = TUPL_NO_CONTEXT;
    drain_all(tupl_lookup(z, NULL, &lr));
    sr.context = "";
    drain_all(tupl_lookup_subjects(z, NULL, &sr));
    CHECK(fs_count(s) == 14, "%d requests, want 6 and 4 lookups of 2 pages", fs_count(s));
    for (int i = 6; i < 14; i++) {
        char *got = sent_at(s, i, "context");
        const char *w = i < 10 ? want : "(none)";
        CHECK(strcmp(got, w) == 0, "lookup page %d sent the context %s, want %s", i, got, w);
        free(got);
    }
    tupl_client_free(z);
    fs_stop(s);
}

/* A request's context that isn't one JSON object is refused, with what is
 * wrong, before anything is sent. */
static void test_bad_contexts_are_not_sent(void) {
    fakeserver *s = fs_start(reply_by_path, NULL);
    tupl_client *z = client(s, NULL);
    const char *bad[] = {"[]", "\"x\"", "7", "null", "{", "{} {}", "{\"a\":1}]"};
    for (size_t i = 0; i < sizeof bad / sizeof bad[0]; i++) {
        tupl_check_request r = ALICE_EDITS;
        r.context = bad[i];
        tupl_check_request reqs[2] = {ALICE_EDITS, r};
        tupl_lookup_request lr = {"document", "view", {"user", "alice", NULL}, bad[i]};
        tupl_subjects_request sr = {{"document", "readme"}, "view", "user", bad[i]};
        tupl_error errs[6];
        bool allowed = true, all[2] = {true, true};
        tupl_decision *d = (tupl_decision *)1;
        tupl_explanation *e = (tupl_explanation *)1;
        tupl_code got[6] = {
            tupl_check(z, NULL, &r, &allowed, &errs[0]),
            tupl_check_all(z, NULL, reqs, 2, all, &errs[1]),
            tupl_decide(z, NULL, &r, &d, &errs[2]),
            tupl_explain(z, NULL, &r, &allowed, &e, &errs[3]),
        };
        const char *item = "x";
        tupl_iter *it = tupl_lookup(z, NULL, &lr);
        got[4] = tupl_next(it, &item, &errs[4]);
        CHECK(!item, "%s: a lookup gave an item", bad[i]);
        tupl_iter_free(it);
        it = tupl_lookup_subjects(z, NULL, &sr);
        got[5] = tupl_next(it, &item, &errs[5]);
        CHECK(!item, "%s: a subject lookup gave an item", bad[i]);
        tupl_iter_free(it);
        for (int k = 0; k < 6; k++) {
            CHECK(got[k] == TUPL_INVALID_ARGUMENT && errs[k].code == TUPL_INVALID_ARGUMENT && strcmp(errs[k].reason, "invalid") == 0 &&
                      strstr(errs[k].message, "context"),
                  "%s, call %d: %s %s", bad[i], k, tupl_code_name(got[k]), errs[k].message);
        }
        CHECK(!allowed && !all[0] && !all[1] && !d && !e, "%s: a refused call gave an answer", bad[i]);
    }
    CHECK(fs_count(s) == 0, "%d sent", fs_count(s));
    tupl_client_free(z);
    fs_stop(s);
}

/* A read's caveats come back with their names and their contexts, compact
 * with the keys sorted at every level, before any expiration: in the text
 * and in the struct. An empty context is none. */
static void test_caveats_are_read(void) {
    fakeserver *s = fs_start(reply_json, "{\"relationships\":["
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"user\",\"id\":\"alice\"},\"caveat\":{\"name\":\"on_net\",\"context\":"
                                         "{\"zone\": \"b\", \"cidr\": \"10.0.0.0/8\", \"tags\": [\"y\", {\"z\": true, \"a\": null}],"
                                         " \"m\": {\"q\": \"1\", \"p\": false}}}},"
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"user\",\"id\":\"bob\"},\"expiresAt\":\"2100-01-01T00:00:00Z\",\"caveat\":"
                                         "{\"name\":\"on_net\",\"context\":{\"cidr\":\"10.0.0.0/8\"}}},"
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"c\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"team\",\"id\":\"eng\",\"relation\":\"member\"},\"caveat\":{\"name\":\"weekday\"}},"
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"d\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"user\",\"id\":\"carol\"},\"caveat\":{\"name\":\"on_net\",\"context\":{}}},"
                                         "{\"resource\":{\"type\":\"document\",\"id\":\"e\"},\"relation\":\"viewer\",\"subject\":"
                                         "{\"type\":\"user\",\"id\":\"dave\"}}]}");
    tupl_client *z = client(s, NULL);
    tupl_filter f = {"document", NULL, NULL, NULL};
    tupl_iter *it = tupl_read(z, NULL, &f);
    struct {
        const char *name, *context, *text;
    } want[] = {
        {"on_net", "{\"cidr\":\"10.0.0.0/8\",\"m\":{\"p\":false,\"q\":\"1\"},\"tags\":[\"y\",{\"a\":null,\"z\":true}],\"zone\":\"b\"}",
         "document:a#viewer@user:alice[on_net:{\"cidr\":\"10.0.0.0/8\",\"m\":{\"p\":false,\"q\":\"1\"},\"tags\":[\"y\",{\"a\":null,"
         "\"z\":true}],\"zone\":\"b\"}]"},
        {"on_net", "{\"cidr\":\"10.0.0.0/8\"}",
         "document:b#viewer@user:bob[on_net:{\"cidr\":\"10.0.0.0/8\"}][expiration:2100-01-01T00:00:00Z]"},
        {"weekday", "", "document:c#viewer@team:eng#member[weekday]"},
        {"on_net", "", "document:d#viewer@user:carol[on_net]"},
        {"", "", "document:e#viewer@user:dave"},
    };
    const char *item;
    tupl_error err;
    for (size_t i = 0; i < sizeof want / sizeof want[0]; i++) {
        CHECK(tupl_next(it, &item, &err) == TUPL_OK && item && strcmp(item, want[i].text) == 0, "item %zu: %s", i,
              item ? item : err.message);
        const tupl_relationship *r = tupl_item_relationship(it);
        CHECK(r && r->caveat.name && r->caveat.context && strcmp(r->caveat.name, want[i].name) == 0 &&
                  strcmp(r->caveat.context, want[i].context) == 0,
              "item %zu: caveat %s, context %s", i, r && r->caveat.name ? r->caveat.name : "NULL",
              r && r->caveat.context ? r->caveat.context : "NULL");
    }
    CHECK(tupl_next(it, &item, &err) == TUPL_OK && !item, "the read didn't end");
    tupl_iter_free(it);

    /* An iterator freed at an item with a context leaks nothing. */
    it = tupl_read(z, NULL, &f);
    CHECK(tupl_next(it, &item, &err) == TUPL_OK && item && tupl_item_relationship(it) &&
              *tupl_item_relationship(it)->caveat.context,
          "%s", item ? item : err.message);
    tupl_iter_free(it);
    tupl_client_free(z);
    fs_stop(s);
}

/* A caveat that can't be one is an error, never a relationship without
 * one: on a read, after the items before it, and in a schema result's
 * sample. */
static void test_bad_caveats_in_replies_are_internal(void) {
    const char *bad[] = {
        "\"on_net\"", "1", "null", "[]", "{}", "{\"name\":\"\"}", "{\"name\":1}", "{\"name\":null}", "{\"context\":{\"a\":\"b\"}}",
        "{\"name\":\"on_net\",\"context\":[]}", "{\"name\":\"on_net\",\"context\":\"{}\"}", "{\"name\":\"on_net\",\"context\":null}",
        "{\"name\":\"on_net\",\"context\":1}",
    };
    const char *good = "{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":"
                       "{\"type\":\"user\",\"id\":\"alice\"},\"caveat\":{\"name\":\"on_net\"}}";
    for (size_t i = 0; i < sizeof bad / sizeof bad[0]; i++) {
        char reply[1024];
        snprintf(reply, sizeof reply,
                 "{\"relationships\":[%s,{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":"
                 "{\"type\":\"user\",\"id\":\"bob\"},\"caveat\":%s},%s]}",
                 good, bad[i], good);
        fakeserver *s = fs_start(reply_json, reply);
        tupl_client *z = client(s, NULL);
        tupl_filter f = {"document", NULL, NULL, NULL};
        tupl_iter *it = tupl_read(z, NULL, &f);
        const char *item;
        tupl_error err;
        CHECK(tupl_next(it, &item, &err) == TUPL_OK && item, "%s: the good item before it: %s", bad[i], err.message);
        CHECK(tupl_next(it, &item, &err) == TUPL_INTERNAL && !item && strstr(err.message, "caveat"), "%s: %s %s", bad[i],
              tupl_code_name(err.code), item ? item : err.message);
        CHECK(!tupl_item_relationship(it), "%s: an item after the error", bad[i]);
        CHECK(tupl_next(it, &item, &err) == TUPL_OK && !item, "%s: the read went on after the error", bad[i]);
        tupl_iter_free(it);
        tupl_client_free(z);
        fs_stop(s);

        snprintf(reply, sizeof reply,
                 "{\"writtenAt\":\"w1\",\"orphans\":[{\"count\":1,\"sample\":[{\"resource\":{\"type\":\"document\","
                 "\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"},\"caveat\":%s}]}]}",
                 bad[i]);
        s = fs_start(reply_json, reply);
        z = client(s, NULL);
        tupl_schema_result *res = NULL;
        CHECK(tupl_write_schema(z, NULL, "definition user {}", true, false, &res, &err) == TUPL_INTERNAL && !res,
              "%s in a sample: %s", bad[i], tupl_code_name(err.code));
        tupl_schema_result_free(res);
        tupl_client_free(z);
        fs_stop(s);
    }
}

/* A sample's caveat is read too, its context sorted. */
static void test_samples_carry_caveats(void) {
    fakeserver *s = fs_start(reply_json, "{\"writtenAt\":\"w1\",\"orphans\":[{\"count\":2,\"sample\":[{\"resource\":"
                                         "{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":{\"type\":"
                                         "\"user\",\"id\":\"alice\"},\"caveat\":{\"name\":\"on_net\",\"context\":{\"z\":\"1\","
                                         "\"cidr\":\"10.0.0.0/8\"}}},{\"resource\":{\"type\":\"document\",\"id\":\"b\"},"
                                         "\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"}}]}]}");
    tupl_client *z = client(s, NULL);
    tupl_schema_result *res = NULL;
    tupl_error err;
    CHECK(tupl_write_schema(z, NULL, "definition user {}", true, false, &res, &err) == TUPL_OK && res, "%s", err.message);
    if (res) {
        CHECK(res->n_orphans == 1 && res->orphans[0].n_sample == 2, "%zu groups", res->n_orphans);
        if (res->n_orphans == 1 && res->orphans[0].n_sample == 2) {
            const tupl_caveat *a = &res->orphans[0].sample[0].caveat, *b = &res->orphans[0].sample[1].caveat;
            CHECK(strcmp(a->name, "on_net") == 0 && strcmp(a->context, "{\"cidr\":\"10.0.0.0/8\",\"z\":\"1\"}") == 0, "%s %s", a->name,
                  a->context);
            CHECK(b->name && b->context && !*b->name && !*b->context, "a sample without a caveat has one");
        }
    }
    tupl_schema_result_free(res);
    tupl_client_free(z);
    fs_stop(s);
}

/* A decision is allowed only on RESULT_HAS_PERMISSION, conditional on
 * RESULT_CONDITIONAL with the missing parameters in the server's order, and
 * denied on anything else; tupl_check and tupl_check_all read a
 * conditional answer as false. */
static void test_decisions(void) {
    struct {
        const char *reply;
        tupl_result want;
        const char *missing; /* joined by spaces */
    } rs[] = {
        {"{\"result\":\"RESULT_HAS_PERMISSION\",\"checkedAt\":\"t\"}", TUPL_ALLOWED, ""},
        {"{\"result\":\"RESULT_CONDITIONAL\",\"checkedAt\":\"t\",\"missingContext\":[\"cidr\",\"user_ip\"]}", TUPL_CONDITIONAL,
         "cidr user_ip"},
        {"{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[\"user_ip\"],\"allowed\":true}", TUPL_CONDITIONAL, "user_ip"},
        {"{\"result\":\"RESULT_CONDITIONAL\"}", TUPL_CONDITIONAL, ""},
        {"{\"result\":\"RESULT_NO_PERMISSION\",\"missingContext\":[\"user_ip\"]}", TUPL_DENIED, ""},
        {"{\"result\":\"RESULT_HAS_PERMISSION\",\"missingContext\":[\"user_ip\"]}", TUPL_ALLOWED, ""},
        {"{\"result\":\"RESULT_SOMETHING_NEW\",\"allowed\":true}", TUPL_DENIED, ""},
        {"{\"result\":3}", TUPL_DENIED, ""},
        {"{}", TUPL_DENIED, ""},
    };
    for (size_t i = 0; i < sizeof rs / sizeof rs[0]; i++) {
        fakeserver *s = fs_start(reply_json, (void *)rs[i].reply);
        tupl_client *z = client(s, NULL);
        tupl_decision *d = NULL;
        tupl_error err;
        CHECK(tupl_decide(z, NULL, &ALICE_EDITS, &d, &err) == TUPL_OK && d, "%s: %s", rs[i].reply, err.message);
        if (d) {
            char missing[128] = "";
            for (size_t j = 0; j < d->n_missing; j++) {
                snprintf(missing + strlen(missing), sizeof missing - strlen(missing), "%s%s", j ? " " : "", d->missing[j]);
            }
            CHECK(d->result == rs[i].want && strcmp(missing, rs[i].missing) == 0 && (d->n_missing > 0) == (d->missing != NULL),
                  "%s: result %d, missing \"%s\"", rs[i].reply, d->result, missing);
        }
        tupl_decision_free(d);
        bool allowed = rs[i].want != TUPL_ALLOWED;
        CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK && allowed == (rs[i].want == TUPL_ALLOWED),
              "check %s: allowed %d", rs[i].reply, allowed);
        char *body = fs_body(s, 0);
        CHECK(same_json(body, "{\"consistency\":{\"minimizeLatency\":true},\"resource\":{\"type\":\"document\",\"id\":\"readme\"},"
                              "\"permission\":\"edit\",\"subject\":{\"type\":\"user\",\"id\":\"alice\"},\"explain\":false}"),
              "decide sent %s", body);
        free(body);
        tupl_client_free(z);
        fs_stop(s);

        char bulk[256];
        snprintf(bulk, sizeof bulk, "{\"results\":[%s]}", rs[i].reply);
        s = fs_start(reply_json, bulk);
        z = client(s, NULL);
        allowed = rs[i].want != TUPL_ALLOWED;
        CHECK(tupl_check_all(z, NULL, &ALICE_EDITS, 1, &allowed, &err) == TUPL_OK && allowed == (rs[i].want == TUPL_ALLOWED),
              "check_all %s: allowed %d", rs[i].reply, allowed);
        tupl_client_free(z);
        fs_stop(s);
    }

    /* missingContext is read strictly: anything but a list of strings is
     * internal, and no decision. */
    const char *bad[] = {
        "{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":\"user_ip\"}",
        "{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[1]}",
        "{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[\"a\",null]}",
        "{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":{}}",
        "{\"result\":\"RESULT_HAS_PERMISSION\",\"missingContext\":[[]]}",
    };
    for (size_t i = 0; i < sizeof bad / sizeof bad[0]; i++) {
        fakeserver *s = fs_start(reply_json, (void *)bad[i]);
        tupl_client *z = client(s, NULL);
        tupl_decision *d = (tupl_decision *)1;
        tupl_error err;
        CHECK(tupl_decide(z, NULL, &ALICE_EDITS, &d, &err) == TUPL_INTERNAL && !d, "%s: %s", bad[i], tupl_code_name(err.code));
        tupl_client_free(z);
        fs_stop(s);
    }

    /* An error gives no decision. */
    row r = {503, "Content-Type: application/json\r\n", "{\"code\":\"unavailable\",\"message\":\"down\"}"};
    fakeserver *s = fs_start(reply_row, &r);
    tupl_client *z = client(s, NULL);
    tupl_decision *d = (tupl_decision *)1;
    tupl_error err;
    CHECK(tupl_decide(z, NULL, &ALICE_EDITS, &d, &err) == TUPL_UNAVAILABLE && !d, "%s", tupl_code_name(err.code));
    tupl_client_free(z);
    fs_stop(s);
}

static void test_nulls_are_invalid(void) {
    fakeserver *s = fs_start(reply_json, "{}");
    tupl_client *z = client(s, NULL);
    tupl_error err;
    bool allowed;
    tupl_token tok;
    tupl_check_request no_permission = {{"document", "readme"}, NULL, {"user", "alice", NULL}, TUPL_LEGACY_NONE, TUPL_NO_CONTEXT};
    tupl_check_request bad_legacy = {{"document", "readme"}, "edit", {"user", "alice", NULL}, (tupl_legacy)7, TUPL_NO_CONTEXT};
    tupl_relationship no_id = {{"document", NULL}, "editor", {"user", "bob", NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT};
    tupl_write_op no_rels = {TUPL_TOUCH, NULL, 2, NULL};
    tupl_write_op no_filter = {TUPL_REQUIRE, NULL, 0, NULL};
    tupl_write_op bad_kind = {(tupl_op_kind)99, NULL, 0, NULL};
    tupl_code got[] = {
        tupl_check(NULL, NULL, &ALICE_EDITS, &allowed, &err),
        tupl_check(z, NULL, NULL, &allowed, &err),
        tupl_check(z, NULL, &no_permission, &allowed, &err),
        tupl_check(z, NULL, &bad_legacy, &allowed, &err),
        tupl_check_all(z, NULL, &bad_legacy, 1, &allowed, &err),
        tupl_check(z, NULL, &ALICE_EDITS, NULL, &err),
        tupl_check_all(z, NULL, NULL, 1, &allowed, &err),
        tupl_grant(z, NULL, &no_id, 1, &tok, &err),
        tupl_grant(z, NULL, NULL, 1, &tok, &err),
        tupl_write(z, NULL, &no_rels, 1, &tok, &err),
        tupl_write(z, NULL, &no_filter, 1, &tok, &err),
        tupl_write(z, NULL, &bad_kind, 1, &tok, &err),
        tupl_write(z, NULL, NULL, 1, &tok, &err),
        tupl_write_schema(z, NULL, NULL, false, false, &(tupl_schema_result *){NULL}, &err),
        tupl_decide(NULL, NULL, &ALICE_EDITS, &(tupl_decision *){NULL}, &err),
        tupl_decide(z, NULL, &ALICE_EDITS, NULL, &err),
        tupl_decide(z, NULL, NULL, &(tupl_decision *){NULL}, &err),
        tupl_decide(z, NULL, &bad_legacy, &(tupl_decision *){NULL}, &err),
    };
    for (size_t i = 0; i < sizeof got / sizeof got[0]; i++) {
        CHECK(got[i] == TUPL_INVALID_ARGUMENT, "call %zu: %s", i, tupl_code_name(got[i]));
    }
    tupl_iter *it = tupl_read(z, NULL, NULL);
    const char *item;
    CHECK(tupl_next(it, &item, &err) == TUPL_INVALID_ARGUMENT && !item, "read(NULL): %s", tupl_code_name(err.code));
    CHECK(tupl_next(it, &item, &err) == TUPL_OK && !item, "a broken iterator went on");
    tupl_iter_free(it);
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, NULL) == TUPL_OK, "a NULL err works");
    CHECK(fs_count(s) == 1, "%d bad calls were sent", fs_count(s) - 1);
    tupl_client_free(z);
    fs_stop(s);
}

static void test_schema_calls(void) {
    fakeserver *s = fs_start(reply_json, "{\"schema\":\"definition user {}\",\"readAt\":\"r1\"}");
    tupl_client *z = client(s, NULL);
    char *schema = NULL;
    tupl_token tok;
    tupl_error err;
    CHECK(tupl_read_schema(z, NULL, &schema, &tok, &err) == TUPL_OK && schema && strcmp(schema, "definition user {}") == 0 &&
              strcmp(tok.s, "r1") == 0,
          "%s", err.message);
    tupl_free(schema);
    tupl_client_free(z);
    fs_stop(s);

    s = fs_start(reply_json, "{\"writtenAt\":\"w1\",\"warnings\":[\"a\",\"b\"],\"orphans\":["
                             "{\"reason\":\"relation removed\",\"filter\":{\"resourceType\":\"document\",\"relation\":\"viewer\","
                             "\"subject\":{\"type\":\"team\",\"relation\":\"member\"}},\"count\":3,\"sample\":[{\"resource\":"
                             "{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"viewer\",\"subject\":{\"type\":\"team\","
                             "\"id\":\"eng\",\"relation\":\"member\"}}]},{\"filter\":{\"resourceType\":\"folder\",\"subject\":"
                             "{\"type\":\"user\"}},\"count\":2}]}");
    z = client(s, NULL);
    tupl_schema_result *res = NULL;
    CHECK(tupl_write_schema(z, NULL, "definition user {}", true, false, &res, &err) == TUPL_OK && res, "%s", err.message);
    if (res) {
        CHECK(strcmp(res->token.s, "w1") == 0 && res->n_warnings == 2 && strcmp(res->warnings[0], "a") == 0 &&
                  strcmp(res->warnings[1], "b") == 0 && res->n_orphans == 2 && res->total_orphans == 5,
              "%s, %zu warnings, %zu groups, %lld orphans", res->token.s, res->n_warnings, res->n_orphans,
              (long long)res->total_orphans);
        const tupl_orphans *g = &res->orphans[0];
        CHECK(strcmp(g->reason, "relation removed") == 0 && strcmp(g->filter.resource_type, "document") == 0 &&
                  strcmp(g->filter.resource_id, "") == 0 && strcmp(g->filter.relation, "viewer") == 0 && g->filter.subject &&
                  strcmp(g->filter.subject->type, "team") == 0 && strcmp(g->filter.subject->relation, "member") == 0 &&
                  g->count == 3 && g->n_sample == 1,
              "group 0: %s %s#%s", g->reason, g->filter.resource_type, g->filter.relation);
        const tupl_relationship *r = &g->sample[0];
        CHECK(strcmp(r->resource.type, "document") == 0 && strcmp(r->resource.id, "readme") == 0 &&
                  strcmp(r->relation, "viewer") == 0 && strcmp(r->subject.type, "team") == 0 && strcmp(r->subject.id, "eng") == 0 &&
                  strcmp(r->subject.relation, "member") == 0,
              "the sample is %s:%s#%s@%s:%s#%s", r->resource.type, r->resource.id, r->relation, r->subject.type, r->subject.id,
              r->subject.relation);
        /* A missing subject relation matches any: NULL, not "". */
        g = &res->orphans[1];
        CHECK(strcmp(g->reason, "") == 0 && g->filter.subject && g->filter.subject->relation == NULL && g->count == 2 &&
                  g->n_sample == 0 && g->sample == NULL,
              "group 1: %s", g->reason);
    }
    tupl_schema_result_free(res);
    char *body = fs_body(s, 0);
    CHECK(same_json(body, "{\"schema\":\"definition user {}\",\"force\":true,\"dryRun\":false}"), "%s", body);
    free(body);
    tupl_client_free(z);
    fs_stop(s);
}

/* What the server returns is read strictly: a field of the wrong type, or a
 * count that isn't an int32 (never a cast that overflows), is internal. */
static void test_schema_results_are_read_strictly(void) {
    struct {
        const char *reply;
        tupl_code want;
        int64_t orphans;
    } rs[] = {
        {"{\"orphans\":[{\"count\":2},{\"count\":2147483647},{}]}", TUPL_OK, 2147483649LL},
        {"{}", TUPL_OK, 0},
        {"{\"orphans\":[{\"count\":0}]}", TUPL_OK, 0},
        {"{\"orphans\":[{\"count\":1},{\"count\":-1}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"count\":1e300}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"count\":9e18},{\"count\":9e18}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"count\":2147483648}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"count\":-1}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"count\":1.5}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"count\":\"5\"}]}", TUPL_INTERNAL, 0},
        {"{\"warnings\":[1]}", TUPL_INTERNAL, 0},
        {"{\"warnings\":\"a\"}", TUPL_INTERNAL, 0},
        {"{\"orphans\":{}}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[1]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"reason\":7}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"filter\":[]}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"filter\":{\"subject\":\"user\"}}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"filter\":{\"subject\":{\"nonWildcard\":1}}}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"sample\":[1]}]}", TUPL_INTERNAL, 0},
        {"{\"orphans\":[{\"sample\":[{\"subject\":[]}]}]}", TUPL_INTERNAL, 0},
    };
    for (size_t i = 0; i < sizeof rs / sizeof rs[0]; i++) {
        fakeserver *s = fs_start(reply_json, (void *)rs[i].reply);
        tupl_client *z = client(s, NULL);
        tupl_schema_result *res = NULL;
        tupl_error err;
        tupl_code c = tupl_write_schema(z, NULL, "definition user {}", false, true, &res, &err);
        CHECK(c == rs[i].want && (res != NULL) == (c == TUPL_OK) && (!res || res->total_orphans == rs[i].orphans),
              "%s: %s, %lld orphans", rs[i].reply, tupl_code_name(c), res ? (long long)res->total_orphans : -1LL);
        tupl_schema_result_free(res);
        tupl_client_free(z);
        fs_stop(s);
    }
}

/* Zero takes the default; a negative option is refused. A huge backoff
 * waits at most 2s: the first wait is at most 2s, so a 2.5s timeout always
 * reaches the second, where the base is doubled. */
static void test_options(void) {
    tupl_options bad[] = {{-1, 0, 0}, {0, -1, 0}, {0, 0, -1}};
    for (size_t i = 0; i < 3; i++) {
        tupl_error err;
        tupl_client *z = tupl_client_new("http://127.0.0.1:1", NULL, &bad[i], &err);
        CHECK(!z && err.code == TUPL_INVALID_ARGUMENT && strcmp(err.reason, "invalid") == 0, "options %zu: %s", i,
              tupl_code_name(err.code));
        tupl_client_free(z);
    }
    row r = {503, "", ""};
    fakeserver *s = fs_start(reply_row, &r);
    tupl_options huge = {2500, 0, INT64_MAX};
    tupl_error err;
    tupl_client *z = tupl_client_new(fs_url(s), NULL, &huge, &err);
    bool allowed;
    CHECK(tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_UNAVAILABLE, "%s", tupl_code_name(err.code));
    CHECK(fs_count(s) >= 2, "%d sends; the first wait can't pass a 2.5s deadline", fs_count(s));
    tupl_client_free(z);
    fs_stop(s);
}

/* An explanation is read into a tree of structs, every field, strictly. */
static void test_explanations(void) {
    fakeserver *s = fs_start(reply_json, "{\"result\":\"RESULT_HAS_PERMISSION\",\"explanation\":{\"kind\":\"permission\",\"allowed\":true,"
                                         "\"object\":{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"edit\",\"expr\":\"owner\","
                                         "\"note\":\"n\",\"more\":2,\"children\":[{\"kind\":\"relationship\",\"allowed\":true,"
                                         "\"relationship\":\"document:readme#owner@user:alice\"},{\"kind\":\"nil\"}]}}");
    tupl_client *z = client(s, NULL);
    bool allowed = false;
    tupl_explanation *e = NULL;
    tupl_error err;
    CHECK(tupl_explain(z, NULL, &ALICE_EDITS, &allowed, &e, &err) == TUPL_OK && allowed && e, "%s", err.message);
    if (e) {
        CHECK(strcmp(e->kind, "permission") == 0 && e->allowed && strcmp(e->object.type, "document") == 0 &&
                  strcmp(e->object.id, "readme") == 0 && strcmp(e->relation, "edit") == 0 && strcmp(e->expr, "owner") == 0 &&
                  strcmp(e->note, "n") == 0 && strcmp(e->relationship, "") == 0 && e->more == 2 && e->n_children == 2,
              "%s %s:%s#%s, %zu children", e->kind, e->object.type, e->object.id, e->relation, e->n_children);
        const tupl_explanation *c = &e->children[0], *d = &e->children[1];
        CHECK(strcmp(c->kind, "relationship") == 0 && c->allowed && strcmp(c->relationship, "document:readme#owner@user:alice") == 0 &&
                  c->n_children == 0 && c->children == NULL,
              "child 0: %s %s", c->kind, c->relationship);
        CHECK(strcmp(d->kind, "nil") == 0 && !d->allowed && strcmp(d->object.type, "") == 0 && strcmp(d->note, "") == 0 && d->more == 0,
              "child 1: %s", d->kind);
    }
    tupl_explanation_free(e);
    char *body = fs_body(s, 0);
    CHECK(body && strstr(body, "\"explain\":true"), "%s", body);
    free(body);
    tupl_client_free(z);
    fs_stop(s);

    /* A reply without one has none. */
    s = fs_start(reply_json, "{\"result\":\"RESULT_NO_PERMISSION\"}");
    z = client(s, NULL);
    e = (tupl_explanation *)1;
    CHECK(tupl_explain(z, NULL, &ALICE_EDITS, &allowed, &e, &err) == TUPL_OK && !allowed && !e, "%s", err.message);
    tupl_client_free(z);
    fs_stop(s);

    /* A broken one is internal, and denied. */
    const char *bad[] = {
        "{\"kind\":5}",          "{\"allowed\":\"yes\"}",     "{\"object\":\"document:readme\"}",
        "{\"object\":{\"id\":1}}", "{\"children\":{}}",        "{\"children\":[1]}",
        "{\"children\":[{\"note\":[]}]}", "{\"more\":1.5}", "{\"more\":-1}",
        "1",
    };
    for (size_t i = 0; i < sizeof bad / sizeof bad[0]; i++) {
        char reply[256];
        snprintf(reply, sizeof reply, "{\"result\":\"RESULT_HAS_PERMISSION\",\"explanation\":%s}", bad[i]);
        s = fs_start(reply_json, reply);
        z = client(s, NULL);
        allowed = true;
        e = (tupl_explanation *)1;
        tupl_code c = tupl_explain(z, NULL, &ALICE_EDITS, &allowed, &e, &err);
        CHECK(c == TUPL_INTERNAL && !allowed && !e, "%s: %s, allowed %d", bad[i], tupl_code_name(c), allowed);
        tupl_client_free(z);
        fs_stop(s);
    }
}

/* conditional is read on every node, nested ones too: absent is false,
 * and anything but a bool is internal. */
static void test_conditional_explanations(void) {
    fakeserver *s = fs_start(reply_json, "{\"result\":\"RESULT_CONDITIONAL\",\"explanation\":{\"kind\":\"permission\",\"conditional\":true,\"children\":[{\"kind\":\"union\",\"conditional\":true,\"children\":[{\"kind\":\"relationship\",\"conditional\":true,\"relationship\":\"document:readme#viewer@user:alice[on_net]\"},{\"kind\":\"relationship\",\"conditional\":false},{\"kind\":\"nil\"}]}]}}");
    tupl_client *z = client(s, NULL);
    bool allowed = true;
    tupl_explanation *e = NULL;
    tupl_error err;
    CHECK(tupl_explain(z, NULL, &ALICE_EDITS, &allowed, &e, &err) == TUPL_OK && !allowed && e, "%s", err.message);
    if (e && e->n_children == 1 && e->children[0].n_children == 3) {
        const tupl_explanation *u = &e->children[0];
        CHECK(e->conditional && u->conditional && u->children[0].conditional && !u->children[1].conditional &&
                  !u->children[2].conditional,
              "conditional: root %d, union %d, its children %d %d %d", e->conditional, u->conditional, u->children[0].conditional,
              u->children[1].conditional, u->children[2].conditional);
    } else {
        CHECK(false, "the tree's shape: %zu children", e ? e->n_children : 0);
    }
    tupl_explanation_free(e);
    tupl_client_free(z);
    fs_stop(s);

    const char *bad[] = {"{\"conditional\":\"yes\"}", "{\"children\":[{\"conditional\":1}]}"};
    for (size_t i = 0; i < 2; i++) {
        char reply[256];
        snprintf(reply, sizeof reply, "{\"result\":\"RESULT_CONDITIONAL\",\"explanation\":%s}", bad[i]);
        s = fs_start(reply_json, reply);
        z = client(s, NULL);
        e = (tupl_explanation *)1;
        tupl_code c = tupl_explain(z, NULL, &ALICE_EDITS, &allowed, &e, &err);
        CHECK(c == TUPL_INTERNAL && !e, "%s: %s", bad[i], tupl_code_name(c));
        tupl_client_free(z);
        fs_stop(s);
    }
}

/* A result bigger than an arena chunk spans several, the strings after a
 * full chunk among them, and every one reads back whole. */
static void test_big_explanations(void) {
    enum { N = 300 };
    size_t cap = 256 + N * 192;
    char *reply = malloc(cap);
    CHECK(reply, "no memory");
    if (!reply) return;
    size_t len = (size_t)snprintf(reply, cap, "{\"result\":\"RESULT_NO_PERMISSION\",\"explanation\":{\"kind\":\"union\",\"expr\":\"%0100d\",\"children\":[", 0);
    for (int i = 0; i < N; i++) {
        len += (size_t)snprintf(reply + len, cap - len, "%s{\"kind\":\"relationship\",\"relationship\":\"document:d%d#viewer@user:u%060d\"}",
                                i ? "," : "", i, i);
    }
    snprintf(reply + len, cap - len, "]}}");
    fakeserver *s = fs_start(reply_json, reply);
    tupl_client *z = client(s, NULL);
    bool allowed = true;
    tupl_explanation *e = NULL;
    tupl_error err;
    CHECK(tupl_explain(z, NULL, &ALICE_EDITS, &allowed, &e, &err) == TUPL_OK && !allowed && e, "%s", err.message);
    if (e) {
        CHECK(e->n_children == N && strlen(e->expr) == 100, "%zu children", e->n_children);
        for (size_t i = 0; i < e->n_children; i++) {
            char want[128];
            snprintf(want, sizeof want, "document:d%zu#viewer@user:u%060zu", i, i);
            if (strcmp(e->children[i].relationship, want) != 0 || strcmp(e->children[i].kind, "relationship") != 0) {
                CHECK(false, "child %zu: %s %s", i, e->children[i].kind, e->children[i].relationship);
                break;
            }
        }
    }
    tupl_explanation_free(e);
    tupl_client_free(z);
    fs_stop(s);
    free(reply);
}

/* An expansion is read into a tree of structs, every field, strictly. */
static void test_trees(void) {
    fakeserver *s = fs_start(reply_json, "{\"tree\":{\"kind\":\"union\",\"expr\":\"viewer + edit\",\"children\":[{\"kind\":\"relation\","
                                         "\"object\":{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"viewer\",\"subjects\":["
                                         "{\"type\":\"user\",\"id\":\"bob\"},{\"type\":\"team\",\"id\":\"eng\",\"relation\":\"member\"}]}]}}");
    tupl_client *z = client(s, NULL);
    tupl_tree *t = NULL;
    tupl_error err;
    CHECK(tupl_expand(z, NULL, "document", "readme", "view", &t, &err) == TUPL_OK && t, "%s", err.message);
    if (t) {
        CHECK(strcmp(t->kind, "union") == 0 && strcmp(t->expr, "viewer + edit") == 0 && t->n_subjects == 0 && t->n_children == 1,
              "%s %s", t->kind, t->expr);
        const tupl_tree *c = &t->children[0];
        CHECK(strcmp(c->kind, "relation") == 0 && strcmp(c->object.type, "document") == 0 && strcmp(c->object.id, "readme") == 0 &&
                  strcmp(c->relation, "viewer") == 0 && c->n_subjects == 2 && c->n_children == 0,
              "child: %s %s:%s#%s", c->kind, c->object.type, c->object.id, c->relation);
        if (c->n_subjects == 2) {
            CHECK(strcmp(c->subjects[0].type, "user") == 0 && strcmp(c->subjects[0].id, "bob") == 0 &&
                      strcmp(c->subjects[0].relation, "") == 0 && strcmp(c->subjects[1].relation, "member") == 0,
                  "subjects %s:%s, %s:%s#%s", c->subjects[0].type, c->subjects[0].id, c->subjects[1].type, c->subjects[1].id,
                  c->subjects[1].relation);
        }
    }
    tupl_tree_free(t);
    tupl_client_free(z);
    fs_stop(s);

    /* A reply without one is an empty tree. */
    s = fs_start(reply_json, "{}");
    z = client(s, NULL);
    t = NULL;
    CHECK(tupl_expand(z, NULL, "document", "readme", "view", &t, &err) == TUPL_OK && t && strcmp(t->kind, "") == 0 &&
              t->n_children == 0,
          "%s", err.message);
    tupl_tree_free(t);
    tupl_client_free(z);
    fs_stop(s);

    const char *bad[] = {
        "1", "{\"kind\":[]}", "{\"subjects\":{}}", "{\"subjects\":[\"user:bob\"]}", "{\"subjects\":[{\"id\":2}]}",
        "{\"children\":[null]}", "{\"children\":[{\"children\":[{\"expr\":false}]}]}", "{\"object\":[]}",
    };
    for (size_t i = 0; i < sizeof bad / sizeof bad[0]; i++) {
        char reply[256];
        snprintf(reply, sizeof reply, "{\"tree\":%s}", bad[i]);
        s = fs_start(reply_json, reply);
        z = client(s, NULL);
        t = (tupl_tree *)1;
        tupl_code c = tupl_expand(z, NULL, "document", "readme", "view", &t, &err);
        CHECK(c == TUPL_INTERNAL && !t, "%s: %s", bad[i], tupl_code_name(c));
        tupl_client_free(z);
        fs_stop(s);
    }
}

/* A reply of 16MB is taken; one byte more is refused. */
static void test_big_replies_are_refused(void) {
    size_t most = 16 * 1024 * 1024;
    for (size_t n = most; n <= most + 1; n++) {
        char *big = malloc(n + 1);
        memset(big, ' ', n);
        big[0] = '{';
        big[n - 1] = '}';
        big[n] = '\0';
        fakeserver *s = fs_start(reply_json, big);
        tupl_client *z = client(s, NULL);
        tupl_error err;
        bool allowed;
        tupl_code c = tupl_check(z, NULL, &ALICE_EDITS, &allowed, &err);
        CHECK(c == (n == most ? TUPL_OK : TUPL_INTERNAL), "a %zu-byte reply: %s %s", n, tupl_code_name(c), err.message);
        tupl_client_free(z);
        fs_stop(s);
        free(big);
    }
}

/* libcurl adds Expect: 100-continue to a body over 1MB, then waits up to 1s
 * for an answer the server may never send; the client turns it off. */
static void test_big_writes_send_no_expect(void) {
    fakeserver *s = fs_start(reply_json, "{\"writtenAt\":\"t\"}");
    tupl_client *z = client(s, NULL);
    size_t n = 1100 * 1024;
    char *id = malloc(n + 1);
    memset(id, 'a', n);
    id[n] = '\0';
    tupl_relationship big = {{"document", "readme"}, "editor", {"user", id, NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT};
    tupl_token tok;
    tupl_error err;
    int64_t start = tupl_now_ms();
    CHECK(tupl_grant(z, NULL, &big, 1, &tok, &err) == TUPL_OK, "%s", err.message);
    int64_t ms = elapsed_since(start);
    char *expect = fs_header(s, 0, "Expect");
    CHECK(!expect, "a %zu-byte write sent Expect: %s", n, expect);
    CHECK(ms < 900, "a %zu-byte write took %lldms", n, (long long)ms);
    free(expect);
    free(id);
    tupl_client_free(z);
    fs_stop(s);
}

typedef struct worker {
    tupl_client *z;
    int ok;
} worker;

static void *checks(void *arg) {
    worker *w = arg;
    for (int i = 0; i < 25; i++) {
        tupl_error err;
        bool allowed;
        w->ok += tupl_check(w->z, NULL, &ALICE_EDITS, &allowed, &err) == TUPL_OK && allowed;
    }
    return NULL;
}

/* Threads share a client: with 8, the pool's size, reads reuse
 * connections; with 16, handles come back to a full pool. */
static void test_threads_share_a_client(void) {
    for (int n = 8; n <= 16; n += 8) {
        fakeserver *s = fs_start(reply_json_keep, "{\"result\":\"RESULT_HAS_PERMISSION\"}");
        tupl_client *z = client(s, NULL);
        pthread_t t[16];
        worker w[16];
        for (int i = 0; i < n; i++) {
            w[i] = (worker){z, 0};
            pthread_create(&t[i], NULL, checks, &w[i]);
        }
        int ok = 0;
        for (int i = 0; i < n; i++) {
            pthread_join(t[i], NULL);
            ok += w[i].ok;
        }
        CHECK(ok == 25 * n, "%d of %d checks on %d threads passed", ok, 25 * n, n);
        CHECK(n > 8 || fs_connections(s) <= 16, "200 reads on 8 threads made %d connections", fs_connections(s));
        tupl_client_free(z);
        fs_stop(s);
    }
}

static void test_code_names(void) {
    CHECK(strcmp(tupl_code_name(TUPL_FAILED_PRECONDITION), "failed_precondition") == 0, "%s",
          tupl_code_name(TUPL_FAILED_PRECONDITION));
    CHECK(strcmp(tupl_code_name(TUPL_UNAUTHENTICATED), "unauthenticated") == 0, "%s", tupl_code_name(TUPL_UNAUTHENTICATED));
    CHECK(strcmp(tupl_code_name((tupl_code)99), "unknown") == 0, "%s", tupl_code_name((tupl_code)99));
}

static void test_decode(void) {
    cJSON *m;
    tupl_error err;
    CHECK(tupl__decode(200, "application/json; charset=utf-8", NULL, NULL, "{}", 2, &m, &err) == TUPL_OK, "%s", err.message);
    cJSON_Delete(m);
    CHECK(tupl__decode(200, "application/jsonx", NULL, NULL, "{}", 2, &m, &err) == TUPL_UNKNOWN, "%s", err.message);
    CHECK(tupl__decode(200, "application/json", NULL, NULL, "[1]", 3, &m, &err) == TUPL_INTERNAL, "%s", err.message);
    CHECK(tupl__decode(200, "application/json", NULL, NULL, "{\"a\":", 5, &m, &err) == TUPL_INTERNAL, "%s", err.message);
    CHECK(tupl__decode(409, "application/json", "r", NULL, "{\"code\":\"aborted\"}", 18, &m, &err) == TUPL_ABORTED &&
              strcmp(err.reason, "r") == 0 && !m,
          "%s", err.message);
}

int main(void) {
    struct {
        const char *name;
        void (*fn)(void);
    } tests[] = {
#define T(f) {#f, f}
        T(test_libcurl_needs_async_dns_and_thread_safety),
        T(test_bad_urls),
        T(test_url_forms),
        T(test_bad_keys),
        T(test_headers_and_body),
        T(test_the_timeout_header_is_what_is_left),
        T(test_consistency),
        T(test_deny_unless_explicit),
        T(test_nuls_in_replies_are_refused),
        T(test_check_all),
        T(test_legacy_decision),
        T(test_http_errors),
        T(test_shared_denials),
        T(test_request_id),
        T(test_never_sent_writes_are_retried),
        T(test_sent_writes_are_not_retried),
        T(test_writes_never_reuse_a_connection),
        T(test_reads_reuse_connections),
        T(test_the_timeout_bounds_the_call),
        T(test_retries_stop_at_the_deadline),
        T(test_a_dripping_reply_ends_at_the_timeout),
        T(test_a_slow_dial_ends_at_the_timeout),
        T(test_a_slow_lookup_ends_at_the_timeout),
        T(test_a_very_long_timeout_works),
        T(test_waits_never_pass_the_deadline),
        T(test_an_expired_deadline_sends_nothing),
        T(test_pages_end_after_an_error),
        T(test_lookups),
        T(test_a_repeated_cursor_ends_the_read),
        T(test_write_body),
        T(test_expirations_are_sent),
        T(test_bad_expirations_are_not_sent),
        T(test_expirations_are_read),
        T(test_bad_expirations_in_replies_are_internal),
        T(test_samples_carry_expirations),
        T(test_time_text),
        T(test_caveats_are_sent),
        T(test_bad_caveats_are_not_sent),
        T(test_contexts_are_sent),
        T(test_bad_contexts_are_not_sent),
        T(test_caveats_are_read),
        T(test_bad_caveats_in_replies_are_internal),
        T(test_samples_carry_caveats),
        T(test_decisions),
        T(test_nulls_are_invalid),
        T(test_schema_calls),
        T(test_schema_results_are_read_strictly),
        T(test_options),
        T(test_explanations),
        T(test_conditional_explanations),
        T(test_big_explanations),
        T(test_trees),
        T(test_big_replies_are_refused),
        T(test_big_writes_send_no_expect),
        T(test_threads_share_a_client),
        T(test_code_names),
        T(test_decode),
#undef T
    };
    int failed = 0;
    for (size_t i = 0; i < sizeof tests / sizeof tests[0]; i++) {
        current = tests[i].name;
        int before = failures;
        tests[i].fn();
        printf("%s %s\n", failures == before ? "ok  " : "FAIL", tests[i].name);
        failed += failures != before;
    }
    printf("%zu tests, %d failed\n", sizeof tests / sizeof tests[0], failed);
    return failed ? 1 : 0;
}
