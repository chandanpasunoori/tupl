/*
 * zbar: a C client for a zbar server, over its HTTP/JSON API, on libcurl.
 *
 *   zbar_error err;
 *   zbar_client *z = zbar_client_new("http://localhost:8080", getenv("ZBAR_KEY"), NULL, &err);
 *   zbar_check_request req = {{"document", "readme"}, "edit", {"user", "alice", NULL}};
 *   bool allowed;
 *   if (zbar_check(z, NULL, &req, &allowed, &err) != ZBAR_OK) { ... err.code, err.message ... }
 *   zbar_client_free(z);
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
 * Thread safety: a zbar_client may be used by many threads at once; its
 * idle handles are behind a mutex, and no handle is used by two calls at
 * once. zbar_client_new and zbar_client_free
 * are safe to call from any thread, though a client must not be freed while
 * a call on it runs. A zbar_iter belongs to one thread at a time. libcurl
 * must be 7.87.0 or later, built thread-safe with an asynchronous resolver;
 * zbar_client_new refuses to make a client otherwise.
 *
 * Strings passed in are copied or used only during the call. Strings handed
 * back through a char ** are the caller's, freed with zbar_free; an
 * iterator's items stay valid until the next zbar_next or zbar_iter_free.
 * The API key never appears in an error.
 */
#ifndef ZBAR_H
#define ZBAR_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define ZBAR_VERSION "0.0.0"

/* The kind of an error, as the server reports it. */
typedef enum zbar_code {
    ZBAR_OK = 0,
    ZBAR_CANCELED,
    ZBAR_UNKNOWN,
    ZBAR_INVALID_ARGUMENT,
    ZBAR_DEADLINE_EXCEEDED,
    ZBAR_NOT_FOUND,
    ZBAR_ALREADY_EXISTS,
    ZBAR_PERMISSION_DENIED,
    ZBAR_RESOURCE_EXHAUSTED,
    ZBAR_FAILED_PRECONDITION,
    ZBAR_ABORTED,
    ZBAR_OUT_OF_RANGE,
    ZBAR_UNIMPLEMENTED,
    ZBAR_INTERNAL,
    ZBAR_UNAVAILABLE,
    ZBAR_DATA_LOSS,
    ZBAR_UNAUTHENTICATED
} zbar_code;

/* The code's wire name, such as "failed_precondition"; "ok" for ZBAR_OK. */
const char *zbar_code_name(zbar_code code);

/* What went wrong. reason names the specific error when a code covers
 * several: precondition, no_schema, orphans, ... */
typedef struct zbar_error {
    zbar_code code;
    char message[512];
    char reason[64];
    char request_id[64];
} zbar_error;

/* An opaque revision token: what a write returns. */
typedef struct zbar_token {
    char s[128];
} zbar_token;

typedef struct zbar_object {
    const char *type;
    const char *id;
} zbar_object;

/* A subject: an object, every object of a type (id "*"), or a subject set
 * (with a relation, as in team:eng#member). relation is NULL or "" for a
 * plain subject. */
typedef struct zbar_subject {
    const char *type;
    const char *id;
    const char *relation;
} zbar_subject;

typedef struct zbar_relationship {
    zbar_object resource;
    const char *relation;
    zbar_subject subject;
} zbar_relationship;

typedef struct zbar_check_request {
    zbar_object resource;
    const char *permission;
    zbar_subject subject;
} zbar_check_request;

typedef struct zbar_lookup_request {
    const char *resource_type;
    const char *permission;
    zbar_subject subject;
} zbar_lookup_request;

typedef struct zbar_subjects_request {
    zbar_object resource;
    const char *permission;
    const char *subject_type;
} zbar_subjects_request;

/* The subject part of a filter. relation NULL matches any; "" matches only
 * plain subjects, never subject sets. */
typedef struct zbar_subject_filter {
    const char *type;
    const char *id;
    const char *relation;
    bool non_wildcard;
} zbar_subject_filter;

/* Selects relationships; NULL or "" fields match anything. */
typedef struct zbar_filter {
    const char *resource_type;
    const char *resource_id;
    const char *relation;
    const zbar_subject_filter *subject;
} zbar_filter;

typedef enum zbar_op_kind {
    ZBAR_TOUCH,      /* write relationships, leaving existing ones */
    ZBAR_CREATE,     /* write relationships; fail if any exists */
    ZBAR_DELETE,     /* remove relationships; missing ones are ignored */
    ZBAR_REQUIRE,    /* fail unless filter matches before the write */
    ZBAR_FORBID,     /* fail if filter matches before the write */
    ZBAR_ENSURE,     /* fail unless filter matches after the write */
    ZBAR_ENSURE_NONE /* fail if filter matches after the write */
} zbar_op_kind;

/* One part of an atomic write: relationships (n of them) for the updates,
 * a filter for the conditions. */
typedef struct zbar_write_op {
    zbar_op_kind kind;
    const zbar_relationship *relationships;
    size_t n;
    const zbar_filter *filter;
} zbar_write_op;

typedef enum zbar_consistency {
    ZBAR_LATEST = 0, /* a recent revision; the default */
    ZBAR_AT_LEAST,   /* at least as fresh as the token */
    ZBAR_EXACT,      /* exactly the token's revision */
    ZBAR_FULL        /* the head */
} zbar_consistency;

/* Per call, all optional: how fresh a read must be (token for AT_LEAST and
 * EXACT), and a deadline in zbar_now_ms() terms, 0 for none, sooner than
 * the timeout. */
typedef struct zbar_call {
    zbar_consistency consistency;
    const char *token;
    int64_t deadline_ms;
} zbar_call;

/* Client options. */
typedef struct zbar_options {
    int64_t timeout_ms;       /* each request; default 10000 */
    int page_size;            /* each page of an iterator; default the server's maximum */
    int64_t retry_backoff_ms; /* the first retry's maximum wait; default 100, doubling to 2000 */
} zbar_options; /* zero takes the default; a negative value is invalid_argument */

/* What a server returns is read strictly: a field of the wrong JSON type,
 * or a count that isn't a whole number from 0 to INT32_MAX, makes the call
 * internal. A field the server left out is "", 0, false or no elements.
 * Strings are never NULL, except where NULL means something: a filter's
 * subject, and that subject's relation (NULL for any). */

/* How a check was decided: for an allowed check, the relationships that
 * grant access; for a denied one, where each path stopped. */
typedef struct zbar_explanation {
    const char *kind; /* permission, relation, union, intersection, exclusion, arrow, nil, ... */
    bool allowed;
    zbar_object object;
    const char *relation;
    const char *expr;
    const char *relationship; /* for relationship and wildcard nodes, as "document:readme#owner@user:alice" */
    const char *note;
    const struct zbar_explanation *children;
    size_t n_children;
    int32_t more; /* children not listed */
} zbar_explanation;

/* The expansion of a relation or permission: a relation is a leaf with its
 * stored subjects; a permission has one child, its expression; operators
 * have their operands; an arrow has one child per object it reaches. */
typedef struct zbar_tree {
    const char *kind; /* relation, permission, union, intersection, exclusion, arrow, nil or cycle */
    zbar_object object;
    const char *relation;
    const char *expr;
    const zbar_subject *subjects; /* relation is "" for a plain subject */
    size_t n_subjects;
    const struct zbar_tree *children;
    size_t n_children;
} zbar_tree;

/* One kind of stored relationship a schema change strands. */
typedef struct zbar_orphans {
    const char *reason;
    zbar_filter filter; /* the relationships of this kind; its subject is NULL when it has none */
    int32_t count;
    const zbar_relationship *sample; /* the first few, in key order */
    size_t n_sample;
} zbar_orphans;

typedef struct zbar_schema_result {
    zbar_token token; /* empty for a dry run */
    const char *const *warnings;
    size_t n_warnings;
    const zbar_orphans *orphans;
    size_t n_orphans;
    int64_t total_orphans; /* the counts' sum */
} zbar_schema_result;

typedef struct zbar_client zbar_client;
typedef struct zbar_iter zbar_iter;

/* The monotonic clock, in milliseconds, for zbar_call.deadline_ms. */
int64_t zbar_now_ms(void);

/* A client of the server at url (http or https, no query or fragment), with
 * key, or NULL for none. NULL, with err set, if url or key is bad (a key
 * read from a file may end in a newline: that is refused, never trimmed),
 * or libcurl lacks what the client needs. */
zbar_client *zbar_client_new(const char *url, const char *key, const zbar_options *opts, zbar_error *err);
void zbar_client_free(zbar_client *z);

zbar_code zbar_check(zbar_client *z, const zbar_call *call, const zbar_check_request *req, bool *allowed, zbar_error *err);
/* Answers n requests at one revision, into allowed[0..n). Fails if any fails. */
zbar_code zbar_check_all(zbar_client *z, const zbar_call *call, const zbar_check_request *reqs, size_t n, bool *allowed,
                         zbar_error *err);
/* *explanation is how the check was decided, the caller's to
 * zbar_explanation_free; NULL if the server sent none, or on an error. */
zbar_code zbar_explain(zbar_client *z, const zbar_call *call, const zbar_check_request *req, bool *allowed,
                       zbar_explanation **explanation, zbar_error *err);
void zbar_explanation_free(zbar_explanation *e);
zbar_code zbar_grant(zbar_client *z, const zbar_call *call, const zbar_relationship *rels, size_t n, zbar_token *tok,
                     zbar_error *err);
zbar_code zbar_revoke(zbar_client *z, const zbar_call *call, const zbar_relationship *rels, size_t n, zbar_token *tok,
                      zbar_error *err);
zbar_code zbar_write(zbar_client *z, const zbar_call *call, const zbar_write_op *ops, size_t n, zbar_token *tok,
                     zbar_error *err);
/* *tree is the expansion, the caller's to zbar_tree_free; NULL on an
 * error. */
zbar_code zbar_expand(zbar_client *z, const zbar_call *call, const char *type, const char *id, const char *relation,
                      zbar_tree **tree, zbar_error *err);
void zbar_tree_free(zbar_tree *t);
/* *schema is the caller's to zbar_free. */
zbar_code zbar_read_schema(zbar_client *z, const zbar_call *call, char **schema, zbar_token *tok, zbar_error *err);
/* *res is what the write did (or, for a dry run, would do), the caller's to
 * zbar_schema_result_free; NULL on an error. */
zbar_code zbar_write_schema(zbar_client *z, const zbar_call *call, const char *schema, bool force, bool dry_run,
                            zbar_schema_result **res, zbar_error *err);
void zbar_schema_result_free(zbar_schema_result *r);

/* Paged reads. Each item is text: a relationship
 * ("document:readme#owner@user:alice"), a resource id, or a subject
 * ("user:alice"; a last "user:*" means every other user too). Pages are
 * fetched as zbar_next goes; NULL only when out of memory. */
zbar_iter *zbar_read(zbar_client *z, const zbar_call *call, const zbar_filter *f);
zbar_iter *zbar_lookup(zbar_client *z, const zbar_call *call, const zbar_lookup_request *req);
zbar_iter *zbar_lookup_subjects(zbar_client *z, const zbar_call *call, const zbar_subjects_request *req);
/* The next item into *item, NULL at the end. After an error the iterator
 * ends, so a loop that goes on doesn't send the same page forever. */
zbar_code zbar_next(zbar_iter *it, const char **item, zbar_error *err);
/* The current item as a struct, so a caller needn't split the text: a
 * read's relationship, or a subject lookup's subject (id "*" for every
 * other subject of the type). NULL for another kind of iterator, or when
 * there is no current item. Valid as long as the item is. */
const zbar_relationship *zbar_item_relationship(const zbar_iter *it);
const zbar_subject *zbar_item_subject(const zbar_iter *it);
void zbar_iter_free(zbar_iter *it);

void zbar_free(void *p);

#ifdef __cplusplus
}
#endif

#endif
