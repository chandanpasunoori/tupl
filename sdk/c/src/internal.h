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

/* An RFC 3339 time, as a reply's expiresAt, into microseconds since the
 * epoch. False unless it is YYYY-MM-DDTHH:MM:SS, with up to 9 fractional
 * digits (none past the sixth but 0), and Z or an offset ±HH:MM, naming a
 * real date and time after 1970 and before the year 10000. */
bool tupl__parse_time(const char *s, int64_t *us);

/* us (from 1 to the end of 9999) as RFC 3339 in UTC, as a request's
 * expiresAt: 2026-12-31T00:00:00Z, the fraction without trailing zeros. */
void tupl__format_time(int64_t us, char buf[32]);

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
