#define _DARWIN_C_SOURCE

#include "helper.h"

#include <dirent.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

extern char **environ;

static int by_name(const void *a, const void *b) {
    return strcmp(*(char *const *)a, *(char *const *)b);
}

bool test_server_start(test_server *s, const cJSON *c, char *why, size_t n) {
    memset(s, 0, sizeof *s);
    const char *helper = getenv("ZBAR_TESTSERVER");
    if (!helper || !*helper) {
        snprintf(why, n, "ZBAR_TESTSERVER isn't set");
        return false;
    }
    char *argv[64] = {(char *)helper, "--"};
    int argc = 2;
    const char *groups[] = {"server", "limits"};
    for (int g = 0; g < 2 && c; g++) {
        const cJSON *v;
        cJSON_ArrayForEach(v, cJSON_GetObjectItemCaseSensitive(c, groups[g])) {
            if (argc < 62) {
                char *flag = malloc(128);
                snprintf(flag, 128, "--%s=%lld", v->string, (long long)v->valuedouble);
                argv[argc++] = flag;
            }
        }
    }
    qsort(argv + 2, (size_t)argc - 2, sizeof argv[0], by_name);
    argv[argc] = NULL;
    int in[2], out[2];
    if (pipe(in) != 0 || pipe(out) != 0) {
        abort();
    }
    posix_spawn_file_actions_t fa;
    posix_spawn_file_actions_init(&fa);
    posix_spawn_file_actions_adddup2(&fa, in[0], 0);
    posix_spawn_file_actions_adddup2(&fa, out[1], 1);
    posix_spawn_file_actions_addclose(&fa, in[1]);
    posix_spawn_file_actions_addclose(&fa, out[0]);
    int e = posix_spawn(&s->pid, helper, &fa, NULL, argv, environ);
    posix_spawn_file_actions_destroy(&fa);
    for (int i = 2; i < argc; i++) {
        free(argv[i]);
    }
    close(in[0]);
    close(out[1]);
    s->in = in[1];
    if (e != 0) {
        close(out[0]);
        close(s->in);
        snprintf(why, n, "can't start %s", helper);
        return false;
    }
    char line[4096];
    size_t got = 0;
    while (got < sizeof line - 1 && read(out[0], line + got, 1) == 1 && line[got] != '\n') {
        got++;
    }
    line[got] = '\0';
    close(out[0]);
    cJSON *v = cJSON_Parse(line);
    const cJSON *url = cJSON_GetObjectItemCaseSensitive(v, "url");
    snprintf(s->url, sizeof s->url, "%s", cJSON_IsString(url) ? url->valuestring : "");
    s->keys = cJSON_DetachItemFromObject(v, "keys");
    cJSON_Delete(v);
    if (!s->url[0] || !s->keys) {
        snprintf(why, n, "the test server printed %s", line);
        char ignored[256];
        test_server_stop(s, ignored, sizeof ignored);
        return false;
    }
    return true;
}

bool test_server_start_text(test_server *s, const char *case_text, char *why, size_t n) {
    cJSON *c = case_text ? cJSON_Parse(case_text) : NULL;
    if (case_text && !c) {
        memset(s, 0, sizeof *s);
        snprintf(why, n, "the case isn't JSON");
        return false;
    }
    bool good = test_server_start(s, c, why, n);
    cJSON_Delete(c);
    return good;
}

bool test_server_stop(test_server *s, char *why, size_t n) {
    close(s->in);
    cJSON_Delete(s->keys);
    s->keys = NULL;
    int status = 0;
    for (int i = 0; i < 500; i++) {
        if (waitpid(s->pid, &status, WNOHANG) == s->pid) {
            if (!WIFEXITED(status) || WEXITSTATUS(status) != 0) {
                snprintf(why, n, "the test server exited with %d", status);
                return false;
            }
            return true;
        }
        usleep(20000);
    }
    kill(s->pid, SIGKILL);
    waitpid(s->pid, &status, 0);
    snprintf(why, n, "the test server didn't stop when its stdin closed");
    return false;
}

const char *test_server_key(const test_server *s, const char *scope) {
    if (strcmp(scope, "none") == 0) {
        return NULL;
    }
    const cJSON *k = cJSON_GetObjectItemCaseSensitive(s->keys, scope);
    return cJSON_IsString(k) ? k->valuestring : "";
}

char *test_slurp(const char *path) {
    FILE *f = fopen(path, "rb");
    if (!f) {
        return NULL;
    }
    fseek(f, 0, SEEK_END);
    long n = ftell(f);
    fseek(f, 0, SEEK_SET);
    char *s = malloc((size_t)n + 1);
    size_t got = fread(s, 1, (size_t)n, f);
    s[got] = '\0';
    fclose(f);
    return s;
}

int test_case_files(const char *dir, char **names, int most) {
    DIR *d = opendir(dir);
    if (!d) {
        return -1;
    }
    int n = 0;
    struct dirent *e;
    while ((e = readdir(d)) && n < most) {
        size_t len = strlen(e->d_name);
        if (len > 5 && strcmp(e->d_name + len - 5, ".json") == 0) {
            names[n++] = strdup(e->d_name);
        }
    }
    closedir(d);
    qsort(names, (size_t)n, sizeof names[0], by_name);
    return n;
}

bool test_example(const char *bin, const char *want, char *why, size_t n) {
    test_server srv;
    if (!test_server_start(&srv, NULL, why, n)) {
        return false;
    }
    setenv("ZBAR_URL", srv.url, 1);
    setenv("ZBAR_KEY", test_server_key(&srv, "admin"), 1);
    char cmd[1024];
    snprintf(cmd, sizeof cmd, "'%s'", bin);
    FILE *p = popen(cmd, "r");
    char got[4096];
    size_t len = p ? fread(got, 1, sizeof got - 1, p) : 0;
    got[len] = '\0';
    int status = p ? pclose(p) : -1;
    bool good = true;
    if (status != 0) {
        snprintf(why, n, "%s exited with %d", bin, status);
        good = false;
    } else if (strcmp(got, want) != 0) {
        snprintf(why, n, "%s printed\n%s\nwant\n%s", bin, got, want);
        good = false;
    }
    char stopped[256];
    if (!test_server_stop(&srv, stopped, sizeof stopped) && good) {
        snprintf(why, n, "%s", stopped);
        good = false;
    }
    return good;
}
