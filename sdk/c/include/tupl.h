/*
 * tupl: a C client for a tupl server, over its HTTP/JSON API, on libcurl.
 *
 *   tupl_error err;
 *   tupl_client *z = tupl_client_new("http://localhost:8080", getenv("TUPL_KEY"), NULL, &err);
 *   tupl_check_request req = {{"document", "readme"}, "edit", {"user", "alice", NULL}, TUPL_LEGACY_NONE, TUPL_NO_CONTEXT};
 *   bool allowed;
 *   if (tupl_check(z, NULL, &req, &allowed, &err) != TUPL_OK) { ... err.code, err.message ... }
 *   tupl_client_free(z);
 *
 * A check is allowed only when the server answers RESULT_HAS_PERMISSION;
 * any other answer, an unknown one included, is a denial, and on any error
 * *allowed is false.
 *
 * Every call has a timeout (10s by default; for an iterator, each page)
 * that bounds the whole exchange, the name lookup included. Reads are
 * retried on unavailable and aborted; writes only when nothing was written:
 * the server answered aborted because the schema changed, or no connection
 * was made. A read takes one of the client's idle libcurl handles, and
 * reuses its connection; a write always gets a new handle and a new
 * connection, so libcurl never resends a write on a reused connection that
 * died.
 *
 * Thread safety: a tupl_client may be used by many threads at once; its
 * idle handles are behind a mutex, and no handle is used by two calls at
 * once. tupl_client_new and tupl_client_free
 * are safe to call from any thread, though a client must not be freed while
 * a call on it runs. A tupl_iter belongs to one thread at a time. libcurl
 * must be 7.87.0 or later, built thread-safe with an asynchronous resolver;
 * tupl_client_new refuses to make a client otherwise.
 *
 * Strings passed in are copied or used only during the call. Strings handed
 * back through a char ** are the caller's, freed with tupl_free; an
 * iterator's items stay valid until the next tupl_next or tupl_iter_free.
 * The API key never appears in an error.
 */
#ifndef TUPL_H
#define TUPL_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define TUPL_VERSION "0.0.0"

/* The kind of an error, as the server reports it. */
typedef enum tupl_code {
    TUPL_OK = 0,
    TUPL_CANCELED,
    TUPL_UNKNOWN,
    TUPL_INVALID_ARGUMENT,
    TUPL_DEADLINE_EXCEEDED,
    TUPL_NOT_FOUND,
    TUPL_ALREADY_EXISTS,
    TUPL_PERMISSION_DENIED,
    TUPL_RESOURCE_EXHAUSTED,
    TUPL_FAILED_PRECONDITION,
    TUPL_ABORTED,
    TUPL_OUT_OF_RANGE,
    TUPL_UNIMPLEMENTED,
    TUPL_INTERNAL,
    TUPL_UNAVAILABLE,
    TUPL_DATA_LOSS,
    TUPL_UNAUTHENTICATED
} tupl_code;

/* The code's wire name, such as "failed_precondition"; "ok" for TUPL_OK. */
const char *tupl_code_name(tupl_code code);

/* What went wrong. reason names the specific error when a code covers
 * several: precondition, no_schema, orphans, ... */
typedef struct tupl_error {
    tupl_code code;
    char message[512];
    char reason[64];
    char request_id[64];
} tupl_error;

/* An opaque revision token: what a write returns. */
typedef struct tupl_token {
    char s[128];
} tupl_token;

typedef struct tupl_object {
    const char *type;
    const char *id;
} tupl_object;

/* A subject: an object, every object of a type (id "*"), or a subject set
 * (with a relation, as in team:eng#member). relation is NULL or "" for a
 * plain subject. */
typedef struct tupl_subject {
    const char *type;
    const char *id;
    const char *relation;
} tupl_subject;

/* A caveat a relationship holds under: the name of a caveat in the schema,
 * and the context stored with it, the text of a JSON object such as
 * {"cidr":"10.0.0.0/8"}. A NULL or "" name is none, and so is a NULL or ""
 * context. A write refuses a context that isn't a JSON object, or one
 * without a name, with invalid_argument; the server refuses a caveat the
 * relation doesn't allow. A read gives "" for none, and the context
 * compact, with its keys sorted. */
typedef struct tupl_caveat {
    const char *name;
    const char *context;
} tupl_caveat;

/* No caveat, for a relationship's caveat in an initializer. */
#define TUPL_NO_CAVEAT {NULL, NULL}

/* expires_us is when the relationship stops counting, in microseconds
 * since the Unix epoch, in UTC: (int64_t)t * 1000000 for a time_t t. 0,
 * a zero-initialised relationship's, is none. A write refuses a negative
 * one, or one past the end of the year 9999, with invalid_argument; the
 * server refuses one that has already passed. caveat is the condition it
 * holds under; a zero-initialised relationship has none. */
typedef struct tupl_relationship {
    tupl_object resource;
    const char *relation;
    tupl_subject subject;
    int64_t expires_us;
    tupl_caveat caveat;
} tupl_relationship;

/* No expiration, for a relationship's expires_us. */
#define TUPL_NO_EXPIRATION 0

/* No context, for a check's or a lookup's context. */
#define TUPL_NO_CONTEXT NULL

/* Another system's decision for the same question as a check, such as the
 * system tupl replaces. The server compares its answer with it, counts the
 * outcome and logs a disagreement; the answer doesn't change. NONE, a
 * zero-initialised request's, sends nothing. */
typedef enum tupl_legacy {
    TUPL_LEGACY_NONE = 0,
    TUPL_LEGACY_ALLOWED,
    TUPL_LEGACY_DENIED
} tupl_legacy;

/* A request's context gives caveats' parameters: the text of a JSON object,
 * such as {"user_ip":"10.1.2.3"}, at most 4 KiB. Where a relationship
 * stores a value for the same parameter, the stored one wins. NULL or "",
 * a zero-initialised request's, sends none; one that isn't a JSON object
 * is invalid_argument, and nothing is sent. */
typedef struct tupl_check_request {
    tupl_object resource;
    const char *permission;
    tupl_subject subject;
    tupl_legacy legacy;
    const char *context;
} tupl_check_request;

/* A lookup gives only what is allowed, never what a caveat leaves
 * conditional. */
typedef struct tupl_lookup_request {
    const char *resource_type;
    const char *permission;
    tupl_subject subject;
    const char *context;
} tupl_lookup_request;

typedef struct tupl_subjects_request {
    tupl_object resource;
    const char *permission;
    const char *subject_type;
    const char *context;
} tupl_subjects_request;

/* The subject part of a filter. relation NULL matches any; "" matches only
 * plain subjects, never subject sets. */
typedef struct tupl_subject_filter {
    const char *type;
    const char *id;
    const char *relation;
    bool non_wildcard;
} tupl_subject_filter;

/* Selects relationships; NULL or "" fields match anything. */
typedef struct tupl_filter {
    const char *resource_type;
    const char *resource_id;
    const char *relation;
    const tupl_subject_filter *subject;
} tupl_filter;

typedef enum tupl_op_kind {
    TUPL_TOUCH,      /* write relationships, leaving existing ones */
    TUPL_CREATE,     /* write relationships; fail if any exists */
    TUPL_DELETE,     /* remove relationships; missing ones are ignored */
    TUPL_REQUIRE,    /* fail unless filter matches before the write */
    TUPL_FORBID,     /* fail if filter matches before the write */
    TUPL_ENSURE,     /* fail unless filter matches after the write */
    TUPL_ENSURE_NONE /* fail if filter matches after the write */
} tupl_op_kind;

/* One part of an atomic write: relationships (n of them) for the updates,
 * a filter for the conditions. */
typedef struct tupl_write_op {
    tupl_op_kind kind;
    const tupl_relationship *relationships;
    size_t n;
    const tupl_filter *filter;
} tupl_write_op;

typedef enum tupl_consistency {
    TUPL_LATEST = 0, /* a recent revision; the default */
    TUPL_AT_LEAST,   /* at least as fresh as the token */
    TUPL_EXACT,      /* exactly the token's revision */
    TUPL_FULL        /* the head */
} tupl_consistency;

/* Per call, all optional: how fresh a read must be (token for AT_LEAST and
 * EXACT), and a deadline in tupl_now_ms() terms, 0 for none, sooner than
 * the timeout. */
typedef struct tupl_call {
    tupl_consistency consistency;
    const char *token;
    int64_t deadline_ms;
} tupl_call;

/* Client options. */
typedef struct tupl_options {
    int64_t timeout_ms;       /* each request; default 10000 */
    int page_size;            /* each page of an iterator; default the server's maximum */
    int64_t retry_backoff_ms; /* the first retry's maximum wait; default 100, doubling to 2000 */
} tupl_options; /* zero takes the default; a negative value is invalid_argument */

/* What a server returns is read strictly: a field of the wrong JSON type,
 * a count that isn't a whole number from 0 to INT32_MAX, an expiresAt
 * that isn't an RFC 3339 time after 1970, exact to the microsecond, or a
 * caveat without a name or with a context that isn't an object, makes the
 * call internal (a read ends with it at that item). A field the server left out is "", 0, false or no elements.
 * Strings are never NULL, except where NULL means something: a filter's
 * subject, and that subject's relation (NULL for any). */

/* What a check decides: allowed, denied, or conditional, when a caveat the
 * request's context doesn't decide stands in the way. */
typedef enum tupl_result {
    TUPL_DENIED = 0,
    TUPL_ALLOWED,
    TUPL_CONDITIONAL
} tupl_result;

typedef struct tupl_decision {
    tupl_result result;
    const char *const *missing; /* for a conditional one, the parameters the context lacks, sorted */
    size_t n_missing;
} tupl_decision;

/* How a check was decided: for an allowed check, the relationships that
 * grant access; for a denied one, where each path stopped. A conditional
 * node is neither allowed nor denied: it rests on a caveat the context
 * leaves undecided, or one that failed. */
typedef struct tupl_explanation {
    const char *kind; /* permission, relation, union, intersection, exclusion, arrow, nil, ... */
    bool allowed;
    tupl_object object;
    const char *relation;
    const char *expr;
    const char *relationship; /* for relationship and wildcard nodes, as "document:readme#owner@user:alice" */
    const char *note;
    const struct tupl_explanation *children;
    size_t n_children;
    int32_t more; /* children not listed */
    bool conditional;
} tupl_explanation;

/* The expansion of a relation or permission: a relation is a leaf with its
 * stored subjects; a permission has one child, its expression; operators
 * have their operands; an arrow has one child per object it reaches. */
typedef struct tupl_tree {
    const char *kind; /* relation, permission, union, intersection, exclusion, arrow, nil or cycle */
    tupl_object object;
    const char *relation;
    const char *expr;
    const tupl_subject *subjects; /* relation is "" for a plain subject */
    size_t n_subjects;
    const struct tupl_tree *children;
    size_t n_children;
} tupl_tree;

/* One kind of stored relationship a schema change strands. */
typedef struct tupl_orphans {
    const char *reason;
    tupl_filter filter; /* the relationships of this kind; its subject is NULL when it has none */
    int32_t count;
    const tupl_relationship *sample; /* the first few, in key order */
    size_t n_sample;
} tupl_orphans;

typedef struct tupl_schema_result {
    tupl_token token; /* empty for a dry run */
    const char *const *warnings;
    size_t n_warnings;
    const tupl_orphans *orphans;
    size_t n_orphans;
    int64_t total_orphans; /* the counts' sum */
} tupl_schema_result;

typedef struct tupl_client tupl_client;
typedef struct tupl_iter tupl_iter;

/* The monotonic clock, in milliseconds, for tupl_call.deadline_ms. */
int64_t tupl_now_ms(void);

/* A client of the server at url (http or https, no query or fragment), with
 * key, or NULL for none. NULL, with err set, if url or key is bad (a key
 * read from a file may end in a newline: that is refused, never trimmed),
 * or libcurl lacks what the client needs. */
tupl_client *tupl_client_new(const char *url, const char *key, const tupl_options *opts, tupl_error *err);
void tupl_client_free(tupl_client *z);

/* *allowed is true only when the check is allowed: a conditional answer
 * is false, as a denial is. tupl_decide tells the two apart. */
tupl_code tupl_check(tupl_client *z, const tupl_call *call, const tupl_check_request *req, bool *allowed, tupl_error *err);
/* A check that tells a denial from a conditional answer: RESULT_HAS_PERMISSION
 * is TUPL_ALLOWED, RESULT_CONDITIONAL is TUPL_CONDITIONAL with the
 * parameters the context lacks, and anything else is TUPL_DENIED.
 * *decision is the caller's to tupl_decision_free; NULL on an error. */
tupl_code tupl_decide(tupl_client *z, const tupl_call *call, const tupl_check_request *req, tupl_decision **decision,
                      tupl_error *err);
void tupl_decision_free(tupl_decision *d);
/* Answers n requests at one revision, into allowed[0..n), each true only
 * when allowed. Fails if any fails. */
tupl_code tupl_check_all(tupl_client *z, const tupl_call *call, const tupl_check_request *reqs, size_t n, bool *allowed,
                         tupl_error *err);
/* *explanation is how the check was decided, the caller's to
 * tupl_explanation_free; NULL if the server sent none, or on an error. */
tupl_code tupl_explain(tupl_client *z, const tupl_call *call, const tupl_check_request *req, bool *allowed,
                       tupl_explanation **explanation, tupl_error *err);
void tupl_explanation_free(tupl_explanation *e);
tupl_code tupl_grant(tupl_client *z, const tupl_call *call, const tupl_relationship *rels, size_t n, tupl_token *tok,
                     tupl_error *err);
tupl_code tupl_revoke(tupl_client *z, const tupl_call *call, const tupl_relationship *rels, size_t n, tupl_token *tok,
                      tupl_error *err);
tupl_code tupl_write(tupl_client *z, const tupl_call *call, const tupl_write_op *ops, size_t n, tupl_token *tok,
                     tupl_error *err);
/* *tree is the expansion, the caller's to tupl_tree_free; NULL on an
 * error. */
tupl_code tupl_expand(tupl_client *z, const tupl_call *call, const char *type, const char *id, const char *relation,
                      tupl_tree **tree, tupl_error *err);
void tupl_tree_free(tupl_tree *t);
/* *schema is the caller's to tupl_free. */
tupl_code tupl_read_schema(tupl_client *z, const tupl_call *call, char **schema, tupl_token *tok, tupl_error *err);
/* *res is what the write did (or, for a dry run, would do), the caller's to
 * tupl_schema_result_free; NULL on an error. */
tupl_code tupl_write_schema(tupl_client *z, const tupl_call *call, const char *schema, bool force, bool dry_run,
                            tupl_schema_result **res, tupl_error *err);
void tupl_schema_result_free(tupl_schema_result *r);

/* Paged reads. Each item is text: a relationship
 * ("document:readme#owner@user:alice", then "[on_net]" or
 * "[on_net:{"cidr":"10.0.0.0/8"}]" under a caveat, and
 * "[expiration:2026-12-31T00:00:00Z]" when it expires), a resource id, or a
 * subject ("user:alice"; a last "user:*" means every other user too). Pages
 * are fetched as tupl_next goes; NULL only when out of memory. */
tupl_iter *tupl_read(tupl_client *z, const tupl_call *call, const tupl_filter *f);
tupl_iter *tupl_lookup(tupl_client *z, const tupl_call *call, const tupl_lookup_request *req);
tupl_iter *tupl_lookup_subjects(tupl_client *z, const tupl_call *call, const tupl_subjects_request *req);
/* The next item into *item, NULL at the end. After an error the iterator
 * ends, so a loop that goes on doesn't send the same page forever. */
tupl_code tupl_next(tupl_iter *it, const char **item, tupl_error *err);
/* The current item as a struct, so a caller needn't split the text: a
 * read's relationship, or a subject lookup's subject (id "*" for every
 * other subject of the type). NULL for another kind of iterator, or when
 * there is no current item. Valid as long as the item is. */
const tupl_relationship *tupl_item_relationship(const tupl_iter *it);
const tupl_subject *tupl_item_subject(const tupl_iter *it);
void tupl_iter_free(tupl_iter *it);

void tupl_free(void *p);

#ifdef __cplusplus
}
#endif

#endif
