/* An HTTP/1.1 server on threads, for tests: it records each request and
 * answers as the test's handler says. */
#ifndef FAKESERVER_H
#define FAKESERVER_H

#include <stdbool.h>
#include <stddef.h>

typedef struct fs_request {
    char path[256];
    char headers[4096]; /* the header lines, as sent */
    char *body;
    size_t len;
    int n;       /* this request's number, from 1 */
    int conn;    /* its connection's number, from 1 */
    int on_conn; /* its number on that connection, from 1 */
} fs_request;

typedef struct fs_reply {
    int status;
    const char *headers; /* extra header lines, each ending in \r\n */
    const char *body;
    size_t len;          /* of body; 0 means strlen */
    int delay_ms;        /* before answering */
    bool hang;           /* never answer */
    bool hang_up;        /* close the connection without answering */
    bool keep_alive;     /* keep the connection for another request */
    int drip_ms;         /* send the reply a byte at a time, this far apart */
    bool drip_body;      /* drip only the body, after the headers at once */
} fs_reply;

typedef void (*fs_handler)(const fs_request *req, fs_reply *reply, void *arg);

typedef struct fakeserver fakeserver;

fakeserver *fs_start(fs_handler h, void *arg);
const char *fs_url(const fakeserver *s);
int fs_count(fakeserver *s);
int fs_connections(fakeserver *s);
/* How many requests went to a path ending in suffix. */
int fs_count_path(fakeserver *s, const char *suffix);
/* A header of request i (from 0), or NULL; the copy is the caller's. */
char *fs_header(fakeserver *s, int i, const char *name);
/* The path of request i (from 0), a copy that is the caller's. */
char *fs_path(fakeserver *s, int i);
/* The body of request i (from 0), a copy that is the caller's. */
char *fs_body(fakeserver *s, int i);
void fs_stop(fakeserver *s);

/* A port nothing listens on. */
int fs_closed_port(void);

#endif
