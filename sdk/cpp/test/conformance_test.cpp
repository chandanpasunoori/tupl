// The SDK conformance cases (sdk/conformance/cases) against a real server,
// through the C++ API. See sdk/conformance/README.md.
#include <algorithm>
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <map>
#include <set>
#include <string>
#include <vector>

#include "tupl.hpp"

extern "C" {
#include "../../c/test/helper.h"
// The C client's parser of RFC 3339 times, from sdk/c/src/internal.h (which
// needs C's include path).
bool tupl__parse_time(const char* s, int64_t* us);
}

using namespace std::chrono_literals;

static int failures;
static std::string where;

static void fail(const std::string& m) {
    failures++;
    std::fprintf(stderr, "%s: %s\n", where.c_str(), m.c_str());
}

static std::string str(const cJSON* o, const char* k) {
    const cJSON* v = cJSON_GetObjectItemCaseSensitive(o, k);
    return cJSON_IsString(v) ? v->valuestring : "";
}

static bool flag(const cJSON* o, const char* k) {
    return cJSON_IsTrue(cJSON_GetObjectItemCaseSensitive(o, k));
}

// "document:readme": the first ':' splits.
static tupl::Object object(const std::string& s) {
    size_t c = s.find(':');
    return {s.substr(0, c), c == std::string::npos ? "" : s.substr(c + 1)};
}

// "team:eng#member": then '#', which ids never hold.
static tupl::Subject subject(const std::string& s) {
    tupl::Object o = object(s);
    size_t h = o.id.find('#');
    return {o.type, o.id.substr(0, h), h == std::string::npos ? "" : o.id.substr(h + 1)};
}

// "document:readme#owner@user:alice": '@' may be in a subject id, but not
// before the relation ends. Then, in either order, it may have a caveat,
// [name] or [name:<JSON object>], and [expiration:<RFC 3339 time>]; '['
// ends the subject, as ids never hold one.
static tupl::Relationship relationship(const std::string& s) {
    size_t h = s.find('#');
    size_t at = s.find('@', h);
    size_t end = s.find('[', at);
    tupl::Relationship out{object(s.substr(0, h)), s.substr(h + 1, at - h - 1), subject(s.substr(at + 1, end - at - 1))};
    for (size_t p = end; p != std::string::npos && p < s.size();) {
        size_t n = s.find_first_of(":]", p + 1);
        if (s[p] != '[' || n == std::string::npos) {
            fail(s + ": a suffix isn't [name] or [name:value]");
            break;
        }
        std::string name = s.substr(p + 1, n - p - 1), value;
        p = n + 1;
        if (s[n] == ':') {
            size_t close = s.find(']', p);
            if (name != "expiration" && p < s.size() && s[p] == '{') {
                // A JSON object, which may hold brackets: cJSON finds its end.
                const char* start = s.c_str() + p;
                const char* stop = start;
                cJSON* o = cJSON_ParseWithOpts(start, &stop, false);
                cJSON_Delete(o);
                close = o && *stop == ']' ? p + static_cast<size_t>(stop - start) : std::string::npos;
            }
            if (close == std::string::npos) {
                fail(s + ": [" + name + ": has no ], or its context isn't a JSON object");
                break;
            }
            value = s.substr(p, close - p);
            p = close + 1;
        }
        if (name == "expiration") {
            int64_t us = 0;
            if (!tupl__parse_time(value.c_str(), &us)) {
                fail(s + ": " + value + " isn't an RFC 3339 time");
            }
            out.expires_at = tupl::Expiration(std::chrono::microseconds(us));
        } else {
            out = out.caveated(name, value);
        }
    }
    return out;
}

static std::vector<tupl::Relationship> relationships(const cJSON* a) {
    std::vector<tupl::Relationship> out;
    const cJSON* v;
    cJSON_ArrayForEach(v, a) {
        out.push_back(relationship(v->valuestring));
    }
    return out;
}

static tupl::Filter filter(const cJSON* f) {
    tupl::Filter out{str(f, "resource_type"), str(f, "resource_id"), str(f, "relation"), std::nullopt};
    if (const cJSON* s = cJSON_GetObjectItemCaseSensitive(f, "subject")) {
        const cJSON* rel = cJSON_GetObjectItemCaseSensitive(s, "relation");
        out.subject = tupl::SubjectFilter{str(s, "type"), str(s, "id"),
                                          cJSON_IsString(rel) ? std::optional<std::string>(rel->valuestring) : std::nullopt,
                                          flag(s, "non_wildcard")};
    }
    return out;
}

// A step's context, as the text the SDK takes; empty when it has none.
static std::string context_of(const cJSON* o) {
    const cJSON* v = cJSON_GetObjectItemCaseSensitive(o, "context");
    if (!v) {
        return "";
    }
    if (!cJSON_IsObject(v)) {
        fail("context isn't an object");
    }
    char* text = cJSON_PrintUnformatted(v);
    std::string out = text ? text : "";
    cJSON_free(text);
    return out;
}

static tupl::CheckRequest check_of(const cJSON* o) {
    tupl::CheckRequest r = tupl::CheckRequest{object(str(o, "resource")), str(o, "permission"), subject(str(o, "subject"))}.with(context_of(o));
    const cJSON* legacy = cJSON_GetObjectItemCaseSensitive(o, "legacy_allowed");
    if (legacy && !cJSON_IsBool(legacy)) {
        fail("legacy_allowed isn't a bool");
    }
    return legacy ? r.compared_with(cJSON_IsTrue(legacy)) : r;
}

// The compared op, read by the C runners' helper: the server's compared
// checks by outcome.
static cJSON* compared(const test_server& srv) {
    char why[512];
    char* text = test_compared(&srv, why, sizeof why);
    if (!text) {
        fail(why);
        return nullptr;
    }
    cJSON* got = cJSON_Parse(text);
    std::free(text);
    return got;
}

static void walk(const tupl::Explanation& e, std::set<std::string>& found) {
    if (!e.relationship.empty()) {
        found.insert(e.relationship);
    }
    for (const auto& c : e.children) {
        walk(c, found);
    }
}

static void walk(const tupl::Tree& t, std::set<std::string>& found) {
    for (const auto& s : t.subjects) {
        found.insert(s.to_string());
    }
    for (const auto& c : t.children) {
        walk(c, found);
    }
}

static cJSON* strings(const std::vector<std::string>& v) {
    cJSON* a = cJSON_CreateArray();
    for (const auto& s : v) {
        cJSON_AddItemToArray(a, cJSON_CreateString(s.c_str()));
    }
    return a;
}

// Runs a step's op: what it gave, as JSON (nullptr for nothing), and its
// token into tok. A failure throws tupl::Error.
static cJSON* call(const tupl::Client& z, const cJSON* s, tupl::Token& tok) {
    std::string op = str(s, "op");
    if (op == "check") {
        // decide, so that false is a denial and a conditional answer is
        // "conditional", with what it lacks.
        tupl::Decision d = z.decide(check_of(s));
        if (d.result != tupl::Decision::Result::conditional) {
            return cJSON_CreateBool(d.result == tupl::Decision::Result::allowed);
        }
        if (const cJSON* want = cJSON_GetObjectItemCaseSensitive(s, "missing")) {
            std::vector<std::string> w;
            const cJSON* v;
            cJSON_ArrayForEach(v, want) {
                w.push_back(cJSON_IsString(v) ? v->valuestring : "");
            }
            if (d.missing != w) {
                std::string got, wanted;
                for (const auto& m : d.missing) {
                    got += " " + m;
                }
                for (const auto& m : w) {
                    wanted += " " + m;
                }
                fail("conditional, lacking" + got + "; want it to lack" + wanted);
            }
        }
        return cJSON_CreateString("conditional");
    }
    if (op == "check_all") {
        std::vector<tupl::CheckRequest> rs;
        const cJSON* v;
        cJSON_ArrayForEach(v, cJSON_GetObjectItemCaseSensitive(s, "checks")) {
            rs.push_back(check_of(v));
        }
        cJSON* a = cJSON_CreateArray();
        for (bool b : z.check_all(rs)) {
            cJSON_AddItemToArray(a, cJSON_CreateBool(b));
        }
        return a;
    }
    if (op == "explain") {
        tupl::Explained x = z.explain(check_of(s));
        std::set<std::string> found;
        if (x.explanation) {
            walk(*x.explanation, found);
        }
        const cJSON* want;
        cJSON_ArrayForEach(want, cJSON_GetObjectItemCaseSensitive(s, "relationships")) {
            if (!found.count(want->valuestring)) {
                fail(std::string("the explanation doesn't show ") + want->valuestring);
            }
        }
        return cJSON_CreateBool(x.allowed);
    }
    if (op == "grant") {
        tok = z.grant(relationships(cJSON_GetObjectItemCaseSensitive(s, "relationships")));
        return nullptr;
    }
    if (op == "revoke") {
        tok = z.revoke(relationships(cJSON_GetObjectItemCaseSensitive(s, "relationships")));
        return nullptr;
    }
    if (op == "write") {
        std::vector<tupl::WriteOp> ops;
        if (auto rs = relationships(cJSON_GetObjectItemCaseSensitive(s, "touch")); !rs.empty()) {
            ops.push_back(tupl::touch(rs));
        }
        if (auto rs = relationships(cJSON_GetObjectItemCaseSensitive(s, "create")); !rs.empty()) {
            ops.push_back(tupl::create(rs));
        }
        if (auto rs = relationships(cJSON_GetObjectItemCaseSensitive(s, "delete")); !rs.empty()) {
            ops.push_back(tupl::delete_(rs));
        }
        const struct {
            const char* name;
            tupl::WriteOp (*make)(tupl::Filter);
        } conds[] = {{"require", tupl::require}, {"forbid", tupl::forbid}, {"ensure", tupl::ensure}, {"ensure_none", tupl::ensure_none}};
        for (const auto& c : conds) {
            const cJSON* f;
            cJSON_ArrayForEach(f, cJSON_GetObjectItemCaseSensitive(s, c.name)) {
                ops.push_back(c.make(filter(f)));
            }
        }
        tok = z.write(ops);
        return nullptr;
    }
    if (op == "read") {
        std::vector<std::string> got;
        for (const tupl::Relationship& r : z.read(filter(cJSON_GetObjectItemCaseSensitive(s, "filter")))) {
            got.push_back(r.to_string());
        }
        return strings(got);
    }
    if (op == "lookup") {
        std::vector<std::string> got;
        for (const std::string& id : z.lookup({str(s, "resource_type"), str(s, "permission"), subject(str(s, "subject")), context_of(s)})) {
            got.push_back(id);
        }
        return strings(got);
    }
    if (op == "lookup_subjects") {
        std::vector<std::string> got;
        for (const tupl::Subject& sub :
             z.lookup_subjects({object(str(s, "resource")), str(s, "permission"), str(s, "subject_type"), context_of(s)})) {
            got.push_back(sub.to_string());
        }
        return strings(got);
    }
    if (op == "expand") {
        tupl::Object r = object(str(s, "resource"));
        std::set<std::string> found;
        walk(z.expand(r.type, r.id, str(s, "relation")), found);
        return strings(std::vector<std::string>(found.begin(), found.end()));
    }
    if (op == "read_schema") {
        tupl::SchemaRead r = z.read_schema();
        tok = r.token;
        return cJSON_CreateString(r.schema.c_str());
    }
    if (op == "write_schema") {
        tupl::SchemaResult r = z.write_schema(str(s, "schema"), {.force = flag(s, "force"), .dry_run = flag(s, "dry_run")});
        tok = r.token;
        cJSON* o = cJSON_CreateObject();
        cJSON_AddNumberToObject(o, "orphans", static_cast<double>(r.total_orphans));
        cJSON_AddNumberToObject(o, "warnings", static_cast<double>(r.warnings.size()));
        return o;
    }
    fail("unknown op " + op);
    return nullptr;
}

static int steps_run;

static void run(const std::string& file, const cJSON* c, const test_server& srv) {
    std::map<std::string, std::string> tokens;
    std::string schema = str(c, "schema");
    where = file + " setup";
    try {
        tupl::Client admin(srv.url, test_server_key(&srv, "admin"));
        if (!schema.empty()) {
            tokens["schema"] = admin.write_schema(schema).token;
        }
        const cJSON* setup = cJSON_GetObjectItemCaseSensitive(c, "relationships");
        if (cJSON_GetArraySize(setup) > 0) {
            tokens["setup"] = admin.grant(relationships(setup));
        }
    } catch (const tupl::Error& e) {
        fail(e.what());
    }
    int i = 0;
    const cJSON* s;
    cJSON_ArrayForEach(s, cJSON_GetObjectItemCaseSensitive(c, "steps")) {
        where = file + " step " + std::to_string(i++) + " (" + str(s, "op") + ")";
        std::string key = str(s, "key").empty() ? "admin" : str(s, "key");
        const cJSON* ps = cJSON_GetObjectItemCaseSensitive(s, "page_size");
        std::string cons = str(s, "consistency");
        size_t colon = cons.find(':');
        std::string mode = cons.substr(0, colon);
        std::string token = colon == std::string::npos ? "" : cons.substr(colon + 1);
        if (!token.empty() && token[0] == '$') {
            if (!tokens.count(token.substr(1))) {
                fail("no token " + token);
            }
            token = tokens[token.substr(1)];
        }
        std::string want_error = str(s, "error");
        cJSON* got = nullptr;
        tupl::Token tok;
        try {
            tupl::Client z(srv.url, test_server_key(&srv, key.c_str()), {0ms, ps ? static_cast<int>(ps->valuedouble) : 0, 0ms});
            tupl::Consistency k = mode == "latest"     ? tupl::latest()
                                  : mode == "at_least" ? tupl::at_least(token)
                                  : mode == "exact"    ? tupl::exact(token)
                                                       : tupl::full();
            if (!mode.empty() && mode != "latest" && mode != "at_least" && mode != "exact" && mode != "full") {
                fail("unknown consistency " + mode);
            }
            tupl::Client v = z.using_(k);
            if (flag(s, "expired_deadline")) {
                v = v.with_deadline(std::chrono::steady_clock::now() - 1s);
            }
            got = str(s, "op") == "compared" ? compared(srv) : call(v, s, tok);
            if (!want_error.empty()) {
                fail("succeeded; want " + want_error);
            } else {
                if (!str(s, "save").empty()) {
                    tokens[str(s, "save")] = tok;
                }
                cJSON* want = cJSON_Duplicate(cJSON_GetObjectItemCaseSensitive(s, "want"), true);
                if (!want && str(s, "op") == "read_schema") {
                    want = cJSON_CreateString(schema.c_str());
                }
                if (want && !(got && cJSON_Compare(got, want, true))) {
                    char* g = got ? cJSON_PrintUnformatted(got) : nullptr;
                    char* w = cJSON_PrintUnformatted(want);
                    fail(std::string("got ") + (g ? g : "nothing") + ", want " + w);
                    cJSON_free(g);
                    cJSON_free(w);
                }
                cJSON_Delete(want);
            }
        } catch (const tupl::Error& e) {
            std::string code(tupl::name(e.code()));
            if (want_error.empty()) {
                fail(code + ": " + e.what());
            } else if (code != want_error) {
                fail("got " + code + " (" + e.what() + "), want " + want_error);
            } else if (!str(s, "reason").empty() && e.reason() != str(s, "reason")) {
                fail("got reason " + e.reason() + " (" + e.what() + "), want " + str(s, "reason"));
            }
        }
        cJSON_Delete(got);
        steps_run++;
    }
}

int main(int argc, char** argv) {
    char why[4096];
    if (argc == 3 && std::strcmp(argv[1], "--quickstart") == 0) {
        bool good = test_example(argv[2], TEST_QUICKSTART_OUTPUT, why, sizeof why);
        std::printf("%s %s\n", good ? "ok  " : "FAIL", argv[2]);
        if (!good) {
            std::fprintf(stderr, "%s\n", why);
        }
        return good ? 0 : 1;
    }
    if (argc != 2) {
        std::fprintf(stderr, "usage: conformance_test <cases dir> | --quickstart <binary>\n");
        return 2;
    }
    char* names[256];
    int n = test_case_files(argv[1], names, 256);
    if (n < 0) {
        std::fprintf(stderr, "can't open %s\n", argv[1]);
        return 1;
    }
    int ran = 0, cases = 0;
    for (int i = 0; i < n; i++) {
        std::string path = std::string(argv[1]) + "/" + names[i];
        char* text = test_slurp(path.c_str());
        cJSON* c = text ? cJSON_Parse(text) : nullptr;
        where = names[i];
        if (!c) {
            fail("can't read the case");
        } else if (cJSON_GetObjectItemCaseSensitive(cJSON_GetObjectItemCaseSensitive(c, "skip"), "remote")) {
            std::printf("skip %s\n", names[i]);
        } else {
            cases++;
            int before = failures;
            test_server srv;
            if (!test_server_start(&srv, c, why, sizeof why)) {
                fail(why);
            } else {
                run(names[i], c, srv);
                if (!test_server_stop(&srv, why, sizeof why)) {
                    fail(why);
                }
                ran++;
            }
            std::printf("%s %s\n", failures == before ? "ok  " : "FAIL", names[i]);
        }
        cJSON_Delete(c);
        std::free(text);
        std::free(names[i]);
    }
    if (n == 0 || ran != cases) {
        std::fprintf(stderr, "%d of %d cases ran\n", ran, cases);
        failures++;
    }
    std::printf("%d cases, %d steps, %d failures\n", ran, steps_run, failures);
    return failures ? 1 : 0;
}
