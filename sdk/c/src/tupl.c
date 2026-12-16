#define _POSIX_C_SOURCE 200809L

#include <ctype.h>
#include <curl/curl.h>
#include <limits.h>
#include <pthread.h>
#include <stdarg.h>
#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <time.h>

#include "internal.h"

#define ATTEMPTS 3
#define MAX_BODY (16 * 1024 * 1024)
#define IDLE 8

/* libcurl can't share a connection cache between threads, so a client keeps
 * idle handles, each with its open connection, and a read takes one. A
 * write never does: it gets a new handle and so a new connection, because
 * libcurl sends a request again when a reused connection turns out dead. */
struct tupl_client {
    char *url;
    char *auth; /* "Authorization: Bearer <key>", or NULL */
    int64_t timeout_ms;
    int page_size;
    int64_t backoff_ms;
    pthread_mutex_t mu;
    CURL *idle[IDLE];
    size_t n_idle;
    tupl__hook hook;
    void *hook_arg;
    tupl__transport transport;
    void *transport_arg;
};

static const char *const names[] = {
    "ok", "canceled", "unknown", "invalid_argument", "deadline_exceeded", "not_found", "already_exists",
    "permission_denied", "resource_exhausted", "failed_precondition", "aborted", "out_of_range", "unimplemented",
    "internal", "unavailable", "data_loss", "unauthenticated",
};

const char *tupl_code_name(tupl_code code) {
    if ((size_t)code < sizeof names / sizeof names[0]) {
        return names[code];
    }
    return "unknown";
}

static tupl_code code_of(const char *name) {
    for (size_t i = 1; i < sizeof names / sizeof names[0]; i++) {
        if (strcmp(names[i], name) == 0) {
            return (tupl_code)i;
        }
    }
    return TUPL_UNKNOWN;
}

static void copy(char *dst, size_t n, const char *src) {
    snprintf(dst, n, "%s", src ? src : "");
}

static tupl_code fail(tupl_error *err, tupl_code code, const char *reason, const char *request_id, const char *fmt, ...) {
    if (err) {
        err->code = code;
        va_list ap;
        va_start(ap, fmt);
        vsnprintf(err->message, sizeof err->message, fmt, ap);
        va_end(ap);
        copy(err->reason, sizeof err->reason, reason);
        copy(err->request_id, sizeof err->request_id, request_id);
    }
    return code;
}

static tupl_code invalid(tupl_error *err, const char *msg) {
    return fail(err, TUPL_INVALID_ARGUMENT, "invalid", NULL, "%s", msg);
}

static tupl_code ok(tupl_error *err) {
    if (err) {
        memset(err, 0, sizeof *err);
    }
    return TUPL_OK;
}

int64_t tupl_now_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (int64_t)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

static pthread_once_t once = PTHREAD_ONCE_INIT;
static CURLcode global;

static void init(void) {
    global = curl_global_init(CURL_GLOBAL_DEFAULT);
}

void tupl_free(void *p) {
    free(p);
}

static bool has_control(const char *s) {
    for (; *s; s++) {
        if ((unsigned char)*s < 0x20 || *s == 0x7f) {
            return true;
        }
    }
    return false;
}

/* Without an asynchronous resolver, the timeout doesn't bound the name
 * lookup, so a call could run past its deadline; nor without
 * CURLOPT_QUICK_EXIT (7.87.0), which a timeout needs to leave a stalled
 * resolver behind instead of waiting for it. Without thread safety, clients
 * on two threads could break each other. */
bool tupl__usable(long features, unsigned version) {
    return (features & CURL_VERSION_ASYNCHDNS) && (features & CURL_VERSION_THREADSAFE) && version >= 0x075700;
}

/* Whether the URL has a user or a password: an @ between :// and the path. */
static bool has_credentials(const char *url) {
    const char *rest = strstr(url, "://");
    if (!rest) {
        return false;
    }
    rest += 3;
    return memchr(rest, '@', strcspn(rest, "/")) != NULL;
}

/* A key is visible ASCII (0x21-0x7E), all the server puts in one. */
static bool bad_key(const char *key) {
    for (; *key; key++) {
        if ((unsigned char)*key < 0x21 || (unsigned char)*key > 0x7e) {
            return true;
        }
    }
    return false;
}

/* http or https, then "://" and a host; curl's parser alone would take
 * "http:/x" as http://x/. */
static bool good_url(const char *url) {
    if (!url || has_control(url) || strpbrk(url, "?# ") || has_credentials(url)) {
        return false;
    }
    CURLU *u = curl_url();
    char *scheme = NULL, *host = NULL;
    bool good = u && curl_url_set(u, CURLUPART_URL, url, 0) == CURLUE_OK &&
                curl_url_get(u, CURLUPART_SCHEME, &scheme, 0) == CURLUE_OK &&
                (strcasecmp(scheme, "http") == 0 || strcasecmp(scheme, "https") == 0) &&
                strncasecmp(url, scheme, strlen(scheme)) == 0 && strncmp(url + strlen(scheme), "://", 3) == 0 &&
                curl_url_get(u, CURLUPART_HOST, &host, 0) == CURLUE_OK && host[0] != '\0';
    curl_free(scheme);
    curl_free(host);
    curl_url_cleanup(u);
    return good;
}

tupl_client *tupl_client_new(const char *url, const char *key, const tupl_options *opts, tupl_error *err) {
    pthread_once(&once, init);
    if (global != CURLE_OK) {
        fail(err, TUPL_INTERNAL, NULL, NULL, "libcurl didn't start: %s", curl_easy_strerror(global));
        return NULL;
    }
    curl_version_info_data *v = curl_version_info(CURLVERSION_NOW);
    if (!tupl__usable(v->features, v->version_num)) {
        fail(err, TUPL_FAILED_PRECONDITION, NULL, NULL,
             "libcurl %s lacks an asynchronous resolver, thread safety or CURLOPT_QUICK_EXIT (7.87.0), which the client needs",
             v->version);
        return NULL;
    }
    /* A bad URL or key is the caller's mistake: it fails here, never as a
     * retried unavailable. A path prefix is fine; a query or a fragment
     * would end up before the path, and a user or password would stand in
     * for the key. The message never shows the URL, which may hold a
     * password. */
    if (!good_url(url)) {
        invalid(err, "the URL must be http:// or https:// with a host, and no user, password, query or fragment");
        return NULL;
    }
    /* A control character would inject a header. The message never shows
     * the key. */
    if (key && bad_key(key)) {
        invalid(err, "the key must be visible ASCII, with no space or control character; a key read from a file may end in a newline");
        return NULL;
    }
    tupl_client *z = calloc(1, sizeof *z);
    if (!z) {
        fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
        return NULL;
    }
    if (pthread_mutex_init(&z->mu, NULL) != 0) {
        free(z);
        fail(err, TUPL_INTERNAL, NULL, NULL, "couldn't make a mutex");
        return NULL;
    }
    z->url = strdup(url);
    if (z->url) {
        size_t n = strlen(z->url);
        while (n > 0 && z->url[n - 1] == '/') {
            z->url[--n] = '\0';
        }
    }
    if (key && *key) {
        size_t n = strlen("Authorization: Bearer ") + strlen(key) + 1;
        z->auth = malloc(n);
        if (z->auth) {
            snprintf(z->auth, n, "Authorization: Bearer %s", key);
        }
    }
    if (!z->url || (key && *key && !z->auth)) {
        tupl_client_free(z);
        fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
        return NULL;
    }
    /* Zero is the default; a negative value is a mistake, not a default. */
    if (opts && (opts->timeout_ms < 0 || opts->page_size < 0 || opts->retry_backoff_ms < 0)) {
        tupl_client_free(z);
        invalid(err, "timeout_ms, page_size and retry_backoff_ms must not be negative");
        return NULL;
    }
    z->timeout_ms = opts && opts->timeout_ms > 0 ? opts->timeout_ms : 10000;
    z->page_size = opts && opts->page_size > 0 ? opts->page_size : 0;
    z->backoff_ms = opts && opts->retry_backoff_ms > 0 ? opts->retry_backoff_ms : 100;
    ok(err);
    return z;
}

void tupl_client_free(tupl_client *z) {
    if (!z) {
        return;
    }
    for (size_t i = 0; i < z->n_idle; i++) {
        curl_easy_cleanup(z->idle[i]);
    }
    pthread_mutex_destroy(&z->mu);
    if (z->auth) {
        /* Don't leave the key in freed memory. */
        volatile char *p = z->auth;
        while (*p) {
            *p++ = 0;
        }
    }
    free(z->auth);
    free(z->url);
    free(z);
}

void tupl__set_hook(tupl_client *z, tupl__hook hook, void *arg) {
    z->hook = hook;
    z->hook_arg = arg;
}

void tupl__set_transport(tupl_client *z, tupl__transport t, void *arg) {
    z->transport = t;
    z->transport_arg = arg;
}

/* Connect's code for an HTTP status without a Connect error. */
static tupl_code status_code(long status) {
    switch (status) {
    case 400:
        return TUPL_INTERNAL;
    case 401:
        return TUPL_UNAUTHENTICATED;
    case 403:
        return TUPL_PERMISSION_DENIED;
    case 404:
        return TUPL_UNIMPLEMENTED;
    case 429:
    case 502:
    case 503:
    case 504:
        return TUPL_UNAVAILABLE;
    default:
        return TUPL_UNKNOWN;
    }
}

static const char *text(const cJSON *o, const char *k) {
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(o, k);
    return cJSON_IsString(v) && v->valuestring ? v->valuestring : "";
}

/* cJSON's parser writes a global, its last error, on every parse, so two
 * threads parsing at once race (undefined behaviour in C11): one parse at a
 * time, across the process. The vendored source stays as upstream has it. */
static pthread_mutex_t parse_mu = PTHREAD_MUTEX_INITIALIZER;

static cJSON *parse(const char *body, size_t len) {
    pthread_mutex_lock(&parse_mu);
    cJSON *m = cJSON_ParseWithLength(body, len);
    pthread_mutex_unlock(&parse_mu);
    return m;
}

/* Whether a reply holds a NUL, as a byte or as the escape \u0000. cJSON
 * puts either into a string, and every C string stops there: "doc\u0000x"
 * would read as the resource "doc", and "RESULT_HAS_PERMISSION\u0000x" as
 * allowed. The escapes are walked in order, so "\\u0000", an escaped
 * backslash and then the text u0000, isn't one. */
static bool holds_nul(const char *body, size_t len) {
    if (memchr(body, '\0', len)) {
        return true;
    }
    for (size_t i = 0; i + 1 < len; i++) {
        if (body[i] != '\\') {
            continue;
        }
        if (body[i + 1] == 'u' && i + 5 < len && memcmp(body + i + 2, "0000", 4) == 0) {
            return true;
        }
        i++; /* past the escaped character */
    }
    return false;
}

tupl_code tupl__decode(long status, const char *content_type, const char *reason, const char *request_id,
                       const char *body, size_t len, cJSON **out, tupl_error *err) {
    *out = NULL;
    bool is_json = content_type && strncasecmp(content_type, "application/json", 16) == 0 &&
                   (content_type[16] == '\0' || content_type[16] == ';' || content_type[16] == ' ');
    /* A reply holding a NUL isn't read at all: a success is internal, and an
     * error is read as if it weren't a Connect error. */
    bool nul = is_json && holds_nul(body, len);
    if (nul && status >= 200 && status < 300) {
        return fail(err, TUPL_INTERNAL, NULL, request_id, "the server's reply holds a NUL character");
    }
    cJSON *m = is_json && !nul ? parse(body, len) : NULL;
    if (status < 200 || status >= 300) {
        /* A Connect error is a JSON object in a reply labelled JSON. Anything
         * else, such as a proxy's page, gets Connect's code for the status,
         * and its headers count for nothing. */
        if (!cJSON_IsObject(m)) {
            cJSON_Delete(m);
            return fail(err, status_code(status), NULL, request_id, "HTTP %ld", status);
        }
        tupl_code code = code_of(text(m, "code"));
        const cJSON *msg = cJSON_GetObjectItemCaseSensitive(m, "message");
        if (cJSON_IsString(msg) && msg->valuestring) {
            fail(err, code, reason, request_id, "%s", msg->valuestring);
        } else {
            fail(err, code, reason, request_id, "HTTP %ld", status);
        }
        cJSON_Delete(m);
        return code;
    }
    if (!is_json) {
        return fail(err, TUPL_UNKNOWN, NULL, request_id, "the server sent HTTP %ld with Content-Type %s", status,
                    content_type ? content_type : "none");
    }
    if (!cJSON_IsObject(m)) {
        cJSON_Delete(m);
        return fail(err, TUPL_INTERNAL, NULL, request_id, "the server's reply isn't a JSON object");
    }
    *out = m;
    return ok(err);
}

/* A reply as it comes in. */
typedef struct reply {
    char *body;
    size_t len;
    bool too_big;
    bool no_memory;
    char content_type[128];
    char reason[64];
    char request_id[64];
} reply;

static size_t on_body(char *data, size_t size, size_t n, void *arg) {
    reply *r = arg;
    size_t add = size * n;
    if (r->len + add > MAX_BODY) {
        r->too_big = true;
        return 0;
    }
    char *b = realloc(r->body, r->len + add + 1);
    if (!b) {
        r->no_memory = true;
        return 0;
    }
    memcpy(b + r->len, data, add);
    r->body = b;
    r->len += add;
    r->body[r->len] = '\0';
    return add;
}

static void header_value(const char *line, size_t len, const char *name, char *dst, size_t n) {
    size_t k = strlen(name);
    if (len <= k || strncasecmp(line, name, k) != 0 || line[k] != ':') {
        return;
    }
    const char *v = line + k + 1;
    const char *end = line + len;
    while (v < end && (*v == ' ' || *v == '\t')) {
        v++;
    }
    while (end > v && (end[-1] == '\r' || end[-1] == '\n' || end[-1] == ' ')) {
        end--;
    }
    snprintf(dst, n, "%.*s", (int)(end - v), v);
}

static size_t on_header(char *data, size_t size, size_t n, void *arg) {
    reply *r = arg;
    size_t len = size * n;
    header_value(data, len, "content-type", r->content_type, sizeof r->content_type);
    header_value(data, len, "tupl-error-reason", r->reason, sizeof r->reason);
    header_value(data, len, "tupl-request-id", r->request_id, sizeof r->request_id);
    return len;
}

typedef enum kind { READ, WRITE } kind;

/* Whether a failed request may be sent again. A read always may. A write
 * only when nothing was written: the server aborted it because the schema
 * changed, or no connection was made. An unavailable after a write was sent
 * is an unknown outcome: a retry could undo a revoke made in between. */
static bool retryable(kind k, const tupl_error *err, bool sent) {
    if (err->code == TUPL_ABORTED) {
        return k == READ || strcmp(err->reason, "schema_changed") == 0;
    }
    return err->code == TUPL_UNAVAILABLE && (k == READ || !sent);
}

/* One exchange, bounded by left ms: libcurl's timeout covers the whole
 * transfer, the name lookup included. *sent says whether the request may
 * have reached the server. */
/* A write gets a new handle, whose connection is new too. A read gets an
 * idle one, with its connection, if there is one. */
static CURL *take(tupl_client *z, kind k) {
    if (k == WRITE) {
        return curl_easy_init();
    }
    CURL *h = NULL;
    pthread_mutex_lock(&z->mu);
    if (z->n_idle > 0) {
        h = z->idle[--z->n_idle];
    }
    pthread_mutex_unlock(&z->mu);
    if (h) {
        curl_easy_reset(h);
        return h;
    }
    return curl_easy_init();
}

/* Keeps a read's handle, and its connection, for the next read. A write's
 * handle is closed, so its connection is never reused. */
static void give_back(tupl_client *z, kind k, CURL *h) {
    if (k == READ) {
        pthread_mutex_lock(&z->mu);
        if (z->n_idle < IDLE) {
            z->idle[z->n_idle++] = h;
            h = NULL;
        }
        pthread_mutex_unlock(&z->mu);
    }
    curl_easy_cleanup(h);
}

static tupl_code exchange_fake(tupl_client *z, const char *path, const char *body, cJSON **out, tupl_error *err) {
    tupl__reply r = {0};
    if (!z->transport(z->transport_arg, path, body, &r)) {
        return fail(err, TUPL_UNAVAILABLE, NULL, NULL, "the transport failed");
    }
    return tupl__decode(r.status, r.content_type, r.reason, NULL, r.body ? r.body : "", r.len, out, err);
}

static tupl_code exchange(tupl_client *z, kind k, const char *path, const char *body, int64_t left, cJSON **out, bool *sent,
                          tupl_error *err) {
    *sent = true;
    if (z->transport) {
        return exchange_fake(z, path, body, out, err);
    }
    size_t n = strlen(z->url) + strlen(path) + sizeof "/tupl.v1.";
    char *url = malloc(n);
    CURL *h = url ? take(z, k) : NULL;
    if (!h) {
        free(url);
        return fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
    }
    snprintf(url, n, "%s/tupl.v1.%s", z->url, path);
    char timeout[64];
    snprintf(timeout, sizeof timeout, "Connect-Timeout-Ms: %lld", (long long)left);
    struct curl_slist *headers = NULL, *tmp;
    /* Connect allows 10 digits; past that, as connect-go does, the header
     * is left off. */
    const char *list[] = {"Content-Type: application/json", "Connect-Protocol-Version: 1", "User-Agent: tupl-c/" TUPL_VERSION,
                          "Expect:", left <= 9999999999LL ? timeout : NULL, z->auth};
    for (size_t i = 0; i < sizeof list / sizeof list[0]; i++) {
        if (list[i] && (tmp = curl_slist_append(headers, list[i]))) {
            headers = tmp;
        }
    }
    reply r = {0};
    char errbuf[CURL_ERROR_SIZE] = "";
    curl_easy_setopt(h, CURLOPT_URL, url);
    curl_easy_setopt(h, CURLOPT_POSTFIELDS, body);
    curl_easy_setopt(h, CURLOPT_POSTFIELDSIZE_LARGE, (curl_off_t)strlen(body));
    curl_easy_setopt(h, CURLOPT_HTTPHEADER, headers);
    curl_easy_setopt(h, CURLOPT_WRITEFUNCTION, on_body);
    curl_easy_setopt(h, CURLOPT_WRITEDATA, &r);
    curl_easy_setopt(h, CURLOPT_HEADERFUNCTION, on_header);
    curl_easy_setopt(h, CURLOPT_HEADERDATA, &r);
    curl_easy_setopt(h, CURLOPT_ERRORBUFFER, errbuf);
    curl_easy_setopt(h, CURLOPT_NOSIGNAL, 1L);
    curl_easy_setopt(h, CURLOPT_TIMEOUT_MS, (long)(left > LONG_MAX ? LONG_MAX : left));
    curl_easy_setopt(h, CURLOPT_HTTP_VERSION, (long)CURL_HTTP_VERSION_1_1);
    curl_easy_setopt(h, CURLOPT_PROTOCOLS_STR, "http,https");
    curl_easy_setopt(h, CURLOPT_FOLLOWLOCATION, 0L);
    /* Else a timeout during the name lookup waits for the resolver thread,
     * which can take the OS's lookup timeout, seconds past the deadline.
     * The thread is left to finish and free itself. */
    curl_easy_setopt(h, CURLOPT_QUICK_EXIT, 1L);
    if (z->hook) {
        z->hook(h, z->hook_arg);
    }
    CURLcode res = curl_easy_perform(h);
    tupl_code code;
    if (res == CURLE_OK) {
        long status = 0;
        curl_easy_getinfo(h, CURLINFO_RESPONSE_CODE, &status);
        code = tupl__decode(status, r.content_type[0] ? r.content_type : NULL, r.reason, r.request_id, r.body ? r.body : "",
                            r.len, out, err);
    } else if (res == CURLE_OPERATION_TIMEDOUT) {
        code = fail(err, TUPL_DEADLINE_EXCEEDED, NULL, NULL, "the call's deadline passed");
    } else if (r.too_big) {
        code = fail(err, TUPL_INTERNAL, NULL, NULL, "the reply is over %d bytes", MAX_BODY);
    } else if (r.no_memory) {
        code = fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
    } else {
        /* Only a name that didn't resolve or a connection never made means
         * nothing was sent. */
        *sent = !(res == CURLE_COULDNT_RESOLVE_HOST || res == CURLE_COULDNT_CONNECT);
        code = fail(err, TUPL_UNAVAILABLE, NULL, NULL, "%s%s%s", curl_easy_strerror(res), errbuf[0] ? ": " : "", errbuf);
    }
    /* An idle handle mustn't point at what this call frees. */
    curl_easy_setopt(h, CURLOPT_HTTPHEADER, NULL);
    curl_easy_setopt(h, CURLOPT_ERRORBUFFER, NULL);
    curl_slist_free_all(headers);
    give_back(z, k, h);
    free(r.body);
    free(url);
    return code;
}

static int64_t deadline_of(const tupl_client *z, const tupl_call *call) {
    int64_t now = tupl_now_ms();
    int64_t d = now > INT64_MAX - z->timeout_ms ? INT64_MAX : now + z->timeout_ms;
    if (call && call->deadline_ms > 0 && call->deadline_ms < d) {
        d = call->deadline_ms;
    }
    return d;
}

static void sleep_ms(int64_t ms) {
    struct timespec ts = {(time_t)(ms / 1000), (long)(ms % 1000) * 1000000L};
    nanosleep(&ts, NULL);
}

static uint64_t jitter(void) {
    static _Thread_local uint64_t s;
    if (!s) {
        s = (uint64_t)tupl_now_ms() ^ (uint64_t)(uintptr_t)&s;
    }
    s ^= s << 13;
    s ^= s >> 7;
    s ^= s << 17;
    return s;
}

/* Sends body to path, under the call's deadline, retrying as retryable says.
 * On success *out is the reply's message. */
static tupl_code call_json(tupl_client *z, const tupl_call *call, kind k, const char *path, cJSON *body, cJSON **out,
                           tupl_error *err) {
    tupl_error local;
    if (!err) {
        err = &local;
    }
    *out = NULL;
    char *text = cJSON_PrintUnformatted(body);
    if (!text) {
        return fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
    }
    int64_t deadline = deadline_of(z, call);
    tupl_code code = TUPL_INTERNAL;
    for (int attempt = 1;; attempt++) {
        int64_t left = deadline - tupl_now_ms();
        if (left <= 0) {
            code = fail(err, TUPL_DEADLINE_EXCEEDED, NULL, NULL, "the call's deadline passed");
            break;
        }
        bool sent;
        code = exchange(z, k, path, text, left, out, &sent, err);
        if (code == TUPL_OK || attempt == ATTEMPTS || !retryable(k, err, sent)) {
            break;
        }
        /* Full jitter: a random wait up to base * 2^(attempt-1), capped at 2s. */
        int64_t cap = z->backoff_ms;
        for (int i = 1; i < attempt && cap < 2000; i++) {
            cap *= 2;
        }
        cap = cap > 2000 ? 2000 : cap;
        int64_t wait = (int64_t)(jitter() % (uint64_t)(cap + 1));
        if (tupl_now_ms() + wait >= deadline) {
            break;
        }
        sleep_ms(wait);
    }
    cJSON_free(text);
    return code;
}

/* Expirations: microseconds since the epoch here, RFC 3339 on the wire. The
 * last one RFC 3339 can write is the end of the year 9999. */
#define MAX_EXPIRES_US INT64_C(253402300799999999)

/* Days from 1970-01-01 to a date, and back, in the proleptic Gregorian
 * calendar (Howard Hinnant's algorithms). Only years 0 to 9999 reach them. */
static int64_t days_from_civil(int64_t y, int64_t m, int64_t d) {
    y -= m <= 2;
    int64_t era = (y >= 0 ? y : y - 399) / 400;
    int64_t yoe = y - era * 400;
    int64_t doy = (153 * (m > 2 ? m - 3 : m + 9) + 2) / 5 + d - 1;
    int64_t doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    return era * 146097 + doe - 719468;
}

static void civil_from_days(int64_t z, int64_t *y, int64_t *m, int64_t *d) {
    z += 719468;
    int64_t era = (z >= 0 ? z : z - 146096) / 146097;
    int64_t doe = z - era * 146097;
    int64_t yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
    int64_t doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    int64_t mp = (5 * doy + 2) / 153;
    *d = doy - (153 * mp + 2) / 5 + 1;
    *m = mp < 10 ? mp + 3 : mp - 9;
    *y = yoe + era * 400 + (*m <= 2);
}

/* n decimal digits at s. It stops at the first that isn't one, so it never
 * reads past the string's end. */
static bool digits(const char *s, int n, int64_t *v) {
    *v = 0;
    for (int i = 0; i < n; i++) {
        if (s[i] < '0' || s[i] > '9') {
            return false;
        }
        *v = *v * 10 + (s[i] - '0');
    }
    return true;
}

bool tupl__parse_time(const char *s, int64_t *us) {
    int64_t y, mo, d, h, mi, sec, frac = 0, offset = 0;
    if (!digits(s, 4, &y) || s[4] != '-' || !digits(s + 5, 2, &mo) || s[7] != '-' || !digits(s + 8, 2, &d) || s[10] != 'T' ||
        !digits(s + 11, 2, &h) || s[13] != ':' || !digits(s + 14, 2, &mi) || s[16] != ':' || !digits(s + 17, 2, &sec)) {
        return false;
    }
    static const int64_t month_days[] = {31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31};
    bool leap = (y % 4 == 0 && y % 100 != 0) || y % 400 == 0;
    if (mo < 1 || mo > 12 || d < 1 || d > month_days[mo - 1] || (mo == 2 && d == 29 && !leap) || h > 23 || mi > 59 || sec > 59) {
        return false;
    }
    const char *p = s + 19;
    if (*p == '.') {
        int n = 0;
        for (p++; *p >= '0' && *p <= '9'; p++, n++) {
            /* A digit past the microsecond can only be 0: the time is kept
             * exactly or refused, never cut. */
            if (n == 9 || (n >= 6 && *p != '0')) {
                return false;
            }
            if (n < 6) {
                frac = frac * 10 + (*p - '0');
            }
        }
        if (n == 0) {
            return false;
        }
        for (; n < 6; n++) {
            frac *= 10;
        }
    }
    if (*p == '+' || *p == '-') {
        int64_t oh, om;
        if (!digits(p + 1, 2, &oh) || p[3] != ':' || !digits(p + 4, 2, &om) || oh > 23 || om > 59) {
            return false;
        }
        offset = (oh * 60 + om) * 60 * (*p == '-' ? -1 : 1);
        p += 6;
    } else if (*p++ != 'Z') {
        return false;
    }
    if (*p) {
        return false;
    }
    int64_t v = (days_from_civil(y, mo, d) * 86400 + h * 3600 + mi * 60 + sec - offset) * 1000000 + frac;
    if (v <= 0 || v > MAX_EXPIRES_US) {
        return false;
    }
    *us = v;
    return true;
}

void tupl__format_time(int64_t us, char buf[32]) {
    int64_t secs = us / 1000000, frac = us % 1000000, y, m, d;
    civil_from_days(secs / 86400, &y, &m, &d);
    int64_t t = secs % 86400;
    int n = snprintf(buf, 32, "%04lld-%02lld-%02lldT%02lld:%02lld:%02lld", (long long)y, (long long)m, (long long)d,
                     (long long)(t / 3600), (long long)(t / 60 % 60), (long long)(t % 60));
    if (frac) {
        int width = 6;
        for (; frac % 10 == 0; frac /= 10) {
            width--;
        }
        n += snprintf(buf + n, (size_t)(32 - n), ".%0*lld", width, (long long)frac);
    }
    snprintf(buf + n, (size_t)(32 - n), "Z");
}

/* A relationship's expiresAt in a reply: 0 when it has none. False when it
 * has one tupl__parse_time refuses, or one that isn't a string. */
static bool expires_of(const cJSON *rel, int64_t *us) {
    *us = 0;
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(rel, "expiresAt");
    return !v || (cJSON_IsString(v) && v->valuestring && tupl__parse_time(v->valuestring, us));
}

/* Caveats. A context is a JSON object: sent as one, and read back as its
 * text in the form Go's json.Marshal writes a map: compact, its keys sorted
 * at every level. */

typedef struct member {
    cJSON *item;
    size_t at; /* its place before the sort, so equal keys keep their order */
} member;

static int by_key(const void *a, const void *b) {
    const member *x = a, *y = b;
    int c = strcmp(x->item->string, y->item->string);
    return c ? c : (x->at > y->at) - (x->at < y->at);
}

/* Sorts the members of every object in v by key, bytewise. Recursion is
 * bounded by cJSON's nesting limit. False when out of memory. */
static bool sort_keys(cJSON *v) {
    size_t n = 0;
    for (cJSON *c = v->child; c; c = c->next, n++) {
        if (!sort_keys(c)) {
            return false;
        }
    }
    if (!cJSON_IsObject(v) || n < 2) {
        return true;
    }
    member *ms = malloc(n * sizeof *ms);
    if (!ms) {
        return false;
    }
    size_t i = 0;
    for (cJSON *c = v->child; c; c = c->next, i++) {
        ms[i] = (member){c, i};
    }
    qsort(ms, n, sizeof *ms, by_key);
    /* cJSON's list: the first's prev is the last, and the last's next NULL. */
    for (i = 0; i < n; i++) {
        ms[i].item->prev = ms[i ? i - 1 : n - 1].item;
        ms[i].item->next = i + 1 < n ? ms[i + 1].item : NULL;
    }
    v->child = ms[0].item;
    free(ms);
    return true;
}

/* A context's canonical text, the caller's to cJSON_free; NULL when out of
 * memory. */
static char *context_text(const cJSON *context) {
    cJSON *d = cJSON_Duplicate(context, true);
    char *out = d && sort_keys(d) ? cJSON_PrintUnformatted(d) : NULL;
    cJSON_Delete(d);
    return out;
}

/* A relationship's caveat in a reply: name "" and context NULL when it has
 * none, and context NULL for an empty one. False when it isn't an object
 * with a name that is a string and not empty, and a context, if any, that
 * is an object. */
static bool caveat_of(const cJSON *rel, const char **name, const cJSON **context) {
    *name = "";
    *context = NULL;
    const cJSON *c = cJSON_GetObjectItemCaseSensitive(rel, "caveat");
    if (!c) {
        return true;
    }
    if (!cJSON_IsObject(c)) {
        return false;
    }
    const cJSON *n = cJSON_GetObjectItemCaseSensitive(c, "name");
    const cJSON *x = cJSON_GetObjectItemCaseSensitive(c, "context");
    if (!cJSON_IsString(n) || !n->valuestring || !*n->valuestring || (x && !cJSON_IsObject(x))) {
        return false;
    }
    *name = n->valuestring;
    *context = x && x->child ? x : NULL;
    return true;
}

/* Building requests. A NULL a required string gets is invalid_argument. */

static bool add_str(cJSON *o, const char *k, const char *v) {
    return v && cJSON_AddStringToObject(o, k, v);
}

static bool add_object(cJSON *parent, const char *k, tupl_object o) {
    cJSON *v = cJSON_AddObjectToObject(parent, k);
    return v && add_str(v, "type", o.type) && add_str(v, "id", o.id);
}

static bool add_subject(cJSON *parent, const char *k, tupl_subject s) {
    cJSON *v = cJSON_AddObjectToObject(parent, k);
    return v && add_str(v, "type", s.type) && add_str(v, "id", s.id) && (!s.relation || !*s.relation || add_str(v, "relation", s.relation));
}

/* expiresAt, when the relationship has one. */
static bool add_expiration(cJSON *rel, int64_t us, tupl_error *err) {
    if (us == TUPL_NO_EXPIRATION) {
        return true;
    }
    if (us < 0 || us > MAX_EXPIRES_US) {
        invalid(err, "an expiration must be after 1970 and before the year 10000, in microseconds since the epoch");
        return false;
    }
    char at[32];
    tupl__format_time(us, at);
    return cJSON_AddStringToObject(rel, "expiresAt", at) != NULL;
}

/* A context, the text of a JSON object, as o's "context": nothing for NULL
 * or "". Anything but one object, whitespace aside, is invalid_argument. */
static bool add_context(cJSON *o, const char *json, tupl_error *err) {
    if (!json || !*json) {
        return true;
    }
    pthread_mutex_lock(&parse_mu);
    cJSON *v = cJSON_ParseWithOpts(json, NULL, true);
    pthread_mutex_unlock(&parse_mu);
    if (!cJSON_IsObject(v)) {
        cJSON_Delete(v);
        invalid(err, "a context must be the text of a JSON object");
        return false;
    }
    if (!cJSON_AddItemToObject(o, "context", v)) {
        cJSON_Delete(v);
        return false;
    }
    return true;
}

/* caveat, when the relationship has one. */
static bool add_caveat(cJSON *rel, tupl_caveat c, tupl_error *err) {
    if (!c.name || !*c.name) {
        if (c.context && *c.context) {
            invalid(err, "a caveat's context needs the caveat's name");
            return false;
        }
        return true;
    }
    cJSON *v = cJSON_AddObjectToObject(rel, "caveat");
    return v && add_str(v, "name", c.name) && add_context(v, c.context, err);
}

static bool add_relationship(cJSON *arr, const tupl_relationship *r, const char *op, tupl_error *err) {
    cJSON *u = cJSON_CreateObject();
    if (!u || !cJSON_AddItemToArray(arr, u)) {
        cJSON_Delete(u);
        return false;
    }
    cJSON *rel = op ? cJSON_AddObjectToObject(u, "relationship") : u;
    return (!op || add_str(u, "op", op)) && rel && add_object(rel, "resource", r->resource) && add_str(rel, "relation", r->relation) &&
           add_subject(rel, "subject", r->subject) && add_expiration(rel, r->expires_us, err) && add_caveat(rel, r->caveat, err);
}

static bool add_filter(cJSON *parent, const char *k, const tupl_filter *f) {
    cJSON *v = cJSON_AddObjectToObject(parent, k);
    if (!v || !f) {
        return false;
    }
    if ((f->resource_type && *f->resource_type && !add_str(v, "resourceType", f->resource_type)) ||
        (f->resource_id && *f->resource_id && !add_str(v, "resourceId", f->resource_id)) ||
        (f->relation && *f->relation && !add_str(v, "relation", f->relation))) {
        return false;
    }
    if (f->subject) {
        cJSON *s = cJSON_AddObjectToObject(v, "subject");
        if (!s || !add_str(s, "type", f->subject->type)) {
            return false;
        }
        if (f->subject->id && *f->subject->id && !add_str(s, "id", f->subject->id)) {
            return false;
        }
        /* An empty relation is meaningful: plain subjects only. */
        if (f->subject->relation && !add_str(s, "relation", f->subject->relation)) {
            return false;
        }
        if (f->subject->non_wildcard && !cJSON_AddTrueToObject(s, "nonWildcard")) {
            return false;
        }
    }
    return true;
}

static bool add_consistency(cJSON *o, const tupl_call *call, tupl_error *err) {
    cJSON *c = cJSON_AddObjectToObject(o, "consistency");
    if (!c) {
        return false;
    }
    switch (call ? call->consistency : TUPL_LATEST) {
    case TUPL_LATEST:
        return cJSON_AddTrueToObject(c, "minimizeLatency");
    case TUPL_FULL:
        return cJSON_AddTrueToObject(c, "fullyConsistent");
    case TUPL_AT_LEAST:
        if (!call->token || !*call->token) {
            invalid(err, "an at-least consistency needs a token");
            return false;
        }
        return add_str(c, "atLeastAsFresh", call->token);
    case TUPL_EXACT:
        if (!call->token || !*call->token) {
            invalid(err, "an exact consistency needs a token");
            return false;
        }
        return add_str(c, "atExactSnapshot", call->token);
    }
    invalid(err, "an unknown consistency");
    return false;
}

/* A check's other decision: true and false are both decisions, so the field
 * is there only when it was set. */
static bool add_legacy(cJSON *o, tupl_legacy legacy, tupl_error *err) {
    switch (legacy) {
    case TUPL_LEGACY_NONE:
        return true;
    case TUPL_LEGACY_ALLOWED:
    case TUPL_LEGACY_DENIED:
        return cJSON_AddBoolToObject(o, "legacyAllowed", legacy == TUPL_LEGACY_ALLOWED) != NULL;
    }
    invalid(err, "an unknown legacy decision");
    return false;
}

static bool add_check(cJSON *o, const tupl_check_request *r, tupl_error *err) {
    return r && add_object(o, "resource", r->resource) && add_str(o, "permission", r->permission) &&
           add_subject(o, "subject", r->subject) && add_legacy(o, r->legacy, err) && add_context(o, r->context, err);
}

/* A request that couldn't be built: a NULL where a value belongs, unless
 * err already says why. */
static tupl_code bad_request(tupl_error *err) {
    if (err && err->code == TUPL_INVALID_ARGUMENT) {
        return err->code;
    }
    return invalid(err, "the request has a NULL where a string or a value belongs");
}

static bool allowed_of(const cJSON *m) {
    return strcmp(text(m, "result"), "RESULT_HAS_PERMISSION") == 0;
}

/* Typed results. Each lives in one arena, so freeing it frees every node
 * and string at once, and no path can leak part of a tree. */

typedef struct chunk {
    struct chunk *next;
    size_t used, size;
    max_align_t data[];
} chunk;

typedef struct arena {
    chunk *head;
    bool no_memory;
} arena;

/* n zeroed bytes, aligned for anything. */
static void *arena_alloc(arena *a, size_t n) {
    n = (n + sizeof(max_align_t) - 1) / sizeof(max_align_t) * sizeof(max_align_t);
    if (!a->head || a->head->size - a->head->used < n) {
        size_t size = n > 4096 ? n : 4096;
        chunk *c = malloc(sizeof *c + size);
        if (!c) {
            a->no_memory = true;
            return NULL;
        }
        c->next = a->head;
        c->used = 0;
        c->size = size;
        a->head = c;
    }
    void *p = (char *)a->head->data + a->head->used;
    a->head->used += n;
    memset(p, 0, n);
    return p;
}

static void arena_free(arena *a) {
    while (a->head) {
        chunk *next = a->head->next;
        free(a->head);
        a->head = next;
    }
}

/* Reads a reply's message into an arena, strictly: a field of the wrong
 * type marks the reply bad. Recursion is bounded by cJSON's nesting limit
 * (CJSON_NESTING_LIMIT, 1000): a tree level is two of its levels. */
typedef struct reader {
    arena *a;
    bool bad;
} reader;

static bool failed(const reader *r) {
    return r->bad || r->a->no_memory;
}

static const char *rd_copy(reader *r, const char *s) {
    size_t n = strlen(s) + 1;
    char *p = arena_alloc(r->a, n);
    if (!p) {
        return "";
    }
    memcpy(p, s, n);
    return p;
}

static const char *rd_str(reader *r, const cJSON *o, const char *k) {
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(o, k);
    if (!v) {
        return "";
    }
    if (!cJSON_IsString(v) || !v->valuestring) {
        r->bad = true;
        return "";
    }
    return rd_copy(r, v->valuestring);
}

static bool rd_bool(reader *r, const cJSON *o, const char *k) {
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(o, k);
    if (v && !cJSON_IsBool(v)) {
        r->bad = true;
    }
    return cJSON_IsTrue(v);
}

/* An int32, omitted when 0. Anything but a whole number in 0..INT32_MAX is
 * a broken reply: casting it would be undefined, and a sum of such counts
 * can't overflow. */
static int32_t rd_count(reader *r, const cJSON *o, const char *k) {
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(o, k);
    if (!v) {
        return 0;
    }
    double d = cJSON_IsNumber(v) ? v->valuedouble : -1;
    if (!(d >= 0 && d <= INT32_MAX && (double)(int32_t)d == d)) {
        r->bad = true;
        return 0;
    }
    return (int32_t)d;
}

/* An array and its size, or none if it's missing. */
static const cJSON *rd_array(reader *r, const cJSON *o, const char *k, size_t *n) {
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(o, k);
    *n = 0;
    if (v && !cJSON_IsArray(v)) {
        r->bad = true;
        return NULL;
    }
    *n = v ? (size_t)cJSON_GetArraySize(v) : 0;
    return v;
}

/* A nested message, or NULL if it's missing. */
static const cJSON *rd_message(reader *r, const cJSON *o, const char *k) {
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(o, k);
    if (v && !cJSON_IsObject(v)) {
        r->bad = true;
        return NULL;
    }
    return v;
}

static tupl_object rd_object(reader *r, const cJSON *o, const char *k) {
    const cJSON *v = rd_message(r, o, k);
    tupl_object out;
    out.type = rd_str(r, v, "type");
    out.id = rd_str(r, v, "id");
    return out;
}

static tupl_subject rd_subject(reader *r, const cJSON *v) {
    tupl_subject out;
    out.type = rd_str(r, v, "type");
    out.id = rd_str(r, v, "id");
    out.relation = rd_str(r, v, "relation");
    return out;
}

static void rd_explanation(reader *r, const cJSON *o, tupl_explanation *e) {
    if (!cJSON_IsObject(o)) {
        r->bad = true;
        return;
    }
    e->kind = rd_str(r, o, "kind");
    e->allowed = rd_bool(r, o, "allowed");
    e->object = rd_object(r, o, "object");
    e->relation = rd_str(r, o, "relation");
    e->expr = rd_str(r, o, "expr");
    e->relationship = rd_str(r, o, "relationship");
    e->note = rd_str(r, o, "note");
    e->more = rd_count(r, o, "more");
    e->conditional = rd_bool(r, o, "conditional");
    size_t n;
    const cJSON *cs = rd_array(r, o, "children", &n);
    tupl_explanation *kids = n ? arena_alloc(r->a, n * sizeof *kids) : NULL;
    size_t i = 0;
    const cJSON *c;
    cJSON_ArrayForEach(c, cs) {
        if (failed(r)) {
            return;
        }
        rd_explanation(r, c, &kids[i++]);
    }
    e->children = kids;
    e->n_children = i;
}

/* NULL, the root of a reply without one, is an empty tree. */
static void rd_tree(reader *r, const cJSON *o, tupl_tree *t) {
    if (o && !cJSON_IsObject(o)) {
        r->bad = true;
        return;
    }
    t->kind = rd_str(r, o, "kind");
    t->object = rd_object(r, o, "object");
    t->relation = rd_str(r, o, "relation");
    t->expr = rd_str(r, o, "expr");
    size_t n;
    const cJSON *ss = rd_array(r, o, "subjects", &n);
    tupl_subject *subs = n ? arena_alloc(r->a, n * sizeof *subs) : NULL;
    size_t i = 0;
    const cJSON *v;
    cJSON_ArrayForEach(v, ss) {
        if (failed(r)) {
            return;
        }
        if (!cJSON_IsObject(v)) {
            r->bad = true;
            return;
        }
        subs[i++] = rd_subject(r, v);
    }
    t->subjects = subs;
    t->n_subjects = i;
    const cJSON *cs = rd_array(r, o, "children", &n);
    tupl_tree *kids = n ? arena_alloc(r->a, n * sizeof *kids) : NULL;
    i = 0;
    cJSON_ArrayForEach(v, cs) {
        if (failed(r)) {
            return;
        }
        rd_tree(r, v, &kids[i++]);
    }
    t->children = kids;
    t->n_children = i;
}

static void rd_relationship(reader *r, const cJSON *o, tupl_relationship *rel) {
    if (!cJSON_IsObject(o)) {
        r->bad = true;
        return;
    }
    rel->resource = rd_object(r, o, "resource");
    rel->relation = rd_str(r, o, "relation");
    rel->subject = rd_subject(r, rd_message(r, o, "subject"));
    if (!expires_of(o, &rel->expires_us)) {
        r->bad = true;
    }
    const char *name;
    const cJSON *context;
    if (!caveat_of(o, &name, &context)) {
        r->bad = true;
        return;
    }
    rel->caveat.name = rd_copy(r, name);
    rel->caveat.context = "";
    if (context) {
        char *text = context_text(context);
        if (!text) {
            r->a->no_memory = true;
            return;
        }
        rel->caveat.context = rd_copy(r, text);
        cJSON_free(text);
    }
}

static void rd_filter(reader *r, const cJSON *o, tupl_filter *f) {
    f->resource_type = rd_str(r, o, "resourceType");
    f->resource_id = rd_str(r, o, "resourceId");
    f->relation = rd_str(r, o, "relation");
    const cJSON *s = rd_message(r, o, "subject");
    if (!s) {
        return;
    }
    tupl_subject_filter *sf = arena_alloc(r->a, sizeof *sf);
    if (!sf) {
        return;
    }
    sf->type = rd_str(r, s, "type");
    sf->id = rd_str(r, s, "id");
    /* A missing relation matches any; "" only plain subjects. */
    sf->relation = cJSON_GetObjectItemCaseSensitive(s, "relation") ? rd_str(r, s, "relation") : NULL;
    sf->non_wildcard = rd_bool(r, s, "nonWildcard");
    f->subject = sf;
}

static void rd_schema_result(reader *r, const cJSON *m, tupl_schema_result *res) {
    size_t n;
    const cJSON *ws = rd_array(r, m, "warnings", &n);
    const char **warnings = n ? arena_alloc(r->a, n * sizeof *warnings) : NULL;
    size_t i = 0;
    const cJSON *v;
    cJSON_ArrayForEach(v, ws) {
        if (failed(r)) {
            return;
        }
        if (!cJSON_IsString(v) || !v->valuestring) {
            r->bad = true;
            return;
        }
        warnings[i++] = rd_copy(r, v->valuestring);
    }
    res->warnings = warnings;
    res->n_warnings = i;
    const cJSON *gs = rd_array(r, m, "orphans", &n);
    tupl_orphans *groups = n ? arena_alloc(r->a, n * sizeof *groups) : NULL;
    i = 0;
    cJSON_ArrayForEach(v, gs) {
        if (failed(r)) {
            return;
        }
        if (!cJSON_IsObject(v)) {
            r->bad = true;
            return;
        }
        tupl_orphans *g = &groups[i++];
        g->reason = rd_str(r, v, "reason");
        rd_filter(r, rd_message(r, v, "filter"), &g->filter);
        g->count = rd_count(r, v, "count");
        res->total_orphans += g->count;
        size_t k;
        const cJSON *ss = rd_array(r, v, "sample", &k);
        tupl_relationship *sample = k ? arena_alloc(r->a, k * sizeof *sample) : NULL;
        size_t j = 0;
        const cJSON *x;
        cJSON_ArrayForEach(x, ss) {
            if (failed(r)) {
                return;
            }
            rd_relationship(r, x, &sample[j++]);
        }
        g->sample = sample;
        g->n_sample = j;
    }
    res->orphans = groups;
    res->n_orphans = i;
}

/* A result and the arena that holds it, so its free function finds the
 * arena from the result. */
typedef struct owned_explanation {
    arena a;
    tupl_explanation root;
} owned_explanation;

typedef struct owned_tree {
    arena a;
    tupl_tree root;
} owned_tree;

typedef struct owned_schema_result {
    arena a;
    tupl_schema_result root;
} owned_schema_result;

typedef struct owned_decision {
    arena a;
    tupl_decision root;
} owned_decision;

void tupl_decision_free(tupl_decision *d) {
    if (d) {
        owned_decision *o = (owned_decision *)(void *)((char *)d - offsetof(owned_decision, root));
        arena_free(&o->a);
        free(o);
    }
}

void tupl_explanation_free(tupl_explanation *e) {
    if (e) {
        owned_explanation *o = (owned_explanation *)(void *)((char *)e - offsetof(owned_explanation, root));
        arena_free(&o->a);
        free(o);
    }
}

void tupl_tree_free(tupl_tree *t) {
    if (t) {
        owned_tree *o = (owned_tree *)(void *)((char *)t - offsetof(owned_tree, root));
        arena_free(&o->a);
        free(o);
    }
}

void tupl_schema_result_free(tupl_schema_result *res) {
    if (res) {
        owned_schema_result *o = (owned_schema_result *)(void *)((char *)res - offsetof(owned_schema_result, root));
        arena_free(&o->a);
        free(o);
    }
}

/* The end of a read: the error for a broken reply or no memory, if any. */
static tupl_code finish(const reader *r, const char *what, tupl_error *err) {
    if (r->a->no_memory) {
        return fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
    }
    if (r->bad) {
        return fail(err, TUPL_INTERNAL, NULL, NULL, "the server's %s isn't well-formed", what);
    }
    return TUPL_OK;
}

static tupl_code check_call(tupl_client *z, const tupl_call *call, const tupl_check_request *req, bool explain, bool *allowed,
                            tupl_explanation **explanation, tupl_error *err) {
    if (allowed) {
        *allowed = false;
    }
    if (!z || !allowed) {
        return invalid(err, "NULL client or result");
    }
    ok(err);
    cJSON *b = cJSON_CreateObject();
    if (!b || !add_consistency(b, call, err) || !add_check(b, req, err) || !cJSON_AddBoolToObject(b, "explain", explain)) {
        cJSON_Delete(b);
        return bad_request(err);
    }
    cJSON *m;
    tupl_code code = call_json(z, call, READ, "PermissionsService/Check", b, &m, err);
    cJSON_Delete(b);
    if (code == TUPL_OK) {
        const cJSON *e = explanation ? cJSON_GetObjectItemCaseSensitive(m, "explanation") : NULL;
        if (e) {
            owned_explanation *o = calloc(1, sizeof *o);
            if (!o) {
                code = fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
            } else {
                reader r = {&o->a, false};
                rd_explanation(&r, e, &o->root);
                code = finish(&r, "explanation", err);
                if (code == TUPL_OK) {
                    *explanation = &o->root;
                } else {
                    tupl_explanation_free(&o->root);
                }
            }
        }
        /* Denied on any error, a broken explanation included. */
        *allowed = code == TUPL_OK && allowed_of(m);
        cJSON_Delete(m);
    }
    return code;
}

tupl_code tupl_check(tupl_client *z, const tupl_call *call, const tupl_check_request *req, bool *allowed, tupl_error *err) {
    return check_call(z, call, req, false, allowed, NULL, err);
}

tupl_code tupl_explain(tupl_client *z, const tupl_call *call, const tupl_check_request *req, bool *allowed,
                       tupl_explanation **explanation, tupl_error *err) {
    if (explanation) {
        *explanation = NULL;
    }
    return check_call(z, call, req, true, allowed, explanation, err);
}

/* A check's answer: allowed as tupl_check reads it, conditional with the
 * parameters the server names, and anything else denied. missingContext is
 * read strictly whatever the answer, and kept only for a conditional one. */
static void rd_decision(reader *r, const cJSON *m, tupl_decision *d) {
    size_t n;
    const cJSON *ms = rd_array(r, m, "missingContext", &n);
    const char **missing = n ? arena_alloc(r->a, n * sizeof *missing) : NULL;
    size_t i = 0;
    const cJSON *v;
    cJSON_ArrayForEach(v, ms) {
        if (failed(r)) {
            return;
        }
        if (!cJSON_IsString(v) || !v->valuestring) {
            r->bad = true;
            return;
        }
        missing[i++] = rd_copy(r, v->valuestring);
    }
    d->result = allowed_of(m) ? TUPL_ALLOWED : strcmp(text(m, "result"), "RESULT_CONDITIONAL") == 0 ? TUPL_CONDITIONAL : TUPL_DENIED;
    if (d->result == TUPL_CONDITIONAL) {
        d->missing = missing;
        d->n_missing = i;
    }
}

tupl_code tupl_decide(tupl_client *z, const tupl_call *call, const tupl_check_request *req, tupl_decision **decision,
                      tupl_error *err) {
    if (decision) {
        *decision = NULL;
    }
    if (!z || !decision) {
        return invalid(err, "NULL client or result");
    }
    ok(err);
    cJSON *b = cJSON_CreateObject();
    if (!b || !add_consistency(b, call, err) || !add_check(b, req, err) || !cJSON_AddBoolToObject(b, "explain", false)) {
        cJSON_Delete(b);
        return bad_request(err);
    }
    cJSON *m;
    tupl_code code = call_json(z, call, READ, "PermissionsService/Check", b, &m, err);
    cJSON_Delete(b);
    if (code == TUPL_OK) {
        owned_decision *o = calloc(1, sizeof *o);
        if (!o) {
            code = fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
        } else {
            reader r = {&o->a, false};
            rd_decision(&r, m, &o->root);
            code = finish(&r, "decision", err);
            if (code == TUPL_OK) {
                *decision = &o->root;
            } else {
                tupl_decision_free(&o->root);
            }
        }
        cJSON_Delete(m);
    }
    return code;
}

tupl_code tupl_check_all(tupl_client *z, const tupl_call *call, const tupl_check_request *reqs, size_t n, bool *allowed,
                         tupl_error *err) {
    if (!z || (n && (!reqs || !allowed))) {
        return invalid(err, "NULL client, checks or results");
    }
    ok(err);
    for (size_t i = 0; i < n; i++) {
        allowed[i] = false;
    }
    cJSON *b = cJSON_CreateObject();
    cJSON *items = b ? cJSON_AddArrayToObject(b, "items") : NULL;
    bool good = items && add_consistency(b, call, err);
    for (size_t i = 0; good && i < n; i++) {
        cJSON *it = cJSON_CreateObject();
        good = it && cJSON_AddItemToArray(items, it) && add_check(it, &reqs[i], err);
    }
    if (!good) {
        cJSON_Delete(b);
        return bad_request(err);
    }
    cJSON *m;
    tupl_code code = call_json(z, call, READ, "PermissionsService/BulkCheck", b, &m, err);
    cJSON_Delete(b);
    if (code != TUPL_OK) {
        return code;
    }
    const cJSON *results = cJSON_GetObjectItemCaseSensitive(m, "results");
    size_t got = cJSON_IsArray(results) ? (size_t)cJSON_GetArraySize(results) : 0;
    if (got != n) {
        cJSON_Delete(m);
        return fail(err, TUPL_INTERNAL, NULL, NULL, "the server answered %zu of %zu checks", got, n);
    }
    size_t i = 0;
    const cJSON *r;
    cJSON_ArrayForEach(r, results) {
        const cJSON *e = cJSON_GetObjectItemCaseSensitive(r, "error");
        if (cJSON_IsObject(e)) {
            const char *name = text(e, "code");
            code = fail(err, *name ? code_of(name) : TUPL_UNKNOWN, text(e, "reason"), NULL, "check %zu: %s", i, text(e, "message"));
            for (size_t j = 0; j < n; j++) {
                allowed[j] = false;
            }
            break;
        }
        allowed[i++] = allowed_of(r);
    }
    cJSON_Delete(m);
    return code;
}

static tupl_code token_of(const cJSON *m, const char *k, tupl_token *tok, tupl_error *err) {
    const char *t = text(m, k);
    if (strlen(t) >= sizeof tok->s) {
        return fail(err, TUPL_INTERNAL, NULL, NULL, "the server's token is over %zu bytes", sizeof tok->s - 1);
    }
    copy(tok->s, sizeof tok->s, t);
    return TUPL_OK;
}

tupl_code tupl_write(tupl_client *z, const tupl_call *call, const tupl_write_op *ops, size_t n, tupl_token *tok,
                     tupl_error *err) {
    if (!z || !tok || (n && !ops)) {
        return invalid(err, "NULL client, ops or token");
    }
    ok(err);
    tok->s[0] = '\0';
    cJSON *b = cJSON_CreateObject();
    cJSON *updates = b ? cJSON_AddArrayToObject(b, "updates") : NULL;
    cJSON *pre = b ? cJSON_AddArrayToObject(b, "preconditions") : NULL;
    cJSON *post = b ? cJSON_AddArrayToObject(b, "postconditions") : NULL;
    bool good = updates && pre && post;
    static const char *const ops_name[] = {"OP_TOUCH", "OP_CREATE", "OP_DELETE"};
    for (size_t i = 0; good && i < n; i++) {
        const tupl_write_op *o = &ops[i];
        switch (o->kind) {
        case TUPL_TOUCH:
        case TUPL_CREATE:
        case TUPL_DELETE:
            if (o->n && !o->relationships) {
                good = false;
            }
            for (size_t j = 0; good && j < o->n; j++) {
                good = add_relationship(updates, &o->relationships[j], ops_name[o->kind], err);
            }
            break;
        case TUPL_REQUIRE:
        case TUPL_FORBID:
        case TUPL_ENSURE:
        case TUPL_ENSURE_NONE: {
            cJSON *to = o->kind == TUPL_REQUIRE || o->kind == TUPL_FORBID ? pre : post;
            const char *must = o->kind == TUPL_REQUIRE || o->kind == TUPL_ENSURE ? "MUST_MATCH" : "MUST_NOT_MATCH";
            cJSON *c = cJSON_CreateObject();
            if (!c || !cJSON_AddItemToArray(to, c)) {
                cJSON_Delete(c);
                good = false;
                break;
            }
            good = add_filter(c, "filter", o->filter) && add_str(c, "must", must);
            break;
        }
        default:
            cJSON_Delete(b);
            return invalid(err, "an unknown write op");
        }
    }
    if (!good) {
        cJSON_Delete(b);
        return bad_request(err);
    }
    cJSON *m;
    tupl_code code = call_json(z, call, WRITE, "RelationshipsService/WriteRelationships", b, &m, err);
    cJSON_Delete(b);
    if (code == TUPL_OK) {
        code = token_of(m, "writtenAt", tok, err);
        cJSON_Delete(m);
    }
    return code;
}

tupl_code tupl_grant(tupl_client *z, const tupl_call *call, const tupl_relationship *rels, size_t n, tupl_token *tok,
                     tupl_error *err) {
    tupl_write_op op = {TUPL_TOUCH, rels, n, NULL};
    return tupl_write(z, call, &op, 1, tok, err);
}

tupl_code tupl_revoke(tupl_client *z, const tupl_call *call, const tupl_relationship *rels, size_t n, tupl_token *tok,
                      tupl_error *err) {
    tupl_write_op op = {TUPL_DELETE, rels, n, NULL};
    return tupl_write(z, call, &op, 1, tok, err);
}

tupl_code tupl_expand(tupl_client *z, const tupl_call *call, const char *type, const char *id, const char *relation,
                      tupl_tree **tree, tupl_error *err) {
    if (!z || !tree) {
        return invalid(err, "NULL client or result");
    }
    *tree = NULL;
    ok(err);
    cJSON *b = cJSON_CreateObject();
    if (!b || !add_consistency(b, call, err) || !add_object(b, "resource", (tupl_object){type, id}) || !add_str(b, "relation", relation)) {
        cJSON_Delete(b);
        return bad_request(err);
    }
    cJSON *m;
    tupl_code code = call_json(z, call, READ, "PermissionsService/Expand", b, &m, err);
    cJSON_Delete(b);
    if (code == TUPL_OK) {
        owned_tree *o = calloc(1, sizeof *o);
        if (!o) {
            code = fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
        } else {
            reader r = {&o->a, false};
            rd_tree(&r, cJSON_GetObjectItemCaseSensitive(m, "tree"), &o->root);
            code = finish(&r, "tree", err);
            if (code == TUPL_OK) {
                *tree = &o->root;
            } else {
                tupl_tree_free(&o->root);
            }
        }
        cJSON_Delete(m);
    }
    return code;
}

tupl_code tupl_read_schema(tupl_client *z, const tupl_call *call, char **schema, tupl_token *tok, tupl_error *err) {
    if (!z || !schema || !tok) {
        return invalid(err, "NULL client or result");
    }
    *schema = NULL;
    tok->s[0] = '\0';
    ok(err);
    cJSON *b = cJSON_CreateObject();
    if (!b || !add_consistency(b, call, err)) {
        cJSON_Delete(b);
        return bad_request(err);
    }
    cJSON *m;
    tupl_code code = call_json(z, call, READ, "SchemaService/ReadSchema", b, &m, err);
    cJSON_Delete(b);
    if (code == TUPL_OK) {
        code = token_of(m, "readAt", tok, err);
        if (code == TUPL_OK && !(*schema = strdup(text(m, "schema")))) {
            code = fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
        }
        cJSON_Delete(m);
    }
    return code;
}

tupl_code tupl_write_schema(tupl_client *z, const tupl_call *call, const char *schema, bool force, bool dry_run,
                            tupl_schema_result **res, tupl_error *err) {
    if (!z || !res) {
        return invalid(err, "NULL client or result");
    }
    *res = NULL;
    ok(err);
    cJSON *b = cJSON_CreateObject();
    if (!b || !add_str(b, "schema", schema) || !cJSON_AddBoolToObject(b, "force", force) || !cJSON_AddBoolToObject(b, "dryRun", dry_run)) {
        cJSON_Delete(b);
        return bad_request(err);
    }
    cJSON *m;
    tupl_code code = call_json(z, call, WRITE, "SchemaService/WriteSchema", b, &m, err);
    cJSON_Delete(b);
    if (code == TUPL_OK) {
        owned_schema_result *o = calloc(1, sizeof *o);
        if (!o) {
            code = fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
        } else {
            reader r = {&o->a, false};
            code = token_of(m, "writtenAt", &o->root.token, err);
            if (code == TUPL_OK) {
                rd_schema_result(&r, m, &o->root);
                code = finish(&r, "schema result", err);
            }
            if (code == TUPL_OK) {
                *res = &o->root;
            } else {
                tupl_schema_result_free(&o->root);
            }
        }
        cJSON_Delete(m);
    }
    return code;
}

/* Iterators. */

typedef enum iter_kind { RELATIONSHIPS, IDS, SUBJECTS } iter_kind;

struct tupl_iter {
    tupl_client *z;
    tupl_call call;
    char *token;
    const char *path;
    iter_kind kind;
    cJSON *body;
    cJSON *page; /* the current page's message */
    const cJSON *at; /* the next item in it */
    char *cursor;
    char *subject_type;
    bool everyone; /* a last "type:*" is still to come */
    bool repeated; /* the server sent back its cursor: an error to give after the page's items */
    bool done;
    tupl_code broken; /* set when the request couldn't be built */
    tupl_error why;   /* and why, when it was invalid_argument with a reason of its own */
    char *item;
    char *context;         /* the current read item's caveat context, from cJSON's allocator */
    tupl_relationship rel; /* the current item of a read, pointing into page and context */
    tupl_subject sub;      /* the current item of a subject lookup */
};

static tupl_iter *iter_new(tupl_client *z, const tupl_call *call, const char *path, iter_kind kind) {
    tupl_iter *it = calloc(1, sizeof *it);
    if (!it) {
        return NULL;
    }
    it->z = z;
    it->path = path;
    it->kind = kind;
    it->body = cJSON_CreateObject();
    it->cursor = strdup("");
    if (call) {
        it->call = *call;
        if (call->token && !(it->token = strdup(call->token))) {
            it->broken = TUPL_INTERNAL;
        }
        it->call.token = it->token;
    }
    if (!it->body || !it->cursor) {
        it->broken = TUPL_INTERNAL;
    }
    if (!z) {
        it->broken = TUPL_INVALID_ARGUMENT;
    }
    return it;
}

tupl_iter *tupl_read(tupl_client *z, const tupl_call *call, const tupl_filter *f) {
    tupl_iter *it = iter_new(z, call, "RelationshipsService/ReadRelationships", RELATIONSHIPS);
    if (it && !it->broken && !add_filter(it->body, "filter", f)) {
        it->broken = TUPL_INVALID_ARGUMENT;
    }
    return it;
}

tupl_iter *tupl_lookup(tupl_client *z, const tupl_call *call, const tupl_lookup_request *r) {
    tupl_iter *it = iter_new(z, call, "PermissionsService/LookupResources", IDS);
    if (it && !it->broken &&
        !(r && add_str(it->body, "resourceType", r->resource_type) && add_str(it->body, "permission", r->permission) &&
          add_subject(it->body, "subject", r->subject) && add_context(it->body, r->context, &it->why))) {
        it->broken = TUPL_INVALID_ARGUMENT;
    }
    return it;
}

tupl_iter *tupl_lookup_subjects(tupl_client *z, const tupl_call *call, const tupl_subjects_request *r) {
    tupl_iter *it = iter_new(z, call, "PermissionsService/LookupSubjects", SUBJECTS);
    if (it && !it->broken &&
        !(r && add_object(it->body, "resource", r->resource) && add_str(it->body, "permission", r->permission) &&
          add_str(it->body, "subjectType", r->subject_type) && add_context(it->body, r->context, &it->why) &&
          (it->subject_type = strdup(r->subject_type)))) {
        it->broken = TUPL_INVALID_ARGUMENT;
    }
    return it;
}

static char *subject_text(const cJSON *s) {
    const char *rel = text(s, "relation");
    size_t n = strlen(text(s, "type")) + strlen(text(s, "id")) + strlen(rel) + 3;
    char *out = malloc(n);
    if (out) {
        snprintf(out, n, "%s:%s%s%s", text(s, "type"), text(s, "id"), *rel ? "#" : "", rel);
    }
    return out;
}

/* An item's text, and for a read its struct. A read's expiration and
 * caveat are read before, since a bad one ends the read. */
static char *item_text(tupl_iter *it, const cJSON *v, int64_t expires_us, const char *caveat, const cJSON *context) {
    switch (it->kind) {
    case RELATIONSHIPS: {
        const cJSON *res = cJSON_GetObjectItemCaseSensitive(v, "resource");
        const cJSON *s = cJSON_GetObjectItemCaseSensitive(v, "subject");
        if (context && !(it->context = context_text(context))) {
            return NULL;
        }
        const char *ctx = it->context ? it->context : "";
        it->rel = (tupl_relationship){{text(res, "type"), text(res, "id")},
                                      text(v, "relation"),
                                      {text(s, "type"), text(s, "id"), text(s, "relation")},
                                      expires_us,
                                      {caveat, ctx}};
        char *sub = subject_text(s);
        if (!sub) {
            return NULL;
        }
        char at[32] = "";
        if (expires_us) {
            tupl__format_time(expires_us, at);
        }
        size_t n = strlen(text(res, "type")) + strlen(text(res, "id")) + strlen(text(v, "relation")) + strlen(sub) + strlen(caveat) +
                   strlen(ctx) + strlen(at) + 21;
        char *out = malloc(n);
        if (out) {
            snprintf(out, n, "%s:%s#%s@%s%s%s%s%s%s%s%s%s", text(res, "type"), text(res, "id"), text(v, "relation"), sub,
                     *caveat ? "[" : "", caveat, *ctx ? ":" : "", ctx, *caveat ? "]" : "", expires_us ? "[expiration:" : "", at,
                     expires_us ? "]" : "");
        }
        free(sub);
        return out;
    }
    case IDS:
        return cJSON_IsString(v) && v->valuestring ? strdup(v->valuestring) : strdup("");
    case SUBJECTS: {
        const char *id = cJSON_IsString(v) && v->valuestring ? v->valuestring : "";
        it->sub = (tupl_subject){it->subject_type, id, ""};
        size_t n = strlen(it->subject_type) + strlen(id) + 2;
        char *out = malloc(n);
        if (out) {
            snprintf(out, n, "%s:%s", it->subject_type, id);
        }
        return out;
    }
    }
    return NULL;
}

static const char *items_key(iter_kind k) {
    return k == RELATIONSHIPS ? "relationships" : k == IDS ? "resourceIds" : "subjectIds";
}

tupl_code tupl_next(tupl_iter *it, const char **item, tupl_error *err) {
    if (!item) {
        return invalid(err, "NULL item");
    }
    *item = NULL;
    if (!it) {
        return invalid(err, "NULL iterator");
    }
    free(it->item);
    it->item = NULL;
    cJSON_free(it->context);
    it->context = NULL;
    if (it->broken) {
        tupl_code c = it->broken;
        it->broken = TUPL_OK;
        it->done = true;
        if (c == TUPL_INVALID_ARGUMENT && it->why.code == TUPL_INVALID_ARGUMENT) {
            if (err) {
                *err = it->why;
            }
            return c;
        }
        return c == TUPL_INVALID_ARGUMENT ? bad_request(err) : fail(err, c, NULL, NULL, "out of memory");
    }
    ok(err);
    for (;;) {
        if (it->at) {
            const cJSON *v = it->at;
            it->at = v->next;
            int64_t expires_us = 0;
            const char *caveat = "";
            const cJSON *context = NULL;
            const char *bad = NULL;
            if (it->kind == RELATIONSHIPS && !expires_of(v, &expires_us)) {
                bad = "the server sent an expiresAt that isn't an RFC 3339 time after 1970, exact to the microsecond";
            } else if (it->kind == RELATIONSHIPS && !caveat_of(v, &caveat, &context)) {
                bad = "the server sent a caveat that isn't an object with a name, and a context that is an object";
            }
            if (bad) {
                /* The items before it were good; the read ends here. */
                it->at = NULL;
                it->done = true;
                it->repeated = false;
                return fail(err, TUPL_INTERNAL, NULL, NULL, "%s", bad);
            }
            it->item = item_text(it, v, expires_us, caveat, context);
            if (!it->item) {
                it->done = true;
                return fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
            }
            *item = it->item;
            return TUPL_OK;
        }
        if (it->repeated) {
            it->repeated = false;
            return fail(err, TUPL_INTERNAL, NULL, NULL, "the server answered with the cursor it was sent, so the read would never end");
        }
        if (it->done) {
            if (it->everyone) {
                it->everyone = false;
                size_t n = strlen(it->subject_type) + 3;
                if (!(it->item = malloc(n))) {
                    return fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
                }
                snprintf(it->item, n, "%s:*", it->subject_type);
                it->sub = (tupl_subject){it->subject_type, "*", ""};
                *item = it->item;
            }
            return TUPL_OK;
        }
        cJSON *page = cJSON_Duplicate(it->body, true);
        bool good = page && add_consistency(page, &it->call, err) && cJSON_AddNumberToObject(page, "limit", it->z->page_size) &&
                    add_str(page, "cursor", it->cursor);
        if (!good) {
            cJSON_Delete(page);
            it->done = true;
            return bad_request(err);
        }
        cJSON *m;
        tupl_code code = call_json(it->z, &it->call, READ, it->path, page, &m, err);
        cJSON_Delete(page);
        if (code != TUPL_OK) {
            /* A paged read ends after an error. */
            it->done = true;
            return code;
        }
        cJSON_Delete(it->page);
        it->page = m;
        const cJSON *items = cJSON_GetObjectItemCaseSensitive(m, items_key(it->kind));
        it->at = cJSON_IsArray(items) ? items->child : NULL;
        char *next = strdup(text(m, "nextCursor"));
        if (!next) {
            it->done = true;
            return fail(err, TUPL_INTERNAL, NULL, NULL, "out of memory");
        }
        /* A server that answers with the cursor it was sent would make this
         * page forever. Ours always moves it: it encodes the last key. */
        if (*next && strcmp(next, it->cursor) == 0) {
            it->done = it->repeated = true;
        }
        free(it->cursor);
        it->cursor = next;
        if (!*next) {
            it->done = true;
            it->everyone = it->kind == SUBJECTS && cJSON_IsTrue(cJSON_GetObjectItemCaseSensitive(m, "everyoneElse"));
        }
    }
}

const tupl_relationship *tupl_item_relationship(const tupl_iter *it) {
    return it && it->kind == RELATIONSHIPS && it->item ? &it->rel : NULL;
}

const tupl_subject *tupl_item_subject(const tupl_iter *it) {
    return it && it->kind == SUBJECTS && it->item ? &it->sub : NULL;
}

void tupl_iter_free(tupl_iter *it) {
    if (!it) {
        return;
    }
    cJSON_Delete(it->body);
    cJSON_Delete(it->page);
    free(it->cursor);
    free(it->token);
    free(it->subject_type);
    free(it->item);
    cJSON_free(it->context);
    free(it);
}
