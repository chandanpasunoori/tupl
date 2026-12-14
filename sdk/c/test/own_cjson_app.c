/* An app with a cJSON of its own, as many have, linked against libzbar.a.
 * If libzbar.a's cJSON kept its names, this one would replace it unseen,
 * or the link would fail with duplicate symbols. Its parser aborts, so a
 * zbar call that works shows zbar parsed with its own. */
#define _DARWIN_C_SOURCE

#include <stdio.h>
#include <stdlib.h>

#include "fakeserver.h"
#include "zbar.h"

typedef struct cJSON cJSON;
cJSON *cJSON_ParseWithLength(const char *value, size_t buffer_length);

cJSON *cJSON_ParseWithLength(const char *value, size_t buffer_length) {
    (void)value;
    (void)buffer_length;
    fprintf(stderr, "zbar called the app's cJSON\n");
    abort();
}

static void reply(const fs_request *req, fs_reply *r, void *arg) {
    (void)req;
    (void)arg;
    r->body = "{\"result\":\"RESULT_HAS_PERMISSION\"}";
}

int main(void) {
    fakeserver *s = fs_start(reply, NULL);
    zbar_error err;
    zbar_client *z = zbar_client_new(fs_url(s), NULL, NULL, &err);
    zbar_check_request req = {{"document", "readme"}, "edit", {"user", "alice", NULL}};
    bool allowed = false;
    zbar_code c = z ? zbar_check(z, NULL, &req, &allowed, &err) : err.code;
    zbar_client_free(z);
    fs_stop(s);
    if (c != ZBAR_OK || !allowed) {
        fprintf(stderr, "an app with its own cJSON: %s: %s\n", zbar_code_name(c), err.message);
        return 1;
    }
    printf("ok   an app with its own cJSON\n");
    return 0;
}
