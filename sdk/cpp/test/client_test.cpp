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

#include "tupl.hpp"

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
static_assert(std::is_nothrow_destructible_v<tupl::Client>);
static_assert(std::is_nothrow_destructible_v<tupl::Range<std::string>>);
static_assert(std::is_nothrow_destructible_v<tupl::Error>);
static_assert(std::is_copy_constructible_v<tupl::Error> && std::is_copy_assignable_v<tupl::Error>);
static_assert(std::is_copy_constructible_v<tupl::Client> && std::is_move_constructible_v<tupl::Client>);
static_assert(!std::is_copy_constructible_v<tupl::Range<std::string>>);
static_assert(std::ranges::input_range<tupl::Range<std::string>>);
static_assert(std::ranges::input_range<tupl::Range<tupl::Relationship>>);
static_assert(noexcept(std::declval<const tupl::Error&>().what()));

static const tupl::CheckRequest alice_edits = tupl::user("alice").can("edit").on("document", "readme");
static const tupl::Relationship bob_edits = tupl::user("bob").as("editor").on("document", "readme");
static const tupl::Options fast{0ms, 0, 1ms};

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

// Runs f, which must throw tupl::Error, and returns it.
template <class F>
static tupl::Error fails(F f) {
    try {
        f();
    } catch (const tupl::Error& e) {
        return e;
    }
    return tupl::Error(tupl::Code::ok, "nothing was thrown");
}

static void test_errors_carry_the_code(void) {
    struct row {
        int status;
        const char* headers;
        const char* body;
    } w{400, "Content-Type: application/json\r\nTupl-Error-Reason: no_schema\r\nTupl-Request-Id: R1\r\n",
        "{\"code\":\"failed_precondition\",\"message\":\"no schema\"}"};
    fakeserver* s = fs_start(
        [](const fs_request*, fs_reply* r, void* arg) {
            auto* w = static_cast<row*>(arg);
            r->status = w->status;
            r->headers = w->headers;
            r->body = w->body;
        },
        &w);
    tupl::Client z(fs_url(s), nullptr, fast);
    tupl::Error e = fails([&] { z.check(alice_edits); });
    CHECK(e.code() == tupl::Code::failed_precondition && e.reason() == "no_schema" && e.request_id() == "R1" &&
              std::strstr(e.what(), "no schema"),
          "%s %s %s %s", std::string(tupl::name(e.code())).c_str(), e.reason().c_str(), e.request_id().c_str(), e.what());
    tupl::Error copy = e;
    CHECK(copy.code() == e.code() && copy.reason() == e.reason() && std::strcmp(copy.what(), e.what()) == 0, "a copy differs");
    CHECK(tupl::name(tupl::Code::unauthenticated) == "unauthenticated", "the code's name");
    fs_stop(s);
}

static void test_bad_urls_and_keys(void) {
    fakeserver* s = fs_start(reply_json, (void*)allowed_reply);
    std::string url = fs_url(s);
    struct {
        const char* what;
        tupl::Error e;
    } cases[] = {
        {"ftp://x", fails([] { tupl::Client("ftp://x"); })},
        {"a URL with a password", fails([] { tupl::Client("http://zuser:zpass@127.0.0.1:1"); })},
        {"a URL with a NUL", fails([&] { tupl::Client(std::string_view((url + std::string("\0x", 2)).data(), url.size() + 2)); })},
        {"a key with a space", fails([&] { tupl::Client(url, "sekrit key-456"); })},
        {"a key with a NUL", fails([&] { tupl::Client(url, std::string_view("sekrit\0key-456", 14)); })},
        {"a key with a newline", fails([&] { tupl::Client(url, std::string("sekrit-key-456\n")); })},
    };
    for (const auto& c : cases) {
        CHECK(c.e.code() == tupl::Code::invalid_argument && c.e.reason() == "invalid", "%s: %s %s", c.what,
              std::string(tupl::name(c.e.code())).c_str(), c.e.what());
        CHECK(!std::strstr(c.e.what(), "sekrit") && !std::strstr(c.e.what(), "key-456") && !std::strstr(c.e.what(), "zpass"),
              "%s: the key or password is in the error: %s", c.what, c.e.what());
    }
    CHECK(fs_count(s) == 0, "%d sends", fs_count(s));
    // A key holding both ends of the range, 0x21 and 0x7E, is sent as it is.
    CHECK(tupl::Client(url, "tupl_!x~").check(alice_edits), "the key at the edges");
    CHECK(header(s, 0, "Authorization") == "Bearer tupl_!x~", "Authorization: %s", header(s, 0, "Authorization").c_str());
    fs_stop(s);
}

// The C client takes strings that end at a NUL: one inside a C++ string
// would cut it short, so it's refused before anything is sent.
static void test_nuls_are_refused(void) {
    fakeserver* s = fs_start(reply_json, (void*)allowed_reply);
    tupl::Client z(fs_url(s), nullptr, fast);
    std::string id("al\0ice", 6);
    tupl::Error es[] = {
        fails([&] { z.check(tupl::user(id).can("edit").on("document", "readme")); }),
        fails([&] { z.grant(tupl::user(id).as("editor").on("document", "readme")); }),
        fails([&] { z.lookup(tupl::user(id).can("view").all("document")); }),
        fails([&] { z.read(tupl::match("document", id)); }),
        fails([&] { z.expand("document", id, "view"); }),
        fails([&] { z.using_(tupl::at_least(std::string("t\0x", 3))).check(alice_edits); }),
        fails([&] { z.write_schema(std::string_view("definition user {}\0x", 20)); }),
    };
    for (const auto& e : es) {
        CHECK(e.code() == tupl::Code::invalid_argument && e.reason() == "invalid", "%s %s", std::string(tupl::name(e.code())).c_str(),
              e.what());
    }
    CHECK(fs_count(s) == 0, "%d sends", fs_count(s));
    fs_stop(s);
}

static void test_moved_from_clients_fail_cleanly(void) {
    fakeserver* s = fs_start(reply_json, (void*)allowed_reply);
    tupl::Client a(fs_url(s), nullptr, fast);
    tupl::Client b = std::move(a);
    tupl::Error e = fails([&] { a.check(alice_edits); });
    CHECK(e.code() == tupl::Code::invalid_argument && e.reason() == "invalid" && std::strstr(e.what(), "moved"), "%s", e.what());
    e = fails([&] { a.lookup(tupl::user("alice").can("view").all("document")); });
    CHECK(e.code() == tupl::Code::invalid_argument, "%s", e.what());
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
    tupl::Range<std::string> r = [&] {
        tupl::Client z(url, nullptr, fast);
        tupl::Client copy = z;
        return copy.using_(tupl::full()).lookup(tupl::user("alice").can("view").all("document"));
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
    tupl::Client z(fs_url(s), nullptr, fast);
    auto r = z.lookup(tupl::user("alice").can("view").all("document"));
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
    tupl::Client z(fs_url(s), nullptr, fast);
    auto r = z.read(tupl::match("document"));
    std::string got;
    tupl::Error e = fails([&] {
        for (const tupl::Relationship& rel : r) {
            got += rel.to_string() + " ";
        }
    });
    CHECK(got == "document:readme#owner@team:eng#member ", "%s", got.c_str());
    CHECK(e.code() == tupl::Code::unavailable, "%s", e.what());
    int sent = fs_count(s);
    for (const tupl::Relationship& rel : r) {
        got += rel.to_string();
    }
    CHECK(fs_count(s) == sent && sent == 4, "%d requests after the error, %d before", fs_count(s) - sent, sent);
    fs_stop(s);
}

static void test_deadlines(void) {
    fakeserver* s = fs_start(reply_json, (void*)allowed_reply);
    tupl::Client z(fs_url(s), nullptr, fast);
    for (auto past : {std::chrono::steady_clock::now() - 1s, std::chrono::steady_clock::time_point::min()}) {
        tupl::Error e = fails([&] { z.with_deadline(past).check(alice_edits); });
        CHECK(e.code() == tupl::Code::deadline_exceeded, "a past deadline: %s", e.what());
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
    tupl::Options bad[] = {{-1ms, 0, 0ms}, {0ms, -1, 0ms}, {0ms, 0, -1ms}};
    for (const auto& o : bad) {
        tupl::Error e = fails([&] { tupl::Client(url, nullptr, o); });
        CHECK(e.code() == tupl::Code::invalid_argument && e.reason() == "invalid", "%s", e.what());
    }
    // Past 10 digits of ms, as connect-go does, no Connect-Timeout-Ms.
    tupl::Client z(url, nullptr, {std::chrono::milliseconds::max(), 0, std::chrono::milliseconds::max()});
    CHECK(z.check(alice_edits), "the longest timeout");
    CHECK(header(s, 0, "Connect-Timeout-Ms") == "(none)", "Connect-Timeout-Ms %s", header(s, 0, "Connect-Timeout-Ms").c_str());
    fs_stop(s);
}

// The builders send what every SDK sends.
static void test_bodies(void) {
    fakeserver* s = fs_start(reply_json, (void*)"{\"result\":\"RESULT_HAS_PERMISSION\",\"writtenAt\":\"t9\"}");
    tupl::Client z(fs_url(s), "k-123", fast);
    z.check(alice_edits);
    CHECK(same_json(body(s, 0), "{\"consistency\":{\"minimizeLatency\":true},\"resource\":{\"type\":\"document\",\"id\":\"readme\"},"
                                "\"permission\":\"edit\",\"subject\":{\"type\":\"user\",\"id\":\"alice\"},\"explain\":false}"),
          "%s", body(s, 0).c_str());
    CHECK(header(s, 0, "Authorization") == "Bearer k-123", "%s", header(s, 0, "Authorization").c_str());
    tupl::Relationship team = tupl::object("team", "eng").rel("member").as("editor").on("document", "readme");
    tupl::SubjectFilter plain{"user", "", std::string(), true};
    tupl::Filter f2{"document", "", "", plain};
    tupl::Token tok = z.write({tupl::touch({bob_edits}), tupl::create({team}), tupl::delete_({bob_edits}),
                               tupl::require(tupl::match("document", "readme", "owner")), tupl::forbid(f2),
                               tupl::ensure(tupl::match("document", "readme", "owner")), tupl::ensure_none(f2)});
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
    z.using_(tupl::at_least("t9")).revoke(bob_edits);
    CHECK(same_json(body(s, 2), (std::string("{\"updates\":[{\"op\":\"OP_DELETE\",\"relationship\":") + bob +
                                 "}],\"preconditions\":[],\"postconditions\":[]}")
                                    .c_str()),
          "%s", body(s, 2).c_str());
    tupl::WriteOp unknown{static_cast<tupl::WriteOp::Kind>(99), {}, {}};
    CHECK(fails([&] { z.write({unknown}); }).code() == tupl::Code::invalid_argument, "an unknown op");
    CHECK(fs_count(s) == 3, "%d sends", fs_count(s));
    fs_stop(s);
}

static std::string legacy_sent(const cJSON* o) {
    const cJSON* v = cJSON_GetObjectItemCaseSensitive(o, "legacyAllowed");
    return !v ? "unset" : cJSON_IsTrue(v) ? "true" : cJSON_IsFalse(v) ? "false" : "not a bool";
}

// Another system's decision is sent only when it was given: false is a
// decision too, so an unset one must not go out as false.
static void test_legacy_decision(void) {
    fakeserver* s = fs_start(reply_json, (void*)"{\"result\":\"RESULT_HAS_PERMISSION\",\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"},"
                                                "{\"result\":\"RESULT_HAS_PERMISSION\"},{\"result\":\"RESULT_HAS_PERMISSION\"}]}");
    tupl::Client z(fs_url(s), nullptr, fast);
    std::vector<tupl::CheckRequest> reqs{alice_edits.compared_with(true), alice_edits.compared_with(false), alice_edits};
    const char* want[] = {"true", "false", "unset"};
    for (const auto& r : reqs) {
        CHECK(z.check(r), "a check with the server's yes was denied");
    }
    CHECK(z.check_all(reqs) == std::vector<bool>({true, true, true}), "check_all");
    for (int i = 0; i < 4; i++) {
        std::string b = body(s, i);
        cJSON* o = cJSON_Parse(b.c_str());
        if (i < 3) {
            CHECK(legacy_sent(o) == want[i], "check %d sent %s: %s", i, legacy_sent(o).c_str(), b.c_str());
        } else {
            const cJSON* items = cJSON_GetObjectItemCaseSensitive(o, "items");
            CHECK(cJSON_GetArraySize(items) == 3, "check_all sent %s", b.c_str());
            for (int j = 0; j < 3 && j < cJSON_GetArraySize(items); j++) {
                std::string got = legacy_sent(cJSON_GetArrayItem(items, j));
                CHECK(got == want[j], "check_all item %d sent %s: %s", j, got.c_str(), b.c_str());
            }
        }
        cJSON_Delete(o);
    }
    CHECK(!alice_edits.legacy_allowed, "compared_with changed the check it was called on");
    fs_stop(s);
}

static void test_deny_unless_explicit(void) {
    fakeserver* s = fs_start(reply_json, (void*)"{\"allowed\":true,\"results\":[{\"allowed\":true},{\"result\":\"RESULT_HAS_PERMISSION\"}]}");
    tupl::Client z(fs_url(s), nullptr, fast);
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
            tupl::Client z(fs_url(s), nullptr, fast);
            tupl::Error e = fails([&] {
                if (k == 0) {
                    z.grant(bob_edits);
                } else {
                    z.check(alice_edits);
                }
            });
            CHECK(tupl::name(e.code()) == code && e.reason() == reason && fs_count(s) == sends[k], "%s (%s): %s %s, %d sends", name,
                  k ? "read" : "write", std::string(tupl::name(e.code())).c_str(), e.reason().c_str(), fs_count(s));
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
        tupl::Client z(fs_url(s), nullptr, fast);
        bool allowed = true;
        try {
            allowed = z.check(alice_edits);
        } catch (const tupl::Error&) {
            allowed = false;
        }
        CHECK(!allowed, "%s: allowed", cJSON_GetObjectItem(w, "name")->valuestring);
        bool decided = true;
        try {
            decided = z.decide(alice_edits).result == tupl::Decision::Result::allowed;
        } catch (const tupl::Error&) {
            decided = false;
        }
        CHECK(!decided, "%s: decided allowed", cJSON_GetObjectItem(w, "name")->valuestring);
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
    tupl::Client z(fs_url(s), nullptr, fast);
    tupl::Explained x = z.explain(alice_edits);
    CHECK(x.allowed && x.explanation && x.explanation->kind == "permission" && x.explanation->more == 2 &&
              x.explanation->children.size() == 1 && x.explanation->children[0].relationship == "document:readme#owner@user:alice",
          "the explanation");
    tupl::Tree t = z.expand("document", "readme", "view");
    CHECK(t.kind == "relation" && t.relation == "viewer" && t.subjects.size() == 1 && t.subjects[0].to_string() == "team:eng#member" &&
              t.children.size() == 1 && t.children[0].kind == "nil",
          "the tree");
    tupl::SchemaRead read = z.read_schema();
    CHECK(read.schema == "definition user {}" && read.token == "r1", "%s %s", read.schema.c_str(), read.token.c_str());
    tupl::SchemaResult w = z.write_schema("definition user {}", {.force = true});
    CHECK(w.token == "w1" && w.warnings.size() == 1 && w.warnings[0] == "a" && w.total_orphans == 3 && w.orphans.size() == 1,
          "the schema result");
    if (w.orphans.size() == 1) {
        const tupl::Orphans& g = w.orphans[0];
        CHECK(g.reason == "r" && g.count == 3 && g.filter.resource_type == "document" && g.filter.subject &&
                  g.filter.subject->type == "user" && !g.filter.subject->relation && g.sample.size() == 1 &&
                  g.sample[0].to_string() == "document:x#viewer@user:bob",
              "the orphan group");
    }
    CHECK(same_json(body(s, 3), "{\"schema\":\"definition user {}\",\"force\":true,\"dryRun\":false}"), "%s", body(s, 3).c_str());
    fs_stop(s);
}

// An expiration goes out in UTC, without trailing zeros, only when set; one
// C would read as none, or can't send, is refused before anything is sent.
static void test_expirations_are_sent(void) {
    using namespace std::chrono;
    fakeserver* s = fs_start(reply_json, (void*)"{\"writtenAt\":\"t1\"}");
    tupl::Client z(fs_url(s), nullptr, fast);
    tupl::Expiration whole = sys_days{2100y / June / 1} + 12h + 30min;
    tupl::Expiration tenth = sys_days{2101y / February / 3} + 4h + 5min + 6s + 700ms;
    tupl::Expiration micro = sys_days{2100y / January / 1} + 123456us;
    z.write({tupl::touch({bob_edits, bob_edits.until(whole), bob_edits.until(tenth)}), tupl::create({bob_edits.until(micro)})});
    z.grant(bob_edits.until(micro));
    const char* want[] = {nullptr, "2100-06-01T12:30:00Z", "2101-02-03T04:05:06.7Z", "2100-01-01T00:00:00.123456Z"};
    for (int sent = 0; sent < 2; sent++) {
        cJSON* b = cJSON_Parse(body(s, sent).c_str());
        const cJSON* updates = cJSON_GetObjectItemCaseSensitive(b, "updates");
        CHECK(cJSON_GetArraySize(updates) == (sent == 0 ? 4 : 1), "%s", body(s, sent).c_str());
        for (int i = 0; i < cJSON_GetArraySize(updates); i++) {
            const cJSON* rel = cJSON_GetObjectItemCaseSensitive(cJSON_GetArrayItem(updates, i), "relationship");
            const cJSON* at = cJSON_GetObjectItemCaseSensitive(rel, "expiresAt");
            const char* w = sent == 0 ? want[i] : want[3];
            if (!w) {
                CHECK(!at, "update %d sent an expiresAt for none", i);
            } else {
                CHECK(cJSON_IsString(at) && std::strcmp(at->valuestring, w) == 0, "body %d update %d: want %s in %s", sent, i, w,
                      body(s, sent).c_str());
            }
        }
        cJSON_Delete(b);
    }
    CHECK(bob_edits.until(micro).to_string() == "document:readme#editor@user:bob[expiration:2100-01-01T00:00:00.123456Z]", "%s",
          bob_edits.until(micro).to_string().c_str());
    CHECK(bob_edits.until(tenth).to_string() == "document:readme#editor@user:bob[expiration:2101-02-03T04:05:06.7Z]", "%s",
          bob_edits.until(tenth).to_string().c_str());
    CHECK(bob_edits.to_string() == "document:readme#editor@user:bob", "%s", bob_edits.to_string().c_str());
    int sent = fs_count(s);
    for (tupl::Expiration bad : {tupl::Expiration{}, tupl::Expiration{} - 1us, tupl::Expiration(sys_days{10000y / January / 1}),
                                 tupl::Expiration::max()}) {
        tupl::Error e = fails([&] { z.grant(bob_edits.until(bad)); });
        CHECK(e.code() == tupl::Code::invalid_argument && e.reason() == "invalid", "%lld: %s", (long long)bad.time_since_epoch().count(),
              e.what());
    }
    CHECK(fs_count(s) == sent, "%d sent", fs_count(s) - sent);
    fs_stop(s);
}

// A read's expirations, and a sample's, come back exact to the microsecond;
// a bad one throws internal, after the items before it.
static void test_expirations_are_read(void) {
    using namespace std::chrono;
    fakeserver* s = fs_start(
        reply_json, (void*)"{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":"
                           "{\"type\":\"user\",\"id\":\"alice\"},\"expiresAt\":\"2100-01-01T00:00:00.123456Z\"},"
                           "{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":"
                           "{\"type\":\"user\",\"id\":\"bob\"},\"expiresAt\":\"2101-02-03T05:35:06.700000000+01:30\"},"
                           "{\"resource\":{\"type\":\"document\",\"id\":\"c\"},\"relation\":\"viewer\",\"subject\":"
                           "{\"type\":\"user\",\"id\":\"carol\"}}],"
                           "\"writtenAt\":\"w1\",\"orphans\":[{\"count\":1,\"sample\":[{\"resource\":{\"type\":\"document\",\"id\":\"x\"},"
                           "\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"},\"expiresAt\":\"2100-06-01T12:30:00.000Z\"}]}]}");
    tupl::Client z(fs_url(s), nullptr, fast);
    std::vector<tupl::Relationship> got;
    for (const tupl::Relationship& r : z.read(tupl::match("document"))) {
        got.push_back(r);
    }
    CHECK(got.size() == 3, "%zu items", got.size());
    if (got.size() == 3) {
        CHECK(got[0].expires_at == tupl::Expiration(sys_days{2100y / January / 1} + 123456us), "%s", got[0].to_string().c_str());
        CHECK(got[1].expires_at == tupl::Expiration(sys_days{2101y / February / 3} + 4h + 5min + 6s + 700ms), "%s",
              got[1].to_string().c_str());
        CHECK(!got[2].expires_at, "%s", got[2].to_string().c_str());
    }
    tupl::SchemaResult w = z.write_schema("definition user {}", {.force = true});
    CHECK(w.orphans.size() == 1 && w.orphans[0].sample.size() == 1 &&
              w.orphans[0].sample[0].expires_at == tupl::Expiration(sys_days{2100y / June / 1} + 12h + 30min),
          "the sample's expiration");
    fs_stop(s);

    s = fs_start(reply_json, (void*)"{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\","
                                    "\"subject\":{\"type\":\"user\",\"id\":\"alice\"}},{\"resource\":{\"type\":\"document\",\"id\":\"b\"},"
                                    "\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"},"
                                    "\"expiresAt\":\"2100-01-01T00:00:00.123456789Z\"}]}");
    z = tupl::Client(fs_url(s), nullptr, fast);
    std::string items;
    tupl::Error e = fails([&] {
        for (const tupl::Relationship& r : z.read(tupl::match("document"))) {
            items += r.to_string() + " ";
        }
    });
    CHECK(items == "document:a#viewer@user:alice ", "%s", items.c_str());
    CHECK(e.code() == tupl::Code::internal, "%s", e.what());
    fs_stop(s);
}

// The JSON at path ("updates.0.relationship.caveat") in request i's body,
// compact, or "(none)".
static std::string sent_at(fakeserver* s, int i, const char* path) {
    cJSON* b = cJSON_Parse(body(s, i).c_str());
    const cJSON* v = b;
    for (std::string p = path; v && !p.empty();) {
        size_t n = p.find('.');
        std::string key = p.substr(0, n);
        v = cJSON_IsArray(v) ? cJSON_GetArrayItem(v, std::atoi(key.c_str())) : cJSON_GetObjectItemCaseSensitive(v, key.c_str());
        p = n == std::string::npos ? "" : p.substr(n + 1);
    }
    char* text = v ? cJSON_PrintUnformatted(v) : nullptr;
    std::string out = text ? text : "(none)";
    cJSON_free(text);
    cJSON_Delete(b);
    return out;
}

// A caveat goes out with its name and its context as a JSON object, and
// to_string writes it before the expiration; one without a name, or a
// context that isn't an object, is refused before anything is sent.
static void test_caveats_are_sent(void) {
    using namespace std::chrono;
    fakeserver* s = fs_start(reply_json, (void*)"{\"writtenAt\":\"t1\"}");
    tupl::Client z(fs_url(s), nullptr, fast);
    tupl::Relationship named = bob_edits.caveated("on_net");
    tupl::Relationship held = bob_edits.caveated("on_net", R"({"cidr": "10.0.0.0/8"})");
    tupl::Expiration at = sys_days{2100y / January / 1};
    z.write({tupl::touch({bob_edits, named, held}), tupl::delete_({held.until(at)})});
    const char* want[] = {"(none)", "{\"name\":\"on_net\"}", "{\"name\":\"on_net\",\"context\":{\"cidr\":\"10.0.0.0/8\"}}",
                          "{\"name\":\"on_net\",\"context\":{\"cidr\":\"10.0.0.0/8\"}}"};
    for (int i = 0; i < 4; i++) {
        std::string got = sent_at(s, 0, ("updates." + std::to_string(i) + ".relationship.caveat").c_str());
        CHECK(got == want[i], "update %d sent %s, want %s", i, got.c_str(), want[i]);
    }
    CHECK(sent_at(s, 0, "updates.3.relationship.expiresAt") == "\"2100-01-01T00:00:00Z\"", "%s", body(s, 0).c_str());
    CHECK(named.to_string() == "document:readme#editor@user:bob[on_net]", "%s", named.to_string().c_str());
    CHECK(held.until(at).to_string() == "document:readme#editor@user:bob[on_net:{\"cidr\": \"10.0.0.0/8\"}][expiration:2100-01-01T00:00:00Z]",
          "%s", held.until(at).to_string().c_str());
    CHECK(!bob_edits.caveat && named.caveat && named.caveat->name == "on_net" && named.caveat->context.empty(),
          "caveated changed the relationship it was called on, or set the wrong caveat");
    int sent = fs_count(s);
    tupl::Error es[] = {
        fails([&] { z.grant(bob_edits.caveated("", R"({"cidr":"10.0.0.0/8"})")); }),
        fails([&] { z.grant(bob_edits.caveated("")); }),
        fails([&] { z.grant(bob_edits.caveated("on_net", "[1]")); }),
        fails([&] { z.grant(bob_edits.caveated("on_net", "{} {}")); }),
        fails([&] { z.grant(bob_edits.caveated("on_net", std::string("{\"a\":\"b\"}\0x", 11))); }),
    };
    for (const auto& e : es) {
        CHECK(e.code() == tupl::Code::invalid_argument && e.reason() == "invalid", "%s %s", std::string(tupl::name(e.code())).c_str(),
              e.what());
    }
    CHECK(fs_count(s) == sent, "%d sent", fs_count(s) - sent);
    fs_stop(s);
}

static void reply_by_path(const fs_request* req, fs_reply* r, void*) {
    if (std::strstr(req->path, "BulkCheck")) {
        r->body = "{\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"},{\"result\":\"RESULT_HAS_PERMISSION\"}]}";
    } else if (std::strstr(req->path, "LookupSubjects")) {
        r->body = std::strstr(req->body, "\"cursor\":\"\"") ? "{\"subjectIds\":[\"alice\"],\"nextCursor\":\"n\"}" : "{\"subjectIds\":[\"bob\"]}";
    } else if (std::strstr(req->path, "Lookup")) {
        r->body = std::strstr(req->body, "\"cursor\":\"\"") ? "{\"resourceIds\":[\"a\"],\"nextCursor\":\"n\"}" : "{\"resourceIds\":[\"b\"]}";
    } else {
        r->body = "{\"result\":\"RESULT_HAS_PERMISSION\"}";
    }
}

// A request's context goes out as a JSON object: on a check, a decide, each
// check of a check_all, and every page of both lookups; empty sends none.
static void test_contexts_are_sent(void) {
    fakeserver* s = fs_start(reply_by_path, nullptr);
    tupl::Client z(fs_url(s), nullptr, fast);
    const char* ip = R"({"user_ip": "10.1.2.3"})";
    std::string want = R"({"user_ip":"10.1.2.3"})";
    tupl::CheckRequest with = alice_edits.with(ip);
    CHECK(z.check(with), "check");
    CHECK(z.decide(with).result == tupl::Decision::Result::allowed, "decide");
    CHECK(z.check(alice_edits), "check without");
    CHECK(z.check_all({with, alice_edits}) == std::vector<bool>({true, true}), "check_all");
    CHECK(sent_at(s, 0, "context") == want && sent_at(s, 1, "context") == want && sent_at(s, 2, "context") == "(none)",
          "checks sent %s, %s, %s", sent_at(s, 0, "context").c_str(), sent_at(s, 1, "context").c_str(), sent_at(s, 2, "context").c_str());
    CHECK(sent_at(s, 3, "items.0.context") == want && sent_at(s, 3, "items.1.context") == "(none)", "check_all sent %s",
          body(s, 3).c_str());
    std::string got;
    for (const std::string& id : z.lookup(tupl::user("alice").can("view").all("document").with(ip))) {
        got += id + " ";
    }
    for (const tupl::Subject& sub : z.lookup_subjects(tupl::subjects("user").can("view").on("document", "readme").with(ip))) {
        got += sub.to_string() + " ";
    }
    for (const std::string& id : z.lookup(tupl::user("alice").can("view").all("document"))) {
        got += id + " ";
    }
    CHECK(got == "a b user:alice user:bob a b ", "%s", got.c_str());
    for (int i = 4; i < 10; i++) {
        std::string w = i < 8 ? want : "(none)";
        CHECK(sent_at(s, i, "context") == w, "lookup page %d sent %s, want %s", i, sent_at(s, i, "context").c_str(), w.c_str());
    }
    CHECK(alice_edits.context.empty(), "with changed the check it was called on");
    int sent = fs_count(s);
    tupl::Error es[] = {
        fails([&] { z.check(alice_edits.with("[]")); }),
        fails([&] { z.decide(alice_edits.with("null")); }),
        fails([&] { z.check_all({alice_edits, alice_edits.with("{")}); }),
        fails([&] {
            for (const std::string& id : z.lookup(tupl::user("alice").can("view").all("document").with("\"x\""))) {
                got += id;
            }
        }),
        fails([&] {
            for (const tupl::Subject& sub : z.lookup_subjects(tupl::subjects("user").can("view").on("document", "readme").with("7"))) {
                got += sub.to_string();
            }
        }),
        fails([&] { z.check(alice_edits.with(std::string("{}\0x", 4))); }),
    };
    for (const auto& e : es) {
        CHECK(e.code() == tupl::Code::invalid_argument && e.reason() == "invalid", "%s %s", std::string(tupl::name(e.code())).c_str(),
              e.what());
    }
    CHECK(fs_count(s) == sent, "%d sent", fs_count(s) - sent);
    fs_stop(s);
}

// A read's caveats, and a sample's, come back with their names and their
// contexts, compact with the keys sorted, as C reads them.
static void test_caveats_are_read(void) {
    fakeserver* s = fs_start(
        reply_json,
        (void*)"{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":"
               "{\"type\":\"user\",\"id\":\"alice\"},\"caveat\":{\"name\":\"on_net\",\"context\":{\"z\":\"1\",\"cidr\":\"10.0.0.0/8\"}}},"
               "{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"},"
               "\"expiresAt\":\"2100-01-01T00:00:00Z\",\"caveat\":{\"name\":\"on_net\"}},"
               "{\"resource\":{\"type\":\"document\",\"id\":\"c\"},\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"carol\"}}],"
               "\"writtenAt\":\"w1\",\"orphans\":[{\"count\":1,\"sample\":[{\"resource\":{\"type\":\"document\",\"id\":\"x\"},"
               "\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"},\"caveat\":{\"name\":\"on_net\",\"context\":"
               "{\"b\":true,\"a\":[\"x\"]}}}]}]}");
    tupl::Client z(fs_url(s), nullptr, fast);
    std::vector<tupl::Relationship> got;
    for (const tupl::Relationship& r : z.read(tupl::match("document"))) {
        got.push_back(r);
    }
    CHECK(got.size() == 3, "%zu items", got.size());
    if (got.size() == 3) {
        CHECK(got[0].caveat && got[0].caveat->name == "on_net" && got[0].caveat->context == R"({"cidr":"10.0.0.0/8","z":"1"})",
              "%s", got[0].to_string().c_str());
        CHECK(got[1].to_string() == "document:b#viewer@user:bob[on_net][expiration:2100-01-01T00:00:00Z]", "%s",
              got[1].to_string().c_str());
        CHECK(got[1].caveat && got[1].caveat->context.empty(), "%s", got[1].to_string().c_str());
        CHECK(!got[2].caveat, "%s", got[2].to_string().c_str());
    }
    tupl::SchemaResult w = z.write_schema("definition user {}", {.force = true});
    CHECK(w.orphans.size() == 1 && w.orphans[0].sample.size() == 1 &&
              w.orphans[0].sample[0].to_string() == R"(document:x#viewer@user:bob[on_net:{"a":["x"],"b":true}])",
          "the sample's caveat");
    fs_stop(s);

    s = fs_start(reply_json, (void*)"{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\","
                                    "\"subject\":{\"type\":\"user\",\"id\":\"alice\"}},{\"resource\":{\"type\":\"document\",\"id\":\"b\"},"
                                    "\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"},\"caveat\":{\"context\":{}}}]}");
    z = tupl::Client(fs_url(s), nullptr, fast);
    std::string items;
    tupl::Error e = fails([&] {
        for (const tupl::Relationship& r : z.read(tupl::match("document"))) {
            items += r.to_string() + " ";
        }
    });
    CHECK(items == "document:a#viewer@user:alice ", "%s", items.c_str());
    CHECK(e.code() == tupl::Code::internal, "%s", e.what());
    fs_stop(s);
}

// decide tells allowed, denied and conditional apart, with what a
// conditional answer lacks; check and check_all read a conditional answer
// as false.
static void test_decisions(void) {
    struct {
        const char* reply;
        tupl::Decision::Result want;
        std::vector<std::string> missing;
    } rs[] = {
        {"{\"result\":\"RESULT_HAS_PERMISSION\"}", tupl::Decision::Result::allowed, {}},
        {"{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[\"cidr\",\"user_ip\"],\"allowed\":true}",
         tupl::Decision::Result::conditional,
         {"cidr", "user_ip"}},
        {"{\"result\":\"RESULT_CONDITIONAL\"}", tupl::Decision::Result::conditional, {}},
        {"{\"result\":\"RESULT_NO_PERMISSION\",\"missingContext\":[\"user_ip\"]}", tupl::Decision::Result::denied, {}},
        {"{\"result\":\"RESULT_SOMETHING_NEW\"}", tupl::Decision::Result::denied, {}},
    };
    for (const auto& r : rs) {
        std::string bulk = std::string("{\"results\":[") + r.reply + "]}";
        std::string both = std::string(r.reply).substr(0, std::strlen(r.reply) - 1) + ",\"results\":[" + r.reply + "]}";
        fakeserver* s = fs_start(reply_json, (void*)both.c_str());
        tupl::Client z(fs_url(s), nullptr, fast);
        tupl::Decision d = z.decide(alice_edits);
        CHECK(d.result == r.want && d.missing == r.missing, "%s: result %d, %zu missing", r.reply, static_cast<int>(d.result),
              d.missing.size());
        bool allowed = r.want == tupl::Decision::Result::allowed;
        CHECK(z.check(alice_edits) == allowed, "check %s", r.reply);
        CHECK(z.check_all({alice_edits}) == std::vector<bool>({allowed}), "check_all %s", r.reply);
        fs_stop(s);
    }
    fakeserver* s = fs_start(reply_json, (void*)"{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[1]}");
    tupl::Client z(fs_url(s), nullptr, fast);
    tupl::Error e = fails([&] { z.decide(alice_edits); });
    CHECK(e.code() == tupl::Code::internal, "%s", e.what());
    fs_stop(s);
}

// conditional is mapped on every node, nested ones too.
static void test_conditional_explanations(void) {
    fakeserver* s = fs_start(reply_json, (void*)"{\"result\":\"RESULT_CONDITIONAL\",\"explanation\":{\"kind\":\"permission\",\"conditional\":true,\"children\":[{\"kind\":\"union\",\"conditional\":true,\"children\":[{\"kind\":\"relationship\",\"conditional\":true,\"relationship\":\"document:readme#viewer@user:alice[on_net]\"},{\"kind\":\"relationship\",\"conditional\":false},{\"kind\":\"nil\"}]}]}}");
    tupl::Client z(fs_url(s), nullptr, fast);
    tupl::Explained x = z.explain(alice_edits);
    CHECK(!x.allowed && x.explanation && x.explanation->children.size() == 1 && x.explanation->children[0].children.size() == 3,
          "the tree's shape");
    if (x.explanation && x.explanation->children.size() == 1 && x.explanation->children[0].children.size() == 3) {
        const tupl::Explanation& u = x.explanation->children[0];
        CHECK(x.explanation->conditional && u.conditional && u.children[0].conditional && !u.children[1].conditional &&
                  !u.children[2].conditional,
              "conditional: root %d, union %d, its children %d %d %d", x.explanation->conditional, u.conditional,
              u.children[0].conditional, u.children[1].conditional, u.children[2].conditional);
    }
    fs_stop(s);
}

static void test_subjects(void) {
    fakeserver* s = fs_start(reply_json, (void*)"{\"subjectIds\":[\"alice\"],\"everyoneElse\":true}");
    tupl::Client z(fs_url(s), nullptr, fast);
    std::string got;
    for (const tupl::Subject& sub : z.lookup_subjects(tupl::subjects("user").can("view").on("document", "readme"))) {
        got += sub.to_string() + " ";
    }
    CHECK(got == "user:alice user:* ", "%s", got.c_str());
    CHECK(tupl::everyone("user").to_string() == "user:*", "everyone");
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
        T(test_legacy_decision),
        T(test_deny_unless_explicit),
        T(test_http_errors),
        T(test_shared_denials),
        T(test_typed_results),
        T(test_expirations_are_sent),
        T(test_expirations_are_read),
        T(test_caveats_are_sent),
        T(test_contexts_are_sent),
        T(test_caveats_are_read),
        T(test_decisions),
        T(test_conditional_explanations),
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
