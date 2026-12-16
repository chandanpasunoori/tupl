/* An app with a cJSON of its own, as many have, linked against libtupl.a.
 * If libtupl.a's cJSON kept its names, this one would replace it unseen,
 * or the link would fail with duplicate symbols. Its parser aborts, so a
 * tupl call that works shows tupl parsed with its own. */
#define _DARWIN_C_SOURCE

#include <stdio.h>
#include <stdlib.h>

#include "fakeserver.h"
#include "tupl.h"

typedef struct cJSON cJSON;
cJSON *cJSON_ParseWithLength(const char *value, size_t buffer_length);

cJSON *cJSON_ParseWithLength(const char *value, size_t buffer_length) {
    (void)value;
    (void)buffer_length;
    fprintf(stderr, "tupl called the app's cJSON\n");
    abort();
}

static void reply(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    (void)arg;
    r->body = "{\"result\":\"RESULT_HAS_PERMISSION\"}";
}

int main(void) {
    fakeserver *s = fs_start(reply, NULL);
    tupl_error err;
    tupl_client *z = tupl_client_new(fs_url(s), NULL, NULL, &err);
    tupl_check_request req = {{"document", "readme"}, "edit", {"user", "alice", NULL}, TUPL_LEGACY_NONE, TUPL_NO_CONTEXT};
    bool allowed = false;
    tupl_code c = z ? tupl_check(z, NULL, &req, &allowed, &err) : err.code;
    tupl_client_free(z);
    fs_stop(s);
    if (c != TUPL_OK || !allowed) {
        fprintf(stderr, "an app with its own cJSON: %s: %s\n", tupl_code_name(c), err.message);
        return 1;
    }
    printf("ok   an app with its own cJSON\n");
    return 0;
}
