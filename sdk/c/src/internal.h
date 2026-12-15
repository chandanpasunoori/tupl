/* What the tests and the fuzzer reach that callers don't. */
#ifndef TUPL_INTERNAL_H
#define TUPL_INTERNAL_H

#include "../third_party/cjson/cJSON.h"
#include "tupl.h"

/* Reads a reply as Connect does: its message into *out (the caller's to
 * cJSON_Delete), or the error it is. content_type, reason and request_id may
 * be NULL. */
tupl_code tupl__decode(long status, const char *content_type, const char *reason, const char *request_id,
                       const char *body, size_t len, cJSON **out, tupl_error *err);

/* Whether a libcurl with these features, at this version_num, can run a
 * client. */
bool tupl__usable(long features, unsigned version);

/* A reply from a transport that stands in for the network. */
typedef struct tupl__reply {
    long status;
    const char *content_type;
    const char *reason;
    const char *body;
    size_t len;
} tupl__reply;

/* Sends request to path; false if it failed after it may have been sent. */
typedef bool (*tupl__transport)(void *arg, const char *path, const char *request, tupl__reply *reply);

/* Replaces the network, for the fuzzer. */
void tupl__set_transport(tupl_client *z, tupl__transport t, void *arg);

/* Called with each libcurl handle before it runs, for tests to count
 * attempts or change how it connects. */
typedef void (*tupl__hook)(void *curl, void *arg);
void tupl__set_hook(tupl_client *z, tupl__hook hook, void *arg);

#endif
