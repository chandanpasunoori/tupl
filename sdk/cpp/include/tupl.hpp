// tupl for C++: a C++20 wrapper over the C client (sdk/c). Every rule of the
// C client applies as it is: retries, timeouts, connections, and how
// replies are read. See sdk/c/include/tupl.h.
//
//   tupl::Client z("http://localhost:8080", std::getenv("TUPL_KEY"));
//   tupl::Token tok = z.grant(tupl::user("alice").as("editor").on("document", "readme"));
//   bool ok = z.using_(tupl::at_least(tok)).check(tupl::user("alice").can("edit").on("document", "readme"));
//   for (const std::string& id : z.lookup(tupl::user("alice").can("view").all("document"))) { ... }
//
// Every failure throws tupl::Error. A check is allowed only when the server
// answers RESULT_HAS_PERMISSION; any error throws, so no "allowed" comes
// from a failed call.
//
// Threads: a Client may be used by many threads at once, and its copies
// share one C client. A range belongs to one thread at a time.
#ifndef TUPL_HPP
#define TUPL_HPP

#include <chrono>
#include <cstddef>
#include <cstdint>
#include <iterator>
#include <memory>
#include <optional>
#include <stdexcept>
#include <string>
#include <string_view>
#include <vector>

extern "C" {
struct tupl_client;
struct tupl_iter;
}

namespace tupl {

// The kind of an error, as the server reports it.
enum class Code {
    ok,
    canceled,
    unknown,
    invalid_argument,
    deadline_exceeded,
    not_found,
    already_exists,
    permission_denied,
    resource_exhausted,
    failed_precondition,
    aborted,
    out_of_range,
    unimplemented,
    internal,
    unavailable,
    data_loss,
    unauthenticated,
};

// The code's wire name, such as "failed_precondition".
std::string_view name(Code code) noexcept;

// What went wrong. reason names the specific error when a code covers
// several: precondition, no_schema, orphans, ... what() never holds a key or
// a URL.
class Error : public std::runtime_error {
  public:
    Error(Code code, const std::string& message, std::string reason = {}, std::string request_id = {});
    Code code() const noexcept { return code_; }
    const std::string& reason() const noexcept { return reason_; }
    const std::string& request_id() const noexcept { return request_id_; }

  private:
    Code code_;
    std::string reason_;
    std::string request_id_;
};

// An opaque revision token: what a write returns.
using Token = std::string;

struct Object {
    std::string type;
    std::string id;
};

// A subject: an object, every object of a type (id "*"), or a subject set
// (with a relation, as in team:eng#member).
struct Subject {
    std::string type;
    std::string id;
    std::string relation;
    std::string to_string() const;
};

// A caveat a relationship holds under: the name of a caveat in the schema,
// and the context stored with it, the text of a JSON object such as
// {"cidr":"10.0.0.0/8"}, or empty for none. A write refuses a context that
// isn't one JSON object with invalid_argument; the server refuses a caveat
// the relation doesn't allow. A read gives the context compact, with its
// keys sorted.
struct Caveat {
    std::string name;
    std::string context = {};
};

// When a relationship stops counting: a time in UTC, to the microsecond.
// On libc++ it is std::chrono::system_clock::time_point; where that clock is
// finer, floor or round a time to microseconds first.
using Expiration = std::chrono::sys_time<std::chrono::microseconds>;

struct Relationship {
    Object resource;
    std::string relation;
    Subject subject;
    // When it stops counting, where the schema allows that; empty for never.
    // A write refuses one at or before 1970, or past the year 9999, with
    // invalid_argument; the server refuses one that has already passed.
    std::optional<Expiration> expires_at = std::nullopt;
    // The condition it holds under, where the schema allows that; empty for
    // none. A write refuses one without a name with invalid_argument.
    std::optional<Caveat> caveat = std::nullopt;
    // The relationship, stopping at t: grant(user("carol").as("viewer").on("document", "readme").until(t)).
    Relationship until(Expiration t) const;
    // The relationship, under caveat name with context stored with it (the
    // text of a JSON object, or empty for none):
    // grant(user("alice").as("viewer").on("document", "readme").caveated("on_net", R"({"cidr":"10.0.0.0/8"})")).
    Relationship caveated(std::string_view name, std::string_view context = {}) const;
    // document:readme#owner@user:alice, then [on_net] or
    // [on_net:{"cidr":"10.0.0.0/8"}] under a caveat (its context as it is
    // held), and [expiration:2026-12-31T00:00:00Z] when it expires.
    std::string to_string() const;
};

// A request's context gives caveats' parameters: the text of a JSON object,
// such as {"user_ip":"10.1.2.3"}; empty, the default, sends none. Where a
// relationship stores a value for the same parameter, the stored one wins.
// One that isn't a JSON object throws invalid_argument, and nothing is sent.
struct CheckRequest {
    Object resource;
    std::string permission;
    Subject subject;
    // Another system's decision for the same question; empty sends none.
    std::optional<bool> legacy_allowed = std::nullopt;
    // Caveats' parameters; empty sends none.
    std::string context = {};
    // The check, carrying another system's decision for the same question,
    // such as the system tupl replaces. The answer doesn't change: the
    // server compares the two, counts the outcome and logs a disagreement.
    CheckRequest compared_with(bool allowed) const;
    // The check, with caveats' parameters:
    // user("alice").can("view").on("document", "readme").with(R"({"user_ip":"10.1.2.3"})").
    // A caveat they don't decide makes the answer conditional, which decide
    // tells apart from a denial.
    CheckRequest with(std::string_view context) const;
};

// A lookup gives only what is allowed, never what a caveat leaves
// conditional.
struct LookupRequest {
    std::string resource_type;
    std::string permission;
    Subject subject;
    // Caveats' parameters; empty sends none.
    std::string context = {};
    // The lookup, with caveats' parameters.
    LookupRequest with(std::string_view context) const;
};

struct SubjectsRequest {
    Object resource;
    std::string permission;
    std::string subject_type;
    // Caveats' parameters; empty sends none.
    std::string context = {};
    // The lookup, with caveats' parameters.
    SubjectsRequest with(std::string_view context) const;
};

// What a check decides: allowed, denied, or conditional, when a caveat the
// request's context doesn't decide stands in the way.
struct Decision {
    enum class Result { denied, allowed, conditional };
    Result result = Result::denied;
    // For a conditional one, the parameters the context lacks, sorted.
    std::vector<std::string> missing;
};

// The subject part of a filter. No relation matches any; "" only plain
// subjects.
struct SubjectFilter {
    std::string type;
    std::string id;
    std::optional<std::string> relation;
    bool non_wildcard = false;
};

// Selects relationships; empty fields match anything.
struct Filter {
    std::string resource_type;
    std::string resource_id;
    std::string relation;
    std::optional<SubjectFilter> subject;
};

// Builds checks, relationships and lookups about a subject.
class Asking {
  public:
    Asking(Subject s, std::string permission) : subject_(std::move(s)), permission_(std::move(permission)) {}
    CheckRequest on(std::string_view type, std::string_view id) const;
    // Every resource of a type the subject has the permission on.
    LookupRequest all(std::string_view resource_type) const;

  private:
    Subject subject_;
    std::string permission_;
};

class Granting {
  public:
    Granting(Subject s, std::string relation) : subject_(std::move(s)), relation_(std::move(relation)) {}
    Relationship on(std::string_view type, std::string_view id) const;

  private:
    Subject subject_;
    std::string relation_;
};

class SubjectsAsking {
  public:
    SubjectsAsking(std::string type, std::string permission) : type_(std::move(type)), permission_(std::move(permission)) {}
    SubjectsRequest on(std::string_view type, std::string_view id) const;

  private:
    std::string type_;
    std::string permission_;
};

class SubjectsOf {
  public:
    explicit SubjectsOf(std::string type) : type_(std::move(type)) {}
    SubjectsAsking can(std::string_view permission) const { return {type_, std::string(permission)}; }

  private:
    std::string type_;
};

// A subject that starts a builder: user("alice").can("edit").on("document", "readme").
class SubjectRef : public Subject {
  public:
    SubjectRef(std::string type, std::string id, std::string relation = {})
        : Subject{std::move(type), std::move(id), std::move(relation)} {}
    // The subject set of the holders of relation on this object, such as team:eng#member.
    SubjectRef rel(std::string_view relation) const { return {type, id, std::string(relation)}; }
    Asking can(std::string_view permission) const { return {*this, std::string(permission)}; }
    Granting as(std::string_view relation) const { return {*this, std::string(relation)}; }
};

// The subject user:id.
SubjectRef user(std::string_view id);
// The subject type:id.
SubjectRef object(std::string_view type, std::string_view id);
// type:*, every subject of a type. It can be granted where the schema
// allows it, and can't be checked.
SubjectRef everyone(std::string_view type);
// Starts a subject lookup: subjects("user").can("view").on("document", "readme").
SubjectsOf subjects(std::string_view type);
// A filter on a resource type, id and relation; empty parts match anything.
Filter match(std::string_view resource_type, std::string_view resource_id = {}, std::string_view relation = {});

// How fresh a read must be.
struct Consistency {
    enum class Mode { latest, at_least, exact, full };
    Mode mode = Mode::latest;
    Token token;
};
// A recent revision; the default.
Consistency latest();
// At least as fresh as the token.
Consistency at_least(Token token);
// Exactly the token's revision.
Consistency exact(Token token);
// The head.
Consistency full();

// One part of an atomic write.
struct WriteOp {
    enum class Kind { touch, create, delete_, require, forbid, ensure, ensure_none };
    Kind kind;
    std::vector<Relationship> relationships;
    Filter filter;
};
// Writes relationships, leaving existing ones in place.
WriteOp touch(std::vector<Relationship> rels);
// Writes relationships and fails if any exists.
WriteOp create(std::vector<Relationship> rels);
// Removes relationships; missing ones are ignored. (delete is a C++ keyword.)
WriteOp delete_(std::vector<Relationship> rels);
// Fails the write unless f matches before it.
WriteOp require(Filter f);
// Fails the write if f matches before it.
WriteOp forbid(Filter f);
// Fails the write unless f matches after it.
WriteOp ensure(Filter f);
// Fails the write if f matches after it.
WriteOp ensure_none(Filter f);

// How a check was decided: for an allowed check, the relationships that
// grant access; for a denied one, where each path stopped. A conditional
// node is neither allowed nor denied: it rests on a caveat the context
// leaves undecided, or one that failed.
struct Explanation {
    std::string kind;
    bool allowed = false;
    Object object;
    std::string relation;
    std::string expr;
    std::string relationship; // for relationship and wildcard nodes
    std::string note;
    std::vector<Explanation> children;
    int more = 0; // children not listed
    bool conditional = false;
};

struct Explained {
    bool allowed = false;
    std::optional<Explanation> explanation;
};

// The expansion of a relation or permission.
struct Tree {
    std::string kind;
    Object object;
    std::string relation;
    std::string expr;
    std::vector<Subject> subjects;
    std::vector<Tree> children;
};

struct SchemaRead {
    std::string schema;
    Token token;
};

struct SchemaOptions {
    bool force = false;   // write even if stored relationships are orphaned
    bool dry_run = false; // report what the write would do without writing
};

// One kind of stored relationship a schema change strands.
struct Orphans {
    std::string reason;
    Filter filter;
    int count = 0;
    std::vector<Relationship> sample; // the first few, in key order
};

struct SchemaResult {
    Token token; // empty for a dry run
    std::vector<std::string> warnings;
    std::vector<Orphans> orphans;
    std::int64_t total_orphans = 0;
};

// Zero takes the default; a negative value is invalid_argument. Durations
// too long for the C client saturate.
struct Options {
    std::chrono::milliseconds timeout{0};       // each request; default 10s
    int page_size = 0;                          // each page of a range; default the server's maximum
    std::chrono::milliseconds retry_backoff{0}; // the first retry's maximum wait; default 100ms
};

namespace detail {
struct IterDeleter {
    void operator()(tupl_iter* it) const noexcept;
};
} // namespace detail

// A paged read: a single-pass input range. Pages are fetched as it goes. An
// error throws from begin() or ++, and then the range is over: a loop that
// catches and goes on gets nothing more, and nothing more is sent. A second
// begin() goes on from where the range is; it never starts again. Moving a
// range after begin() leaves its iterators pointing at the moved-from one,
// as istream_view's do.
template <class T>
class Range {
  public:
    class iterator {
      public:
        using value_type = T;
        using difference_type = std::ptrdiff_t;
        using iterator_concept = std::input_iterator_tag;

        iterator() = default;
        const T& operator*() const { return r_->item_; }
        const T* operator->() const { return &r_->item_; }
        iterator& operator++() {
            r_->next();
            return *this;
        }
        void operator++(int) { ++*this; }
        friend bool operator==(const iterator& i, std::default_sentinel_t) { return !i.r_ || i.r_->done_; }

      private:
        friend class Range;
        explicit iterator(Range* r) : r_(r) {}
        Range* r_ = nullptr;
    };

    iterator begin() {
        if (!started_) {
            started_ = true;
            next();
        }
        return iterator(this);
    }
    std::default_sentinel_t end() const noexcept { return {}; }

    Range(Range&&) noexcept = default;
    Range& operator=(Range&&) noexcept = default;

  private:
    friend class Client;
    Range(std::shared_ptr<tupl_client> c, tupl_iter* it) : client_(std::move(c)), it_(it) {}
    void next();

    // client_ is destroyed after it_, which points into it.
    std::shared_ptr<tupl_client> client_;
    std::unique_ptr<tupl_iter, detail::IterDeleter> it_;
    T item_{};
    bool started_ = false;
    bool done_ = false;
};

extern template class Range<Relationship>;
extern template class Range<std::string>;
extern template class Range<Subject>;

// A client of a tupl server. Copies share one C client, and so do the views
// using_ and with_deadline return. A moved-from client throws
// invalid_argument and sends nothing.
class Client {
  public:
    // A bad URL or key throws invalid_argument (reason invalid). key may be
    // empty, or nullptr for the const char* form, for none: so
    // std::getenv's result can be passed as it is.
    Client(std::string_view url, std::string_view key, Options opts = {});
    Client(std::string_view url, const char* key = nullptr, Options opts = {});

    // A view whose reads have this consistency.
    Client using_(Consistency c) const; // using is a C++ keyword
    // A view whose calls end by this time, if that's sooner than the timeout.
    Client with_deadline(std::chrono::steady_clock::time_point deadline) const;

    // True only when allowed: a conditional answer is false, as a denial is.
    bool check(const CheckRequest& r) const;
    // A check that tells a denial from a conditional answer:
    // RESULT_HAS_PERMISSION is allowed, RESULT_CONDITIONAL conditional, with
    // the parameters the context lacks, and anything else denied.
    Decision decide(const CheckRequest& r) const;
    // Answers several requests at one revision, each true only when allowed;
    // fails if any fails.
    std::vector<bool> check_all(const std::vector<CheckRequest>& rs) const;
    Explained explain(const CheckRequest& r) const;
    Token grant(const Relationship& r) const;
    Token grant(const std::vector<Relationship>& rs) const;
    Token revoke(const Relationship& r) const;
    Token revoke(const std::vector<Relationship>& rs) const;
    Token write(const std::vector<WriteOp>& ops) const;
    // The relationships that match f, in key order.
    Range<Relationship> read(const Filter& f) const;
    // The ids of the resources the request's subject has the permission on.
    Range<std::string> lookup(const LookupRequest& r) const;
    // The subjects that have the permission; a last one with id * means
    // every other subject of the type has it too.
    Range<Subject> lookup_subjects(const SubjectsRequest& r) const;
    Tree expand(std::string_view type, std::string_view id, std::string_view relation) const;
    SchemaRead read_schema() const;
    SchemaResult write_schema(std::string_view schema, SchemaOptions o = {}) const;

  private:
    tupl_client* get() const;

    std::shared_ptr<tupl_client> c_;
    Consistency consistency_;
    std::optional<std::chrono::steady_clock::time_point> deadline_;
};

} // namespace tupl

#endif
