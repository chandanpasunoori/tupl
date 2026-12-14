#define _DARWIN_C_SOURCE

#include "fakeserver.h"

#include <arpa/inet.h>
#include <netinet/in.h>
#include <poll.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/socket.h>
#include <unistd.h>

#define MAX_REQUESTS 4096
#define MAX_CONNS 1024

struct fakeserver {
    int listener;
    int stop[2]; /* a pipe: closing its write end stops every thread */
    char url[64];
    fs_handler handler;
    void *arg;
    pthread_t acceptor;
    pthread_mutex_t mu;
    fs_request *got[MAX_REQUESTS];
    int n;
    pthread_t conns[MAX_CONNS];
    int n_conns;
};

typedef struct conn {
    fakeserver *s;
    int fd;
    int id;
} conn;

/* Waits up to ms (forever for -1) for fd to be readable; false if the
 * server is stopping. */
static bool wait_readable(fakeserver *s, int fd, int ms) {
    struct pollfd p[2] = {{fd, POLLIN, 0}, {s->stop[0], POLLIN, 0}};
    int r = poll(p, 2, ms);
    return r > 0 && !(p[1].revents & (POLLIN | POLLHUP)) && (p[0].revents & (POLLIN | POLLHUP | POLLERR));
}

/* Waits ms (forever for -1); true if the server is stopping. */
static bool pause_ms(fakeserver *s, int ms) {
    struct pollfd p = {s->stop[0], POLLIN, 0};
    return poll(&p, 1, ms) > 0;
}

/* Reads one request; false at the end of the connection. */
static bool read_request(conn *c, fs_request *req) {
    char buf[8192] = "";
    size_t have = 0;
    char *end = NULL;
    while (!(end = strstr(buf, "\r\n\r\n"))) {
        if (have >= sizeof buf - 1 || !wait_readable(c->s, c->fd, -1)) {
            return false;
        }
        ssize_t r = read(c->fd, buf + have, sizeof buf - 1 - have);
        if (r <= 0) {
            return false;
        }
        have += (size_t)r;
        buf[have] = '\0';
    }
    char *line_end = strstr(buf, "\r\n");
    sscanf(buf, "%*s %255s", req->path);
    size_t hlen = (size_t)(end - line_end - 2);
    snprintf(req->headers, sizeof req->headers, "%.*s", (int)hlen, line_end + 2);
    size_t want = 0;
    for (char *h = line_end + 2; h < end; h = strstr(h, "\r\n") + 2) {
        if (strncasecmp(h, "Content-Length:", 15) == 0) {
            want = strtoul(h + 15, NULL, 10);
        }
    }
    req->body = malloc(want + 1);
    size_t got = have - (size_t)(end + 4 - buf);
    if (got > want) {
        got = want;
    }
    memcpy(req->body, end + 4, got);
    while (got < want) {
        if (!wait_readable(c->s, c->fd, -1)) {
            return false;
        }
        ssize_t r = read(c->fd, req->body + got, want - got);
        if (r <= 0) {
            return false;
        }
        got += (size_t)r;
    }
    req->body[want] = '\0';
    req->len = want;
    return true;
}

static void write_all(int fd, const char *p, size_t n) {
    while (n > 0) {
        ssize_t w = write(fd, p, n);
        if (w <= 0) {
            return;
        }
        p += w;
        n -= (size_t)w;
    }
}

static void *serve_conn(void *arg) {
    conn *c = arg;
    fakeserver *s = c->s;
    for (int on_conn = 1;; on_conn++) {
        fs_request *req = calloc(1, sizeof *req);
        if (!read_request(c, req)) {
            free(req->body);
            free(req);
            break;
        }
        req->conn = c->id;
        req->on_conn = on_conn;
        pthread_mutex_lock(&s->mu);
        req->n = s->n + 1;
        if (s->n < MAX_REQUESTS) {
            s->got[s->n++] = req;
        }
        pthread_mutex_unlock(&s->mu);
        fs_reply r = {200, "Content-Type: application/json\r\n", "{}", 0, 0, false, false, false, 0, false};
        s->handler(req, &r, s->arg);
        if (r.delay_ms > 0) {
            pause_ms(s, r.delay_ms);
        }
        if (r.hang) {
            pause_ms(s, -1);
            break;
        }
        if (r.hang_up) {
            break;
        }
        size_t len = r.len ? r.len : strlen(r.body ? r.body : "");
        char head[1024];
        int n = snprintf(head, sizeof head, "HTTP/1.1 %d X\r\nContent-Length: %zu\r\nConnection: %s\r\n%s\r\n", r.status, len,
                         r.keep_alive ? "keep-alive" : "close", r.headers ? r.headers : "");
        const char *body = r.body ? r.body : "";
        if (r.drip_ms > 0) {
            if (r.drip_body) {
                write_all(c->fd, head, (size_t)n);
            }
            const char *parts[2] = {r.drip_body ? "" : head, body};
            size_t lens[2] = {r.drip_body ? 0 : (size_t)n, len};
            bool stopping = false;
            for (int p = 0; p < 2 && !stopping; p++) {
                for (size_t i = 0; i < lens[p] && !stopping; i++) {
                    write_all(c->fd, parts[p] + i, 1);
                    stopping = pause_ms(s, r.drip_ms);
                }
            }
        } else {
            write_all(c->fd, head, (size_t)n);
            write_all(c->fd, body, len);
        }
        if (!r.keep_alive) {
            break;
        }
    }
    close(c->fd);
    free(c);
    return NULL;
}

static void *accept_loop(void *arg) {
    fakeserver *s = arg;
    while (wait_readable(s, s->listener, -1)) {
        int fd = accept(s->listener, NULL, NULL);
        if (fd < 0) {
            continue;
        }
        int one = 1;
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, sizeof one);
        conn *c = malloc(sizeof *c);
        c->s = s;
        c->fd = fd;
        pthread_mutex_lock(&s->mu);
        c->id = s->n_conns + 1;
        if (s->n_conns < MAX_CONNS && pthread_create(&s->conns[s->n_conns], NULL, serve_conn, c) == 0) {
            s->n_conns++;
        } else {
            close(fd);
            free(c);
        }
        pthread_mutex_unlock(&s->mu);
    }
    return NULL;
}

fakeserver *fs_start(fs_handler h, void *arg) {
    fakeserver *s = calloc(1, sizeof *s);
    s->handler = h;
    s->arg = arg;
    pthread_mutex_init(&s->mu, NULL);
    if (pipe(s->stop) != 0) {
        abort();
    }
    s->listener = socket(AF_INET, SOCK_STREAM, 0);
    struct sockaddr_in a = {0};
    a.sin_family = AF_INET;
    a.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    socklen_t alen = sizeof a;
    if (bind(s->listener, (struct sockaddr *)&a, sizeof a) != 0 || listen(s->listener, 128) != 0 ||
        getsockname(s->listener, (struct sockaddr *)&a, &alen) != 0) {
        abort();
    }
    snprintf(s->url, sizeof s->url, "http://127.0.0.1:%d", ntohs(a.sin_port));
    pthread_create(&s->acceptor, NULL, accept_loop, s);
    return s;
}

const char *fs_url(const fakeserver *s) {
    return s->url;
}

int fs_count(fakeserver *s) {
    pthread_mutex_lock(&s->mu);
    int n = s->n;
    pthread_mutex_unlock(&s->mu);
    return n;
}

int fs_connections(fakeserver *s) {
    pthread_mutex_lock(&s->mu);
    int n = s->n_conns;
    pthread_mutex_unlock(&s->mu);
    return n;
}

int fs_count_path(fakeserver *s, const char *suffix) {
    pthread_mutex_lock(&s->mu);
    int n = 0;
    for (int i = 0; i < s->n; i++) {
        size_t a = strlen(s->got[i]->path), b = strlen(suffix);
        n += a >= b && strcmp(s->got[i]->path + a - b, suffix) == 0;
    }
    pthread_mutex_unlock(&s->mu);
    return n;
}

char *fs_header(fakeserver *s, int i, const char *name) {
    char *out = NULL;
    pthread_mutex_lock(&s->mu);
    if (i < s->n) {
        size_t k = strlen(name);
        for (const char *h = s->got[i]->headers; *h;) {
            const char *e = strstr(h, "\r\n");
            size_t len = e ? (size_t)(e - h) : strlen(h);
            if (len > k && strncasecmp(h, name, k) == 0 && h[k] == ':') {
                const char *v = h + k + 1;
                while (*v == ' ') {
                    v++;
                }
                out = strndup(v, len - (size_t)(v - h));
                break;
            }
            h += len + (e ? 2 : 0);
        }
    }
    pthread_mutex_unlock(&s->mu);
    return out;
}

char *fs_path(fakeserver *s, int i) {
    pthread_mutex_lock(&s->mu);
    char *out = i < s->n ? strdup(s->got[i]->path) : NULL;
    pthread_mutex_unlock(&s->mu);
    return out;
}

char *fs_body(fakeserver *s, int i) {
    pthread_mutex_lock(&s->mu);
    char *out = i < s->n ? strdup(s->got[i]->body) : NULL;
    pthread_mutex_unlock(&s->mu);
    return out;
}

void fs_stop(fakeserver *s) {
    close(s->stop[1]);
    pthread_join(s->acceptor, NULL);
    for (int i = 0; i < s->n_conns; i++) {
        pthread_join(s->conns[i], NULL);
    }
    close(s->listener);
    close(s->stop[0]);
    for (int i = 0; i < s->n; i++) {
        free(s->got[i]->body);
        free(s->got[i]);
    }
    pthread_mutex_destroy(&s->mu);
    free(s);
}

int fs_closed_port(void) {
    int fd = socket(AF_INET, SOCK_STREAM, 0);
    struct sockaddr_in a = {0};
    a.sin_family = AF_INET;
    a.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    socklen_t alen = sizeof a;
    if (bind(fd, (struct sockaddr *)&a, sizeof a) != 0 || getsockname(fd, (struct sockaddr *)&a, &alen) != 0) {
        abort();
    }
    close(fd);
    return ntohs(a.sin_port);
}
