/* The SDK conformance cases (sdk/conformance/cases) against a real server.
 * See sdk/conformance/README.md. */
#define _DARWIN_C_SOURCE

#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "../src/internal.h"
#include "helper.h"

static int failures;
static char where[256];

static void failf(const char *fmt, ...) {
    failures++;
    va_list ap;
    va_start(ap, fmt);
    fprintf(stderr, "%s: ", where);
    vfprintf(stderr, fmt, ap);
    fputc('\n', stderr);
    va_end(ap);
}

/* Strings a step's structs point into, freed after the step. */
static char *arena[4096];
static size_t n_arena;

static char *keep(char *s) {
    if (n_arena == sizeof arena / sizeof arena[0]) {
        abort();
    }
    return arena[n_arena++] = s;
}

static void arena_free(void) {
    while (n_arena > 0) {
        free(arena[--n_arena]);
    }
}

static const char *str(const cJSON *o, const char *k) {
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(o, k);
    return cJSON_IsString(v) ? v->valuestring : "";
}

/* "document:readme": the first ':' splits. */
static tupl_object object(const char *s) {
    char *c = keep(strdup(s));
    char *colon = strchr(c, ':');
    if (!colon) {
        failf("%s has no ':'", s);
        return (tupl_object){"", ""};
    }
    *colon = '\0';
    return (tupl_object){c, colon + 1};
}

/* "team:eng#member": then '#', which ids never hold. */
static tupl_subject subject(const char *s) {
    tupl_object o = object(s);
    char *h = strchr(o.id, '#');
    if (h) {
        *h = '\0';
    }
    return (tupl_subject){o.type, o.id, h ? h + 1 : NULL};
}

/* "document:readme#owner@user:alice": '@' may be in a subject id, but not
 * before the relation ends. Then, in either order, it may have a caveat,
 * [name] or [name:<JSON object>], and [expiration:<RFC 3339 time>]; '['
 * ends the subject, as ids never hold one. */
static tupl_relationship relationship(const char *s) {
    char *c = keep(strdup(s));
    char *h = strchr(c, '#');
    char *at = h ? strchr(h, '@') : NULL;
    if (!at) {
        failf("%s isn't a relationship", s);
        return (tupl_relationship){{"", ""}, "", {"", "", NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT};
    }
    *h = '\0';
    *at = '\0';
    tupl_relationship r = {object(c), h + 1, {"", "", NULL}, TUPL_NO_EXPIRATION, TUPL_NO_CAVEAT};
    char *p = strchr(at + 1, '[');
    char *suffixes = p ? keep(strdup(p)) : NULL;
    if (p) {
        *p = '\0';
    }
    r.subject = subject(at + 1);
    for (p = suffixes; p && *p;) {
        size_t n = strcspn(p + 1, ":]");
        if (*p != '[' || !p[1 + n]) {
            failf("%s: a suffix isn't [name] or [name:value]", s);
            break;
        }
        char *name = p + 1, *value = NULL;
        bool has_value = name[n] == ':';
        name[n] = '\0';
        p = name + n + 1;
        if (has_value && strcmp(name, "expiration") != 0 && *p == '{') {
            /* A JSON object, which may hold brackets: cJSON finds its end. */
            const char *end = p;
            cJSON *o = cJSON_ParseWithOpts(p, &end, false);
            cJSON_Delete(o);
            if (!o || *end != ']') {
                failf("%s: the caveat's context isn't a JSON object and then ]", s);
                break;
            }
            value = p;
            p = (char *)end;
        } else if (has_value) {
            value = p;
            p = strchr(p, ']');
            if (!p) {
                failf("%s: [%s: has no ]", s, name);
                break;
            }
        } else {
            p--; /* at the ] */
        }
        *p++ = '\0';
        if (strcmp(name, "expiration") == 0) {
            if (!value || !tupl__parse_time(value, &r.expires_us)) {
                failf("%s: %s isn't an RFC 3339 time", s, value ? value : "(none)");
            }
        } else {
            r.caveat = (tupl_caveat){name, value};
        }
    }
    return r;
}

static tupl_relationship *relationships(const cJSON *a, size_t *n) {
    *n = (size_t)cJSON_GetArraySize(a);
    tupl_relationship *rs = (tupl_relationship *)keep(calloc(*n + 1, sizeof *rs));
    size_t i = 0;
    const cJSON *v;
    cJSON_ArrayForEach(v, a) {
        rs[i++] = relationship(v->valuestring);
    }
    return rs;
}

static tupl_filter *filter(const cJSON *f) {
    tupl_filter *out = (tupl_filter *)keep(calloc(1, sizeof *out));
    out->resource_type = str(f, "resource_type");
    out->resource_id = str(f, "resource_id");
    out->relation = str(f, "relation");
    const cJSON *s = cJSON_GetObjectItemCaseSensitive(f, "subject");
    if (s) {
        tupl_subject_filter *sf = (tupl_subject_filter *)keep(calloc(1, sizeof *sf));
        sf->type = str(s, "type");
        sf->id = str(s, "id");
        const cJSON *rel = cJSON_GetObjectItemCaseSensitive(s, "relation");
        sf->relation = cJSON_IsString(rel) ? rel->valuestring : NULL;
        sf->non_wildcard = cJSON_IsTrue(cJSON_GetObjectItemCaseSensitive(s, "non_wildcard"));
        out->subject = sf;
    }
    return out;
}

/* A step's context, as the text the SDK takes; NULL when it has none. */
static const char *context_of(const cJSON *o) {
    const cJSON *v = cJSON_GetObjectItemCaseSensitive(o, "context");
    if (!v) {
        return TUPL_NO_CONTEXT;
    }
    if (!cJSON_IsObject(v)) {
        failf("context isn't an object");
    }
    char *text = cJSON_PrintUnformatted(v);
    char *out = keep(strdup(text ? text : ""));
    cJSON_free(text);
    return out;
}

static tupl_check_request check_of(const cJSON *o) {
    tupl_object r = object(str(o, "resource"));
    const cJSON *l = cJSON_GetObjectItemCaseSensitive(o, "legacy_allowed");
    if (l && !cJSON_IsBool(l)) {
        failf("legacy_allowed isn't a bool");
    }
    tupl_legacy legacy = !l ? TUPL_LEGACY_NONE : cJSON_IsTrue(l) ? TUPL_LEGACY_ALLOWED : TUPL_LEGACY_DENIED;
    return (tupl_check_request){r, str(o, "permission"), subject(str(o, "subject")), legacy, context_of(o)};
}

/* Ops. Each returns what the call gave, as JSON (NULL for nothing). */

static void walk_explanation(const tupl_explanation *e, cJSON *found) {
    if (*e->relationship) {
        cJSON_AddItemToArray(found, cJSON_CreateString(e->relationship));
    }
    for (size_t i = 0; i < e->n_children; i++) {
        walk_explanation(&e->children[i], found);
    }
}

static void walk_tree(const tupl_tree *t, cJSON *found) {
    for (size_t i = 0; i < t->n_subjects; i++) {
        const tupl_subject *s = &t->subjects[i];
        char buf[512];
        snprintf(buf, sizeof buf, "%s:%s%s%s", s->type, s->id, *s->relation ? "#" : "", s->relation);
        bool seen = false;
        const cJSON *f;
        cJSON_ArrayForEach(f, found) {
            seen |= strcmp(f->valuestring, buf) == 0;
        }
        if (!seen) {
            cJSON_AddItemToArray(found, cJSON_CreateString(buf));
        }
    }
    for (size_t i = 0; i < t->n_children; i++) {
        walk_tree(&t->children[i], found);
    }
}

static int by_string(const void *a, const void *b) {
    return strcmp((*(cJSON *const *)a)->valuestring, (*(cJSON *const *)b)->valuestring);
}

static cJSON *sorted(cJSON *a) {
    int n = cJSON_GetArraySize(a);
    cJSON **items = calloc((size_t)n + 1, sizeof *items);
    for (int i = 0; i < n; i++) {
        items[i] = cJSON_Duplicate(cJSON_GetArrayItem(a, i), true);
    }
    qsort(items, (size_t)n, sizeof *items, by_string);
    cJSON *out = cJSON_CreateArray();
    for (int i = 0; i < n; i++) {
        cJSON_AddItemToArray(out, items[i]);
    }
    free(items);
    cJSON_Delete(a);
    return out;
}

static tupl_code drain(tupl_iter *it, cJSON **got, tupl_error *err) {
    *got = cJSON_CreateArray();
    const char *item;
    tupl_code c;
    while ((c = tupl_next(it, &item, err)) == TUPL_OK && item) {
        cJSON_AddItemToArray(*got, cJSON_CreateString(item));
    }
    tupl_iter_free(it);
    if (c != TUPL_OK) {
        cJSON_Delete(*got);
        *got = NULL;
    }
    return c;
}

static tupl_code call(tupl_client *z, const tupl_call *k, const cJSON *s, cJSON **got, tupl_token *tok, tupl_error *err) {
    const char *op = str(s, "op");
    *got = NULL;
    tok->s[0] = '\0';
    tupl_code c;
    if (strcmp(op, "check") == 0) {
        /* tupl_decide, so that false is a denial and a conditional answer
         * is "conditional", with what it lacks. */
        tupl_check_request r = check_of(s);
        tupl_decision *d;
        if ((c = tupl_decide(z, k, &r, &d, err)) == TUPL_OK) {
            const cJSON *want = cJSON_GetObjectItemCaseSensitive(s, "missing");
            if (d->result == TUPL_CONDITIONAL && want) {
                cJSON *missing = cJSON_CreateArray();
                for (size_t i = 0; i < d->n_missing; i++) {
                    cJSON_AddItemToArray(missing, cJSON_CreateString(d->missing[i]));
                }
                if (!cJSON_Compare(missing, want, true)) {
                    char *g = cJSON_PrintUnformatted(missing), *w = cJSON_PrintUnformatted(want);
                    failf("conditional, lacking %s; want it to lack %s", g, w);
                    cJSON_free(g);
                    cJSON_free(w);
                }
                cJSON_Delete(missing);
            }
            *got = d->result == TUPL_CONDITIONAL ? cJSON_CreateString("conditional") : cJSON_CreateBool(d->result == TUPL_ALLOWED);
            tupl_decision_free(d);
        }
    } else if (strcmp(op, "check_all") == 0) {
        const cJSON *cs = cJSON_GetObjectItemCaseSensitive(s, "checks");
        size_t n = (size_t)cJSON_GetArraySize(cs), i = 0;
        tupl_check_request *rs = (tupl_check_request *)keep(calloc(n + 1, sizeof *rs));
        bool *allowed = (bool *)keep(calloc(n + 1, sizeof *allowed));
        const cJSON *v;
        cJSON_ArrayForEach(v, cs) {
            rs[i++] = check_of(v);
        }
        if ((c = tupl_check_all(z, k, rs, n, allowed, err)) == TUPL_OK) {
            *got = cJSON_CreateArray();
            for (i = 0; i < n; i++) {
                cJSON_AddItemToArray(*got, cJSON_CreateBool(allowed[i]));
            }
        }
    } else if (strcmp(op, "explain") == 0) {
        tupl_check_request r = check_of(s);
        bool allowed;
        tupl_explanation *e = NULL;
        if ((c = tupl_explain(z, k, &r, &allowed, &e, err)) == TUPL_OK) {
            *got = cJSON_CreateBool(allowed);
            cJSON *found = cJSON_CreateArray();
            if (e) {
                walk_explanation(e, found);
            }
            const cJSON *want;
            cJSON_ArrayForEach(want, cJSON_GetObjectItemCaseSensitive(s, "relationships")) {
                bool seen = false;
                const cJSON *f;
                cJSON_ArrayForEach(f, found) {
                    seen |= strcmp(f->valuestring, want->valuestring) == 0;
                }
                if (!seen) {
                    char *shown = cJSON_PrintUnformatted(found);
                    failf("the explanation doesn't show %s; it shows %s", want->valuestring, shown);
                    cJSON_free(shown);
                }
            }
            cJSON_Delete(found);
            tupl_explanation_free(e);
        }
    } else if (strcmp(op, "grant") == 0 || strcmp(op, "revoke") == 0) {
        size_t n;
        tupl_relationship *rs = relationships(cJSON_GetObjectItemCaseSensitive(s, "relationships"), &n);
        c = op[0] == 'g' ? tupl_grant(z, k, rs, n, tok, err) : tupl_revoke(z, k, rs, n, tok, err);
    } else if (strcmp(op, "write") == 0) {
        tupl_write_op ops[64];
        size_t n = 0;
        const char *updates[] = {"touch", "create", "delete"};
        const tupl_op_kind ukinds[] = {TUPL_TOUCH, TUPL_CREATE, TUPL_DELETE};
        for (int i = 0; i < 3; i++) {
            const cJSON *a = cJSON_GetObjectItemCaseSensitive(s, updates[i]);
            if (cJSON_GetArraySize(a) > 0) {
                size_t m;
                tupl_relationship *rs = relationships(a, &m);
                ops[n++] = (tupl_write_op){ukinds[i], rs, m, NULL};
            }
        }
        const char *conds[] = {"require", "forbid", "ensure", "ensure_none"};
        const tupl_op_kind ckinds[] = {TUPL_REQUIRE, TUPL_FORBID, TUPL_ENSURE, TUPL_ENSURE_NONE};
        for (int i = 0; i < 4; i++) {
            const cJSON *f;
            cJSON_ArrayForEach(f, cJSON_GetObjectItemCaseSensitive(s, conds[i])) {
                if (n < 64) {
                    ops[n++] = (tupl_write_op){ckinds[i], NULL, 0, filter(f)};
                }
            }
        }
        c = tupl_write(z, k, ops, n, tok, err);
    } else if (strcmp(op, "read") == 0) {
        c = drain(tupl_read(z, k, filter(cJSON_GetObjectItemCaseSensitive(s, "filter"))), got, err);
    } else if (strcmp(op, "lookup") == 0) {
        tupl_lookup_request r = {str(s, "resource_type"), str(s, "permission"), subject(str(s, "subject")), context_of(s)};
        c = drain(tupl_lookup(z, k, &r), got, err);
    } else if (strcmp(op, "lookup_subjects") == 0) {
        tupl_subjects_request r = {object(str(s, "resource")), str(s, "permission"), str(s, "subject_type"), context_of(s)};
        c = drain(tupl_lookup_subjects(z, k, &r), got, err);
    } else if (strcmp(op, "expand") == 0) {
        tupl_object r = object(str(s, "resource"));
        tupl_tree *tree = NULL;
        if ((c = tupl_expand(z, k, r.type, r.id, str(s, "relation"), &tree, err)) == TUPL_OK) {
            cJSON *found = cJSON_CreateArray();
            walk_tree(tree, found);
            *got = sorted(found);
            tupl_tree_free(tree);
        }
    } else if (strcmp(op, "read_schema") == 0) {
        char *schema = NULL;
        if ((c = tupl_read_schema(z, k, &schema, tok, err)) == TUPL_OK) {
            *got = cJSON_CreateString(schema);
            tupl_free(schema);
        }
    } else if (strcmp(op, "write_schema") == 0) {
        tupl_schema_result *r;
        if ((c = tupl_write_schema(z, k, str(s, "schema"), cJSON_IsTrue(cJSON_GetObjectItemCaseSensitive(s, "force")),
                                   cJSON_IsTrue(cJSON_GetObjectItemCaseSensitive(s, "dry_run")), &r, err)) == TUPL_OK) {
            *got = cJSON_CreateObject();
            cJSON_AddNumberToObject(*got, "orphans", (double)r->total_orphans);
            cJSON_AddNumberToObject(*got, "warnings", (double)r->n_warnings);
            *tok = r->token;
            tupl_schema_result_free(r);
        }
    } else {
        failf("unknown op %s", op);
        c = TUPL_INTERNAL;
    }
    return c;
}

static tupl_client *client(const test_server *srv, const char *key, int page_size) {
    const char *k = test_server_key(srv, key);
    tupl_options o = {0, page_size, 0};
    tupl_error err;
    tupl_client *z = tupl_client_new(srv->url, k, &o, &err);
    if (!z) {
        failf("no client: %s", err.message);
    }
    return z;
}

static int steps_run;

static void run(const char *file, const cJSON *c, const test_server *srv) {
    cJSON *tokens = cJSON_CreateObject();
    tupl_client *admin = client(srv, "admin", 0);
    const char *schema = str(c, "schema");
    tupl_error err;
    snprintf(where, sizeof where, "%s setup", file);
    if (*schema) {
        tupl_schema_result *r;
        if (tupl_write_schema(admin, NULL, schema, false, false, &r, &err) != TUPL_OK) {
            failf("write_schema: %s", err.message);
        } else {
            cJSON_AddStringToObject(tokens, "schema", r->token.s);
            tupl_schema_result_free(r);
        }
    }
    const cJSON *setup = cJSON_GetObjectItemCaseSensitive(c, "relationships");
    if (cJSON_GetArraySize(setup) > 0) {
        size_t n;
        tupl_relationship *rs = relationships(setup, &n);
        tupl_token tok;
        if (tupl_grant(admin, NULL, rs, n, &tok, &err) != TUPL_OK) {
            failf("grant: %s", err.message);
        }
        cJSON_AddStringToObject(tokens, "setup", tok.s);
        arena_free();
    }
    tupl_client_free(admin);

    int i = 0;
    const cJSON *s;
    cJSON_ArrayForEach(s, cJSON_GetObjectItemCaseSensitive(c, "steps")) {
        snprintf(where, sizeof where, "%s step %d (%s)", file, i++, str(s, "op"));
        const char *key = *str(s, "key") ? str(s, "key") : "admin";
        const cJSON *ps = cJSON_GetObjectItemCaseSensitive(s, "page_size");
        tupl_client *z = client(srv, key, ps ? (int)ps->valuedouble : 0);
        if (!z) {
            continue;
        }
        char mode[32] = "";
        const char *cons = str(s, "consistency");
        const char *colon = strchr(cons, ':');
        snprintf(mode, sizeof mode, "%.*s", (int)(colon ? (size_t)(colon - cons) : strlen(cons)), cons);
        const char *token = colon ? colon + 1 : NULL;
        if (token && token[0] == '$') {
            const cJSON *t = cJSON_GetObjectItemCaseSensitive(tokens, token + 1);
            if (!cJSON_IsString(t)) {
                failf("no token %s", token);
            }
            token = cJSON_IsString(t) ? t->valuestring : "";
        }
        tupl_call k = {TUPL_FULL, token, 0};
        if (strcmp(mode, "latest") == 0) {
            k.consistency = TUPL_LATEST;
        } else if (strcmp(mode, "at_least") == 0) {
            k.consistency = TUPL_AT_LEAST;
        } else if (strcmp(mode, "exact") == 0) {
            k.consistency = TUPL_EXACT;
        } else if (*mode && strcmp(mode, "full") != 0) {
            failf("unknown consistency %s", mode);
        }
        if (cJSON_IsTrue(cJSON_GetObjectItemCaseSensitive(s, "expired_deadline"))) {
            k.deadline_ms = tupl_now_ms() - 1;
        }
        cJSON *got;
        tupl_token tok;
        tupl_code code;
        if (strcmp(str(s, "op"), "compared") == 0) {
            char why[512];
            char *text = test_compared(srv, why, sizeof why);
            if (!text) {
                failf("%s", why);
            }
            got = text ? cJSON_Parse(text) : NULL;
            free(text);
            tok.s[0] = '\0';
            code = TUPL_OK;
        } else {
            code = call(z, &k, s, &got, &tok, &err);
        }
        const char *want_error = str(s, "error");
        if (code != TUPL_OK) {
            if (!*want_error) {
                failf("%s: %s", tupl_code_name(code), err.message);
            } else if (strcmp(tupl_code_name(code), want_error) != 0) {
                failf("got %s (%s), want %s", tupl_code_name(code), err.message, want_error);
            } else if (*str(s, "reason") && strcmp(err.reason, str(s, "reason")) != 0) {
                failf("got reason %s (%s), want %s", err.reason, err.message, str(s, "reason"));
            }
        } else if (*want_error) {
            failf("succeeded; want %s", want_error);
        } else {
            if (*str(s, "save")) {
                cJSON_AddStringToObject(tokens, str(s, "save"), tok.s);
            }
            cJSON *want = cJSON_Duplicate(cJSON_GetObjectItemCaseSensitive(s, "want"), true);
            if (!want && strcmp(str(s, "op"), "read_schema") == 0) {
                want = cJSON_CreateString(schema);
            }
            if (want && !(got && cJSON_Compare(got, want, true))) {
                char *g = got ? cJSON_PrintUnformatted(got) : NULL, *w = cJSON_PrintUnformatted(want);
                failf("got %s, want %s", g ? g : "nothing", w);
                cJSON_free(g);
                cJSON_free(w);
            }
            cJSON_Delete(want);
        }
        cJSON_Delete(got);
        tupl_client_free(z);
        arena_free();
        steps_run++;
    }
    cJSON_Delete(tokens);
}

int main(int argc, char **argv) {
    char why[4096];
    if (argc == 3 && strcmp(argv[1], "--quickstart") == 0) {
        bool good = test_example(argv[2], TEST_QUICKSTART_OUTPUT, why, sizeof why);
        printf("%s %s\n", good ? "ok  " : "FAIL", argv[2]);
        if (!good) {
            fprintf(stderr, "%s\n", why);
        }
        return good ? 0 : 1;
    }
    if (argc != 2) {
        fprintf(stderr, "usage: conformance_test <cases dir> | --quickstart <binary>\n");
        return 2;
    }
    char *names[256];
    int n = test_case_files(argv[1], names, 256);
    if (n < 0) {
        fprintf(stderr, "can't open %s\n", argv[1]);
        return 1;
    }
    int ran = 0, cases = 0;
    for (int i = 0; i < n; i++) {
        char path[1024];
        snprintf(path, sizeof path, "%s/%s", argv[1], names[i]);
        char *text = test_slurp(path);
        cJSON *c = text ? cJSON_Parse(text) : NULL;
        snprintf(where, sizeof where, "%s", names[i]);
        if (!c) {
            failf("can't read the case");
        } else if (cJSON_GetObjectItemCaseSensitive(cJSON_GetObjectItemCaseSensitive(c, "skip"), "remote")) {
            printf("skip %s\n", names[i]);
        } else {
            cases++;
            int before = failures;
            test_server srv;
            if (!test_server_start(&srv, c, why, sizeof why)) {
                failf("%s", why);
            } else {
                run(names[i], c, &srv);
                if (!test_server_stop(&srv, why, sizeof why)) {
                    failf("%s", why);
                }
                ran++;
            }
            printf("%s %s\n", failures == before ? "ok  " : "FAIL", names[i]);
        }
        cJSON_Delete(c);
        free(text);
        free(names[i]);
    }
    if (n == 0 || ran != cases) {
        fprintf(stderr, "%d of %d cases ran\n", ran, cases);
        failures++;
    }
    printf("%d cases, %d steps, %d failures\n", ran, steps_run, failures);
    return failures ? 1 : 0;
}
