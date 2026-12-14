// The C++ wrapper against the C tests' fake server: what C++ adds (errors
// as exceptions, ranges, copies and moves, NULs, deadlines, chrono), and
// enough of the C rules to show the wiring.
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ranges>
#include <string>
#include <type_traits>

#include "zbar.hpp"

extern "C" {
#include "../../c/test/fakeserver.h"
#include "../../c/third_party/cjson/cJSON.h"
}

using namespace std::chrono_literals;

static int failures;
static const char* current;

#define CHECK(cond, ...)                                                                                                       \
    do {                                                                                                                       \
        if (!(cond)) {                                                                                                         \
            failures++;                                                                                                        \
            std::fprintf(stderr, "%s:%d: %s: %s: ", __FILE__, __LINE__, current, #cond);                                       \
            std::fprintf(stderr, __VA_ARGS__);                                                                                 \
            std::fputc('\n', stderr);                                                                                          \
        }                                                                                                                      \
    } while (0)

// The kinds of things C++ promises about its types.
static_assert(std::is_nothrow_destructible_v<zbar::Client>);
static_assert(std::is_nothrow_destructible_v<zbar::Range<std::string>>);
static_assert(std::is_nothrow_destructible_v<zbar::Error>);
static_assert(std::is_copy_constructible_v<zbar::Error> && std::is_copy_assignable_v<zbar::Error>);
static_assert(std::is_copy_constructible_v<zbar::Client> && std::is_move_constructible_v<zbar::Client>);
static_assert(!std::is_copy_constructible_v<zbar::Range<std::string>>);
static_assert(std::ranges::input_range<zbar::Range<std::string>>);
static_assert(std::ranges::input_range<zbar::Range<zbar::Relationship>>);
static_assert(noexcept(std::declval<const zbar::Error&>().what()));

static const zbar::CheckRequest alice_edits = zbar::user("alice").can("edit").on("document", "readme");
static const zbar::Relationship bob_edits = zbar::user("bob").as("editor").on("document", "readme");
static const zbar::Options fast{0ms, 0, 1ms};

static void reply_json(const fs_request*, fs_reply* r, void* arg) {
    r->body = static_cast<const char*>(arg);
}

static const char* allowed_reply = "{\"result\":\"RESULT_HAS_PERMISSION\"}";

static bool same_json(const std::string& got, const char* want) {
    cJSON* a = cJSON_Parse(got.c_str());
    cJSON* b = cJSON_Parse(want);
    bool same = a && b && cJSON_Compare(a, b, true);
    cJSON_Delete(a);
    cJSON_Delete(b);
    return same;
}

static std::string body(fakeserver* s, int i) {
    char* b = fs_body(s, i);
    std::string out = b ? b : "";
    std::free(b);
    return out;
}

static std::string header(fakeserver* s, int i, const char* name) {
    char* h = fs_header(s, i, name);
    std::string out = h ? h : "(none)";
    std::free(h);
    return out;
}

// Runs f, which must throw zbar::Error, and returns it.
template <class F>
static zbar::Error fails(F f) {
    try {
        f();
    } catch (const zbar::Error& e) {
        return e;
    }
    return zbar::Error(zbar::Code::ok, "nothing was thrown");
}

static void test_errors_carry_the_code(void) {
    struct row {
        int status;
        const char* headers;
        const char* body;
    } w{400, "Content-Type: application/json\r\nZbar-Error-Reason: no_schema\r\nZbar-Request-Id: R1\r\n",
        "{\"code\":\"failed_precondition\",\"message\":\"no schema\"}"};
    fakeserver* s = fs_start(
        [](const fs_request*, fs_reply* r, void* arg) {
            auto* w = static_cast<row*>(arg);
            r->status = w->status;
            r->headers = w->headers;
            r->body = w->body;
        },
        &w);
    zbar::Client z(fs_url(s), nullptr, fast);
    zbar::Error e = fails([&] { z.check(alice_edits); });
    CHECK(e.code() == zbar::Code::failed_precondition && e.reason() == "no_schema" && e.request_id() == "R1" &&
              std::strstr(e.what(), "no schema"),
          "%s %s %s %s", std::string(zbar::name(e.code())).c_str(), e.reason().c_str(), e.request_id().c_str(), e.what());
    zbar::Error copy = e;
    CHECK(copy.code() == e.code() && copy.reason() == e.reason() && std::strcmp(copy.what(), e.what()) == 0, "a copy differs");
    CHECK(zbar::name(zbar::Code::unauthenticated) == "unauthenticated", "the code's name");
    fs_stop(s);
}

static void test_bad_urls_and_keys(void) {
    fakeserver* s = fs_start(reply_json, (void*)allowed_reply);
    std::string url = fs_url(s);
    struct {
        const char* what;
        zbar::Error e;
    } cases[] = {
        {"ftp://x", fails([] { zbar::Client("ftp://x"); })},
        {"a URL with a password", fails([] { zbar::Client("http://zuser:zpass@127.0.0.1:1"); })},
        {"a URL with a NUL", fails([&] { zbar::Client(std::string_view((url + std::string("\0x", 2)).data(), url.size() + 2)); })},
        {"a key with a space", fails([&] { zbar::Client(url, "sekrit key-456"); })},
        {"a key with a NUL", fails([&] { zbar::Client(url, std::string_view("sekrit\0key-456", 14)); })},
        {"a key with a newline", fails([&] { zbar::Client(url, std::string("sekrit-key-456\n")); })},
    };
    for (const auto& c : cases) {
        CHECK(c.e.code() == zbar::Code::invalid_argument && c.e.reason() == "invalid", "%s: %s %s", c.what,
              std::string(zbar::name(c.e.code())).c_str(), c.e.what());
        CHECK(!std::strstr(c.e.what(), "sekrit") && !std::strstr(c.e.what(), "key-456") && !std::strstr(c.e.what(), "zpass"),
              "%s: the key or password is in the error: %s", c.what, c.e.what());
    }
    CHECK(fs_count(s) == 0, "%d sends", fs_count(s));
    // A key holding both ends of the range, 0x21 and 0x7E, is sent as it is.
    CHECK(zbar::Client(url, "zbar_!x~").check(alice_edits), "the key at the edges");
    CHECK(header(s, 0, "Authorization") == "Bearer zbar_!x~", "Authorization: %s", header(s, 0, "Authorization").c_str());
    fs_stop(s);
}

// The C client takes strings that end at a NUL: one inside a C++ string
// would cut it short, so it's refused before anything is sent.
static void test_nuls_are_refused(void) {
    fakeserver* s = fs_start(reply_json, (void*)allowed_reply);
    zbar::Client z(fs_url(s), nullptr, fast);
    std::string id("al\0ice", 6);
    zbar::Error es[] = {
        fails([&] { z.check(zbar::user(id).can("edit").on("document", "readme")); }),
        fails([&] { z.grant(zbar::user(id).as("editor").on("document", "readme")); }),
        fails([&] { z.lookup(zbar::user(id).can("view").all("document")); }),
        fails([&] { z.read(zbar::match("document", id)); }),
        fails([&] { z.expand("document", id, "view"); }),
        fails([&] { z.using_(zbar::at_least(std::string("t\0x", 3))).check(alice_edits); }),
        fails([&] { z.write_schema(std::string_view("definition user {}\0x", 20)); }),
    };
    for (const auto& e : es) {
        CHECK(e.code() == zbar::Code::invalid_argument && e.reason() == "invalid", "%s %s", std::string(zbar::name(e.code())).c_str(),
              e.what());
    }
    CHECK(fs_count(s) == 0, "%d sends", fs_count(s));
    fs_stop(s);
}

static void test_moved_from_clients_fail_cleanly(void) {
    fakeserver* s = fs_start(reply_json, (void*)allowed_reply);
    zbar::Client a(fs_url(s), nullptr, fast);
    zbar::Client b = std::move(a);
    zbar::Error e = fails([&] { a.check(alice_edits); });
    CHECK(e.code() == zbar::Code::invalid_argument && e.reason() == "invalid" && std::strstr(e.what(), "moved"), "%s", e.what());
    e = fails([&] { a.lookup(zbar::user("alice").can("view").all("document")); });
    CHECK(e.code() == zbar::Code::invalid_argument, "%s", e.what());
    CHECK(fs_count(s) == 0, "a moved-from client sent %d requests", fs_count(s));
    CHECK(b.check(alice_edits), "the moved-to client doesn't work");
    fs_stop(s);
}

static void pages(const fs_request* req, fs_reply* r, void*) {
    if (std::strstr(req->body, "\"cursor\":\"\"")) {
        r->body = "{\"resourceIds\":[\"a\",\"b\"],\"nextCursor\":\"n\"}";
    } else {
        r->body = "{\"resourceIds\":[\"c\"]}";
    }
}

// Copies, views and ranges share one C client, which lives as long as any
// of them.
static void test_copies_share_one_client(void) {
    fakeserver* s = fs_start(pages, nullptr);
    std::string url = fs_url(s);
    zbar::Range<std::string> r = [&] {
        zbar::Client z(url, nullptr, fast);
        zbar::Client copy = z;
        return copy.using_(zbar::full()).lookup(zbar::user("alice").can("view").all("document"));
    }();
    std::string got;
    for (const std::string& id : r) {
        got += id + " ";
    }
    CHECK(got == "a b c ", "a range that outlived its client gave %s", got.c_str());
    CHECK(std::strstr(body(s, 0).c_str(), "\"fullyConsistent\":true"), "the view's consistency: %s", body(s, 0).c_str());
    fs_stop(s);
}

// A second begin() goes on where the range is; it never starts again.
static void test_a_second_begin_goes_on(void) {
    fakeserver* s = fs_start(pages, nullptr);
    zbar::Client z(fs_url(s), nullptr, fast);
    auto r = z.lookup(zbar::user("alice").can("view").all("document"));
    auto it = r.begin();
    CHECK(*it == "a", "first %s", it->c_str());
    ++it;
    std::string got;
    for (const std::string& id : r) {
        got += id + " ";
    }
    CHECK(got == "b c ", "a second begin gave %s", got.c_str());
    for (const std::string& id : r) {
        got += id + " ";
    }
    CHECK(got == "b c ", "a third begin gave more: %s", got.c_str());
    CHECK(fs_count(s) == 2, "%d requests, want 2", fs_count(s));
    fs_stop(s);
}

static void page_then_503(const fs_request* req, fs_reply* r, void*) {
    if (req->n == 1) {
        r->body = "{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"owner\","
                  "\"subject\":{\"type\":\"team\",\"id\":\"eng\",\"relation\":\"member\"}}],\"nextCursor\":\"c1\"}";
    } else {
        r->status = 503;
        r->headers = nullptr;
        r->body = nullptr;
    }
}

// An error throws, and then the range is over: nothing more is sent.
static void test_a_range_ends_after_an_error(void) {
    fakeserver* s = fs_start(page_then_503, nullptr);
    zbar::Client z(fs_url(s), nullptr, fast);
    auto r = z.read(zbar::match("document"));
    std::string got;
    zbar::Error e = fails([&] {
        for (const zbar::Relationship& rel : r) {
            got += rel.to_string() + " ";
        }
    });
    CHECK(got == "document:readme#owner@team:eng#member ", "%s", got.c_str());
    CHECK(e.code() == zbar::Code::unavailable, "%s", e.what());
    int sent = fs_count(s);
    for (const zbar::Relationship& rel : r) {
        got += rel.to_string();
    }
    CHECK(fs_count(s) == sent && sent == 4, "%d requests after the error, %d before", fs_count(s) - sent, sent);
    fs_stop(s);
}

static void test_deadlines(void) {
    fakeserver* s = fs_start(reply_json, (void*)allowed_reply);
    zbar::Client z(fs_url(s), nullptr, fast);
    for (auto past : {std::chrono::steady_clock::now() - 1s, std::chrono::steady_clock::time_point::min()}) {
        zbar::Error e = fails([&] { z.with_deadline(past).check(alice_edits); });
        CHECK(e.code() == zbar::Code::deadline_exceeded, "a past deadline: %s", e.what());
    }
    CHECK(fs_count(s) == 0, "%d sends past the deadline", fs_count(s));
    CHECK(z.with_deadline(std::chrono::steady_clock::now() + 2s).check(alice_edits), "a deadline 2s out");
    long ms = std::strtol(header(s, 0, "Connect-Timeout-Ms").c_str(), nullptr, 10);
    CHECK(ms > 1000 && ms <= 2000, "Connect-Timeout-Ms %ld with 2s left", ms);
    CHECK(z.with_deadline(std::chrono::steady_clock::time_point::max()).check(alice_edits), "a deadline at the end of time");
    ms = std::strtol(header(s, 1, "Connect-Timeout-Ms").c_str(), nullptr, 10);
    CHECK(ms > 9000 && ms <= 10000, "Connect-Timeout-Ms %ld: the far deadline lost the 10s timeout", ms);
    fs_stop(s);
}

static void test_options(void) {
    fakeserver* s = fs_start(reply_json, (void*)allowed_reply);
    std::string url = fs_url(s);
    zbar::Options bad[] = {{-1ms, 0, 0ms}, {0ms, -1, 0ms}, {0ms, 0, -1ms}};
    for (const auto& o : bad) {
        zbar::Error e = fails([&] { zbar::Client(url, nullptr, o); });
        CHECK(e.code() == zbar::Code::invalid_argument && e.reason() == "invalid", "%s", e.what());
    }
    // Past 10 digits of ms, as connect-go does, no Connect-Timeout-Ms.
    zbar::Client z(url, nullptr, {std::chrono::milliseconds::max(), 0, std::chrono::milliseconds::max()});
    CHECK(z.check(alice_edits), "the longest timeout");
    CHECK(header(s, 0, "Connect-Timeout-Ms") == "(none)", "Connect-Timeout-Ms %s", header(s, 0, "Connect-Timeout-Ms").c_str());
    fs_stop(s);
}

// The builders send what every SDK sends.
static void test_bodies(void) {
    fakeserver* s = fs_start(reply_json, (void*)"{\"result\":\"RESULT_HAS_PERMISSION\",\"writtenAt\":\"t9\"}");
    zbar::Client z(fs_url(s), "k-123", fast);
    z.check(alice_edits);
    CHECK(same_json(body(s, 0), "{\"consistency\":{\"minimizeLatency\":true},\"resource\":{\"type\":\"document\",\"id\":\"readme\"},"
                                "\"permission\":\"edit\",\"subject\":{\"type\":\"user\",\"id\":\"alice\"},\"explain\":false}"),
          "%s", body(s, 0).c_str());
    CHECK(header(s, 0, "Authorization") == "Bearer k-123", "%s", header(s, 0, "Authorization").c_str());
    zbar::Relationship team = zbar::object("team", "eng").rel("member").as("editor").on("document", "readme");
    zbar::SubjectFilter plain{"user", "", std::string(), true};
    zbar::Filter f2{"document", "", "", plain};
    zbar::Token tok = z.write({zbar::touch({bob_edits}), zbar::create({team}), zbar::delete_({bob_edits}),
                               zbar::require(zbar::match("document", "readme", "owner")), zbar::forbid(f2),
                               zbar::ensure(zbar::match("document", "readme", "owner")), zbar::ensure_none(f2)});
    CHECK(tok == "t9", "token %s", tok.c_str());
    const char* bob = "{\"resource\":{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"editor\",\"subject\":{\"type\":\"user\","
                      "\"id\":\"bob\"}}";
    const char* f1j = "{\"resourceType\":\"document\",\"resourceId\":\"readme\",\"relation\":\"owner\"}";
    const char* f2j = "{\"resourceType\":\"document\",\"subject\":{\"type\":\"user\",\"relation\":\"\",\"nonWildcard\":true}}";
    char want[2048];
    std::snprintf(want, sizeof want,
                  "{\"updates\":[{\"op\":\"OP_TOUCH\",\"relationship\":%s},{\"op\":\"OP_CREATE\",\"relationship\":{\"resource\":"
                  "{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"editor\",\"subject\":{\"type\":\"team\",\"id\":\"eng\","
                  "\"relation\":\"member\"}}},{\"op\":\"OP_DELETE\",\"relationship\":%s}],"
                  "\"preconditions\":[{\"filter\":%s,\"must\":\"MUST_MATCH\"},{\"filter\":%s,\"must\":\"MUST_NOT_MATCH\"}],"
                  "\"postconditions\":[{\"filter\":%s,\"must\":\"MUST_MATCH\"},{\"filter\":%s,\"must\":\"MUST_NOT_MATCH\"}]}",
                  bob, bob, f1j, f2j, f1j, f2j);
    CHECK(same_json(body(s, 1), want), "%s", body(s, 1).c_str());
    z.using_(zbar::at_least("t9")).revoke(bob_edits);
    CHECK(same_json(body(s, 2), (std::string("{\"updates\":[{\"op\":\"OP_DELETE\",\"relationship\":") + bob +
                                 "}],\"preconditions\":[],\"postconditions\":[]}")
                                    .c_str()),
          "%s", body(s, 2).c_str());
    zbar::WriteOp unknown{static_cast<zbar::WriteOp::Kind>(99), {}, {}};
    CHECK(fails([&] { z.write({unknown}); }).code() == zbar::Code::invalid_argument, "an unknown op");
    CHECK(fs_count(s) == 3, "%d sends", fs_count(s));
    fs_stop(s);
}

static void test_deny_unless_explicit(void) {
    fakeserver* s = fs_start(reply_json, (void*)"{\"allowed\":true,\"results\":[{\"allowed\":true},{\"result\":\"RESULT_HAS_PERMISSION\"}]}");
    zbar::Client z(fs_url(s), nullptr, fast);
    CHECK(!z.check(alice_edits), "allowed: true without RESULT_HAS_PERMISSION allowed");
    std::vector<bool> got = z.check_all({alice_edits, alice_edits});
    CHECK(got.size() == 2 && !got[0] && got[1], "check_all gave %zu results", got.size());
    fs_stop(s);
}

// Every row of the shared table: one write and one read each.
static void test_http_errors(void) {
    char* text = nullptr;
    if (FILE* f = std::fopen("../conformance/http-errors.json", "rb")) {
        std::fseek(f, 0, SEEK_END);
        long n = std::ftell(f);
        std::fseek(f, 0, SEEK_SET);
        text = static_cast<char*>(std::malloc(static_cast<size_t>(n) + 1));
        text[std::fread(text, 1, static_cast<size_t>(n), f)] = '\0';
        std::fclose(f);
    }
    CHECK(text, "can't read ../conformance/http-errors.json");
    cJSON* d = cJSON_Parse(text ? text : "");
    struct row {
        int status;
        std::string headers;
        const char* body;
    };
    int rows = 0;
    const cJSON* w;
    cJSON_ArrayForEach(w, cJSON_GetObjectItem(d, "replies")) {
        row r{static_cast<int>(cJSON_GetObjectItem(w, "status")->valuedouble), "", cJSON_GetObjectItem(w, "body")->valuestring};
        const cJSON* h;
        cJSON_ArrayForEach(h, cJSON_GetObjectItem(w, "headers")) {
            r.headers += std::string(h->string) + ": " + h->valuestring + "\r\n";
        }
        const char* name = cJSON_GetObjectItem(w, "name")->valuestring;
        std::string code = cJSON_GetObjectItem(w, "code")->valuestring;
        std::string reason = cJSON_GetObjectItem(w, "reason")->valuestring;
        int sends[2] = {static_cast<int>(cJSON_GetObjectItem(w, "write_sends")->valuedouble),
                        static_cast<int>(cJSON_GetObjectItem(w, "read_sends")->valuedouble)};
        for (int k = 0; k < 2; k++) {
            fakeserver* s = fs_start(
                [](const fs_request*, fs_reply* rep, void* arg) {
                    auto* r = static_cast<row*>(arg);
                    rep->status = r->status;
                    rep->headers = r->headers.c_str();
                    rep->body = r->body;
                },
                &r);
            zbar::Client z(fs_url(s), nullptr, fast);
            zbar::Error e = fails([&] {
                if (k == 0) {
                    z.grant(bob_edits);
                } else {
                    z.check(alice_edits);
                }
            });
            CHECK(zbar::name(e.code()) == code && e.reason() == reason && fs_count(s) == sends[k], "%s (%s): %s %s, %d sends", name,
                  k ? "read" : "write", std::string(zbar::name(e.code())).c_str(), e.reason().c_str(), fs_count(s));
            fs_stop(s);
        }
        rows++;
    }
    CHECK(rows > 10, "%d rows", rows);
    cJSON_Delete(d);
    std::free(text);
}

// The replies every SDK must deny (sdk/conformance/deny.json): a check
// returns false or fails, and is never allowed.
static void test_shared_denials(void) {
    char* text = nullptr;
    if (FILE* f = std::fopen("../conformance/deny.json", "rb")) {
        std::fseek(f, 0, SEEK_END);
        long n = std::ftell(f);
        std::fseek(f, 0, SEEK_SET);
        text = static_cast<char*>(std::malloc(static_cast<size_t>(n) + 1));
        text[std::fread(text, 1, static_cast<size_t>(n), f)] = '\0';
        std::fclose(f);
    }
    CHECK(text, "can't read ../conformance/deny.json");
    cJSON* d = cJSON_Parse(text ? text : "");
    int rows = 0;
    const cJSON* w;
    cJSON_ArrayForEach(w, cJSON_GetObjectItem(d, "replies")) {
        fakeserver* s = fs_start(reply_json, cJSON_GetObjectItem(w, "body")->valuestring);
        zbar::Client z(fs_url(s), nullptr, fast);
        bool allowed = true;
        try {
            allowed = z.check(alice_edits);
        } catch (const zbar::Error&) {
            allowed = false;
        }
        CHECK(!allowed, "%s: allowed", cJSON_GetObjectItem(w, "name")->valuestring);
        fs_stop(s);
        rows++;
    }
    CHECK(rows >= 10, "%d rows", rows);
    cJSON_Delete(d);
    std::free(text);
}

// C reads the server's trees and results; C++ maps them.
static void test_typed_results(void) {
    fakeserver* s = fs_start(
        reply_json,
        (void*)"{\"result\":\"RESULT_HAS_PERMISSION\",\"explanation\":{\"kind\":\"permission\",\"allowed\":true,\"more\":2,"
               "\"children\":[{\"kind\":\"relationship\",\"relationship\":\"document:readme#owner@user:alice\"}]},"
               "\"tree\":{\"kind\":\"relation\",\"relation\":\"viewer\",\"subjects\":[{\"type\":\"team\",\"id\":\"eng\",\"relation\":\"member\"}],"
               "\"children\":[{\"kind\":\"nil\"}]},\"schema\":\"definition user {}\",\"readAt\":\"r1\",\"writtenAt\":\"w1\","
               "\"warnings\":[\"a\"],\"orphans\":[{\"reason\":\"r\",\"filter\":{\"resourceType\":\"document\",\"subject\":{\"type\":\"user\"}},"
               "\"count\":3,\"sample\":[{\"resource\":{\"type\":\"document\",\"id\":\"x\"},\"relation\":\"viewer\",\"subject\":{\"type\":"
               "\"user\",\"id\":\"bob\"}}]}]}");
    zbar::Client z(fs_url(s), nullptr, fast);
    zbar::Explained x = z.explain(alice_edits);
    CHECK(x.allowed && x.explanation && x.explanation->kind == "permission" && x.explanation->more == 2 &&
              x.explanation->children.size() == 1 && x.explanation->children[0].relationship == "document:readme#owner@user:alice",
          "the explanation");
    zbar::Tree t = z.expand("document", "readme", "view");
    CHECK(t.kind == "relation" && t.relation == "viewer" && t.subjects.size() == 1 && t.subjects[0].to_string() == "team:eng#member" &&
              t.children.size() == 1 && t.children[0].kind == "nil",
          "the tree");
    zbar::SchemaRead read = z.read_schema();
    CHECK(read.schema == "definition user {}" && read.token == "r1", "%s %s", read.schema.c_str(), read.token.c_str());
    zbar::SchemaResult w = z.write_schema("definition user {}", {.force = true});
    CHECK(w.token == "w1" && w.warnings.size() == 1 && w.warnings[0] == "a" && w.total_orphans == 3 && w.orphans.size() == 1,
          "the schema result");
    if (w.orphans.size() == 1) {
        const zbar::Orphans& g = w.orphans[0];
        CHECK(g.reason == "r" && g.count == 3 && g.filter.resource_type == "document" && g.filter.subject &&
                  g.filter.subject->type == "user" && !g.filter.subject->relation && g.sample.size() == 1 &&
                  g.sample[0].to_string() == "document:x#viewer@user:bob",
              "the orphan group");
    }
    CHECK(same_json(body(s, 3), "{\"schema\":\"definition user {}\",\"force\":true,\"dryRun\":false}"), "%s", body(s, 3).c_str());
    fs_stop(s);
}

static void test_subjects(void) {
    fakeserver* s = fs_start(reply_json, (void*)"{\"subjectIds\":[\"alice\"],\"everyoneElse\":true}");
    zbar::Client z(fs_url(s), nullptr, fast);
    std::string got;
    for (const zbar::Subject& sub : z.lookup_subjects(zbar::subjects("user").can("view").on("document", "readme"))) {
        got += sub.to_string() + " ";
    }
    CHECK(got == "user:alice user:* ", "%s", got.c_str());
    CHECK(zbar::everyone("user").to_string() == "user:*", "everyone");
    fs_stop(s);
}

int main() {
    struct {
        const char* name;
        void (*fn)();
    } tests[] = {
#define T(f) {#f, f}
        T(test_errors_carry_the_code),
        T(test_bad_urls_and_keys),
        T(test_nuls_are_refused),
        T(test_moved_from_clients_fail_cleanly),
        T(test_copies_share_one_client),
        T(test_a_second_begin_goes_on),
        T(test_a_range_ends_after_an_error),
        T(test_deadlines),
        T(test_options),
        T(test_bodies),
        T(test_deny_unless_explicit),
        T(test_http_errors),
        T(test_shared_denials),
        T(test_typed_results),
        T(test_subjects),
#undef T
    };
    int failed = 0;
    for (const auto& t : tests) {
        current = t.name;
        int before = failures;
        try {
            t.fn();
        } catch (const std::exception& e) {
            failures++;
            std::fprintf(stderr, "%s: threw %s\n", t.name, e.what());
        }
        std::printf("%s %s\n", failures == before ? "ok  " : "FAIL", t.name);
        failed += failures != before;
    }
    std::printf("%zu tests, %d failed\n", sizeof tests / sizeof tests[0], failed);
    return failed ? 1 : 0;
}
