/* The conformance test server (sdk/conformance/testserver) and the shared
 * cases, for the C and C++ runners. */
#ifndef TUPL_TEST_HELPER_H
#define TUPL_TEST_HELPER_H

#include <stdbool.h>
#include <stddef.h>
#include <sys/types.h>

#include "../third_party/cjson/cJSON.h"

#ifdef __cplusplus
extern "C" {
#endif

/* What every quickstart prints, in every language. */
#define TEST_QUICKSTART_OUTPUT                                                                                                 \
    "alice can edit readme: true\nbob can edit readme: false\ncarol can edit readme: false\nbob can view document:readme\n"

typedef struct test_server {
    pid_t pid;
    int in;
    char url[128];
    char admin[128]; /* the admin listener, which serves /metrics */
    cJSON *keys;
} test_server;

/* Starts $TUPL_TESTSERVER with a case's server and limits entries as flags
 * (c may be NULL); false, with why, if it can't. */
bool test_server_start(test_server *s, const cJSON *c, char *why, size_t n);
/* The same, from a case's JSON text (NULL for none), for a runner that
 * doesn't read cases with cJSON. */
bool test_server_start_text(test_server *s, const char *case_text, char *why, size_t n);
/* Closes its stdin, its signal to stop, and checks it exits 0 within 10s;
 * false, with why, if not. */
bool test_server_stop(test_server *s, char *why, size_t n);
/* The key of a scope (admin, write, read, check, unknown), or NULL for
 * "none". */
const char *test_server_key(const test_server *s, const char *scope);
/* The compared op: the server's tupl_compared_checks_total from /metrics,
 * summed by outcome over its other labels, as a JSON object of outcome to
 * count without the outcomes at zero, such as {"agree":2}. The text is the
 * caller's to free; NULL, with why, if it can't be read. */
char *test_compared(const test_server *s, char *why, size_t n);

/* A file's contents, the caller's to free; NULL if it can't be read. */
char *test_slurp(const char *path);
/* The *.json files in dir, sorted, into names (the caller frees each); their
 * number, or -1 if dir can't be read. */
int test_case_files(const char *dir, char **names, int most);
/* Runs bin against a fresh server, with TUPL_URL and TUPL_KEY (admin), and
 * checks it exits 0 printing want; false, with why, if not. */
bool test_example(const char *bin, const char *want, char *why, size_t n);

#ifdef __cplusplus
}
#endif

#endif
