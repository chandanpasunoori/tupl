/* What the tests and the fuzzer reach that callers don't. */
#ifndef ZBAR_INTERNAL_H
#define ZBAR_INTERNAL_H

#include "../third_party/cjson/cJSON.h"
#include "zbar.h"

/* Reads a reply as Connect does: its message into *out (the caller's to
 * cJSON_Delete), or the error it is. content_type, reason and request_id may
 * be NULL. */
zbar_code zbar__decode(long status, const char *content_type, const char *reason, const char *request_id,
                       const char *body, size_t len, cJSON **out, zbar_error *err);

/* Whether a libcurl with these features, at this version_num, can run a
 * client. */
bool zbar__usable(long features, unsigned version);

/* A reply from a transport that stands in for the network. */
typedef struct zbar__reply {
    long status;
    const char *content_type;
    const char *reason;
    const char *body;
    size_t len;
} zbar__reply;

/* Sends request to path; false if it failed after it may have been sent. */
typedef bool (*zbar__transport)(void *arg, const char *path, const char *request, zbar__reply *reply);

/* Replaces the network, for the fuzzer. */
void zbar__set_transport(zbar_client *z, zbar__transport t, void *arg);

/* Called with each libcurl handle before it runs, for tests to count
 * attempts or change how it connects. */
typedef void (*zbar__hook)(void *curl, void *arg);
void zbar__set_hook(zbar_client *z, zbar__hook hook, void *arg);

#endif
