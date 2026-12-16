#include "tupl.hpp"

#include <cstdint>
#include <cstdio>
#include <type_traits>

#include "../../c/include/tupl.h"

namespace tupl {

static_assert(static_cast<int>(Code::unauthenticated) == TUPL_UNAUTHENTICATED, "tupl::Code follows tupl_code");
static_assert(static_cast<int>(Code::failed_precondition) == TUPL_FAILED_PRECONDITION, "tupl::Code follows tupl_code");

std::string_view name(Code code) noexcept {
    return tupl_code_name(static_cast<tupl_code>(code));
}

Error::Error(Code code, const std::string& message, std::string reason, std::string request_id)
    : std::runtime_error(message), code_(code), reason_(std::move(reason)), request_id_(std::move(request_id)) {}

namespace {

const char* const url_message = "the URL must be http:// or https:// with a host, and no user, password, query or fragment";
const char* const key_message =
    "the key must be visible ASCII, with no space or control character; a key read from a file may end in a newline";

[[noreturn]] void raise(const tupl_error& e) {
    throw Error(static_cast<Code>(e.code), e.message, e.reason, e.request_id);
}

void must(tupl_code c, const tupl_error& e) {
    if (c != TUPL_OK) {
        raise(e);
    }
}

// The C client takes strings that end at a NUL, so a NUL inside one would
// cut it short: an id "doc\0x" would become "doc". Refused instead.
const char* cs(const std::string& s) {
    if (s.find('\0') != std::string::npos) {
        throw Error(Code::invalid_argument, "a string holds a NUL character, which would cut it short", "invalid");
    }
    return s.c_str();
}

tupl_object c_object(const Object& o) {
    return {cs(o.type), cs(o.id)};
}

tupl_subject c_subject(const Subject& s) {
    return {cs(s.type), cs(s.id), cs(s.relation)};
}

// A context for C: NULL, none, for an empty one. C checks it's a JSON object.
const char* c_context(const std::string& context) {
    return context.empty() ? TUPL_NO_CONTEXT : cs(context);
}

tupl_relationship c_relationship(const Relationship& r) {
    int64_t expires_us = TUPL_NO_EXPIRATION;
    if (r.expires_at) {
        expires_us = r.expires_at->time_since_epoch().count();
        // C reads 0 as none, so the epoch itself must be refused here, not
        // sent as a relationship that never expires. C refuses the rest.
        if (expires_us <= 0) {
            throw Error(Code::invalid_argument, "an expiration must be after 1970 and before the year 10000", "invalid");
        }
    }
    tupl_caveat caveat = TUPL_NO_CAVEAT;
    if (r.caveat) {
        // C reads an empty name as no caveat: a caveat set without one is
        // refused here, never sent as a relationship without its condition.
        if (r.caveat->name.empty()) {
            throw Error(Code::invalid_argument, "a caveat needs its name", "invalid");
        }
        caveat = {cs(r.caveat->name), c_context(r.caveat->context)};
    }
    return {c_object(r.resource), cs(r.relation), c_subject(r.subject), expires_us, caveat};
}

tupl_check_request c_check(const CheckRequest& r) {
    tupl_legacy legacy = !r.legacy_allowed ? TUPL_LEGACY_NONE : *r.legacy_allowed ? TUPL_LEGACY_ALLOWED : TUPL_LEGACY_DENIED;
    return {c_object(r.resource), cs(r.permission), c_subject(r.subject), legacy, c_context(r.context)};
}

// A filter and its subject, which the filter points at: filled in place,
// never copied after.
struct CFilter {
    tupl_subject_filter subject{};
    tupl_filter filter{};
};

void fill(CFilter& c, const Filter& f) {
    c.filter = {cs(f.resource_type), cs(f.resource_id), cs(f.relation), nullptr};
    if (f.subject) {
        c.subject = {cs(f.subject->type), cs(f.subject->id), f.subject->relation ? cs(*f.subject->relation) : nullptr,
                     f.subject->non_wildcard};
        c.filter.subject = &c.subject;
    }
}

Object object_of(const tupl_object& o) {
    return {o.type, o.id};
}

Subject subject_of(const tupl_subject& s) {
    return {s.type, s.id, s.relation ? s.relation : ""};
}

Relationship relationship_of(const tupl_relationship& r) {
    Relationship out{object_of(r.resource), r.relation, subject_of(r.subject)};
    if (r.expires_us != TUPL_NO_EXPIRATION) {
        out.expires_at = Expiration(std::chrono::microseconds(r.expires_us));
    }
    if (r.caveat.name && *r.caveat.name) {
        out.caveat = Caveat{r.caveat.name, r.caveat.context ? r.caveat.context : ""};
    }
    return out;
}

// t as RFC 3339 in UTC, the fraction without trailing zeros.
std::string time_text(Expiration t) {
    using namespace std::chrono;
    auto day = floor<days>(t);
    year_month_day ymd(day);
    hh_mm_ss<microseconds> hms(t - day);
    char buf[64];
    int n = std::snprintf(buf, sizeof buf, "%04d-%02u-%02uT%02lld:%02lld:%02lld", static_cast<int>(ymd.year()),
                          static_cast<unsigned>(ymd.month()), static_cast<unsigned>(ymd.day()),
                          static_cast<long long>(hms.hours().count()), static_cast<long long>(hms.minutes().count()),
                          static_cast<long long>(hms.seconds().count()));
    long long frac = hms.subseconds().count();
    if (frac != 0) {
        int width = 6;
        for (; frac % 10 == 0; frac /= 10) {
            width--;
        }
        n += std::snprintf(buf + n, sizeof buf - static_cast<size_t>(n), ".%0*lld", width, frac);
    }
    std::snprintf(buf + n, sizeof buf - static_cast<size_t>(n), "Z");
    return buf;
}

Filter filter_of(const tupl_filter& f) {
    Filter out{f.resource_type, f.resource_id, f.relation, std::nullopt};
    if (f.subject) {
        out.subject = SubjectFilter{f.subject->type, f.subject->id,
                                    f.subject->relation ? std::optional<std::string>(f.subject->relation) : std::nullopt,
                                    f.subject->non_wildcard};
    }
    return out;
}

Explanation explanation_of(const tupl_explanation& e) {
    Explanation out{e.kind, e.allowed, object_of(e.object), e.relation, e.expr, e.relationship, e.note, {}, e.more, e.conditional};
    out.children.reserve(e.n_children);
    for (size_t i = 0; i < e.n_children; i++) {
        out.children.push_back(explanation_of(e.children[i]));
    }
    return out;
}

Tree tree_of(const tupl_tree& t) {
    Tree out{t.kind, object_of(t.object), t.relation, t.expr, {}, {}};
    for (size_t i = 0; i < t.n_subjects; i++) {
        out.subjects.push_back(subject_of(t.subjects[i]));
    }
    out.children.reserve(t.n_children);
    for (size_t i = 0; i < t.n_children; i++) {
        out.children.push_back(tree_of(t.children[i]));
    }
    return out;
}

// How long the C client may take: the views' deadline as time left, on its
// own clock. A deadline already past is 1, so the call fails at once.
int64_t deadline_ms(const std::optional<std::chrono::steady_clock::time_point>& d) {
    if (!d) {
        return 0;
    }
    int64_t now = tupl_now_ms();
    auto at = std::chrono::steady_clock::now();
    if (*d <= at) {
        return 1;
    }
    int64_t left = std::chrono::duration_cast<std::chrono::milliseconds>(*d - at).count();
    return now > INT64_MAX - left ? INT64_MAX : now + left;
}

// Zeroes a copy of the key before it's freed, as the C client does its own.
void scrub(std::string& s) {
    volatile char* p = s.data();
    for (size_t i = 0; i < s.size(); i++) {
        p[i] = 0;
    }
}

} // namespace

void detail::IterDeleter::operator()(tupl_iter* it) const noexcept {
    tupl_iter_free(it);
}

std::string Subject::to_string() const {
    return type + ":" + id + (relation.empty() ? "" : "#" + relation);
}

std::string Relationship::to_string() const {
    std::string out = resource.type + ":" + resource.id + "#" + relation + "@" + subject.to_string();
    if (caveat) {
        out += "[" + caveat->name + (caveat->context.empty() ? "" : ":" + caveat->context) + "]";
    }
    if (expires_at) {
        out += "[expiration:" + time_text(*expires_at) + "]";
    }
    return out;
}

Relationship Relationship::until(Expiration t) const {
    Relationship r = *this;
    r.expires_at = t;
    return r;
}

Relationship Relationship::caveated(std::string_view name, std::string_view context) const {
    Relationship r = *this;
    r.caveat = Caveat{std::string(name), std::string(context)};
    return r;
}

CheckRequest Asking::on(std::string_view type, std::string_view id) const {
    return {{std::string(type), std::string(id)}, permission_, subject_};
}

CheckRequest CheckRequest::compared_with(bool allowed) const {
    CheckRequest c = *this;
    c.legacy_allowed = allowed;
    return c;
}

CheckRequest CheckRequest::with(std::string_view context) const {
    CheckRequest c = *this;
    c.context = context;
    return c;
}

LookupRequest LookupRequest::with(std::string_view context) const {
    LookupRequest l = *this;
    l.context = context;
    return l;
}

SubjectsRequest SubjectsRequest::with(std::string_view context) const {
    SubjectsRequest l = *this;
    l.context = context;
    return l;
}

LookupRequest Asking::all(std::string_view resource_type) const {
    return {std::string(resource_type), permission_, subject_};
}

Relationship Granting::on(std::string_view type, std::string_view id) const {
    return {{std::string(type), std::string(id)}, relation_, subject_};
}

SubjectsRequest SubjectsAsking::on(std::string_view type, std::string_view id) const {
    return {{std::string(type), std::string(id)}, permission_, type_};
}

SubjectRef user(std::string_view id) {
    return {"user", std::string(id)};
}

SubjectRef object(std::string_view type, std::string_view id) {
    return {std::string(type), std::string(id)};
}

SubjectRef everyone(std::string_view type) {
    return {std::string(type), "*"};
}

SubjectsOf subjects(std::string_view type) {
    return SubjectsOf(std::string(type));
}

Filter match(std::string_view resource_type, std::string_view resource_id, std::string_view relation) {
    return {std::string(resource_type), std::string(resource_id), std::string(relation), std::nullopt};
}

Consistency latest() {
    return {Consistency::Mode::latest, {}};
}

Consistency at_least(Token token) {
    return {Consistency::Mode::at_least, std::move(token)};
}

Consistency exact(Token token) {
    return {Consistency::Mode::exact, std::move(token)};
}

Consistency full() {
    return {Consistency::Mode::full, {}};
}

WriteOp touch(std::vector<Relationship> rels) {
    return {WriteOp::Kind::touch, std::move(rels), {}};
}

WriteOp create(std::vector<Relationship> rels) {
    return {WriteOp::Kind::create, std::move(rels), {}};
}

WriteOp delete_(std::vector<Relationship> rels) {
    return {WriteOp::Kind::delete_, std::move(rels), {}};
}

WriteOp require(Filter f) {
    return {WriteOp::Kind::require, {}, std::move(f)};
}

WriteOp forbid(Filter f) {
    return {WriteOp::Kind::forbid, {}, std::move(f)};
}

WriteOp ensure(Filter f) {
    return {WriteOp::Kind::ensure, {}, std::move(f)};
}

WriteOp ensure_none(Filter f) {
    return {WriteOp::Kind::ensure_none, {}, std::move(f)};
}

template <class T>
void Range<T>::next() {
    if (done_) {
        return;
    }
    const char* item = nullptr;
    tupl_error err;
    tupl_code c = tupl_next(it_.get(), &item, &err);
    if (c != TUPL_OK) {
        done_ = true;
        raise(err);
    }
    if (!item) {
        done_ = true;
        return;
    }
    if constexpr (std::is_same_v<T, Relationship>) {
        item_ = relationship_of(*tupl_item_relationship(it_.get()));
    } else if constexpr (std::is_same_v<T, Subject>) {
        item_ = subject_of(*tupl_item_subject(it_.get()));
    } else {
        item_ = item;
    }
}

template class Range<Relationship>;
template class Range<std::string>;
template class Range<Subject>;

namespace {

// The C client for url and key (NULL for none), checked first for a NUL in
// the URL, as C checks the URL before the key.
std::shared_ptr<tupl_client> open(std::string_view url, const char* key, Options opts) {
    if (url.find('\0') != std::string_view::npos) {
        throw Error(Code::invalid_argument, url_message, "invalid");
    }
    std::string u(url);
    tupl_options o{opts.timeout.count(), opts.page_size, opts.retry_backoff.count()};
    tupl_error err;
    tupl_client* z = tupl_client_new(u.c_str(), key, &o, &err);
    if (!z) {
        raise(err);
    }
    return std::shared_ptr<tupl_client>(z, tupl_client_free);
}

} // namespace

Client::Client(std::string_view url, std::string_view key, Options opts) {
    if (url.find('\0') != std::string_view::npos) {
        throw Error(Code::invalid_argument, url_message, "invalid");
    }
    if (key.find('\0') != std::string_view::npos) {
        throw Error(Code::invalid_argument, key_message, "invalid");
    }
    std::string k(key);
    try {
        c_ = open(url, k.empty() ? nullptr : k.c_str(), opts);
    } catch (...) {
        scrub(k);
        throw;
    }
    scrub(k);
}

Client::Client(std::string_view url, const char* key, Options opts) : c_(open(url, key, opts)) {}

tupl_client* Client::get() const {
    if (!c_) {
        throw Error(Code::invalid_argument, "the client was moved from", "invalid");
    }
    return c_.get();
}

Client Client::using_(Consistency c) const {
    Client v = *this;
    v.consistency_ = std::move(c);
    return v;
}

Client Client::with_deadline(std::chrono::steady_clock::time_point deadline) const {
    Client v = *this;
    v.deadline_ = deadline;
    return v;
}

namespace {

// The C form of a call: the view's consistency and deadline. token points
// into c, which outlives the call.
tupl_call c_call(const Consistency& c, const std::optional<std::chrono::steady_clock::time_point>& d) {
    tupl_call k{};
    switch (c.mode) {
    case Consistency::Mode::latest:
        k.consistency = TUPL_LATEST;
        break;
    case Consistency::Mode::at_least:
        k.consistency = TUPL_AT_LEAST;
        break;
    case Consistency::Mode::exact:
        k.consistency = TUPL_EXACT;
        break;
    case Consistency::Mode::full:
        k.consistency = TUPL_FULL;
        break;
    }
    k.token = c.token.empty() ? nullptr : cs(c.token);
    k.deadline_ms = deadline_ms(d);
    return k;
}

} // namespace

bool Client::check(const CheckRequest& r) const {
    tupl_client* z = get();
    tupl_check_request req = c_check(r);
    tupl_call k = c_call(consistency_, deadline_);
    bool allowed = false;
    tupl_error err;
    must(tupl_check(z, &k, &req, &allowed, &err), err);
    return allowed;
}

Decision Client::decide(const CheckRequest& r) const {
    tupl_client* z = get();
    tupl_check_request req = c_check(r);
    tupl_call k = c_call(consistency_, deadline_);
    tupl_decision* d = nullptr;
    tupl_error err;
    must(tupl_decide(z, &k, &req, &d, &err), err);
    std::unique_ptr<tupl_decision, void (*)(tupl_decision*)> owned(d, tupl_decision_free);
    Decision out;
    switch (d->result) {
    case TUPL_ALLOWED:
        out.result = Decision::Result::allowed;
        break;
    case TUPL_CONDITIONAL:
        out.result = Decision::Result::conditional;
        out.missing.assign(d->missing, d->missing + d->n_missing);
        break;
    default:
        out.result = Decision::Result::denied;
        break;
    }
    return out;
}

std::vector<bool> Client::check_all(const std::vector<CheckRequest>& rs) const {
    tupl_client* z = get();
    std::vector<tupl_check_request> reqs;
    reqs.reserve(rs.size());
    for (const auto& r : rs) {
        reqs.push_back(c_check(r));
    }
    tupl_call k = c_call(consistency_, deadline_);
    std::unique_ptr<bool[]> allowed(new bool[rs.size() + 1]());
    tupl_error err;
    must(tupl_check_all(z, &k, reqs.data(), reqs.size(), allowed.get(), &err), err);
    return std::vector<bool>(allowed.get(), allowed.get() + rs.size());
}

Explained Client::explain(const CheckRequest& r) const {
    tupl_client* z = get();
    tupl_check_request req = c_check(r);
    tupl_call k = c_call(consistency_, deadline_);
    bool allowed = false;
    tupl_explanation* e = nullptr;
    tupl_error err;
    must(tupl_explain(z, &k, &req, &allowed, &e, &err), err);
    std::unique_ptr<tupl_explanation, void (*)(tupl_explanation*)> owned(e, tupl_explanation_free);
    Explained out{allowed, std::nullopt};
    if (e) {
        out.explanation = explanation_of(*e);
    }
    return out;
}

Token Client::grant(const Relationship& r) const {
    return grant(std::vector<Relationship>{r});
}

Token Client::grant(const std::vector<Relationship>& rs) const {
    return write({touch(rs)});
}

Token Client::revoke(const Relationship& r) const {
    return revoke(std::vector<Relationship>{r});
}

Token Client::revoke(const std::vector<Relationship>& rs) const {
    return write({delete_(rs)});
}

Token Client::write(const std::vector<WriteOp>& ops) const {
    tupl_client* z = get();
    // Every pointer the C ops hold points into these, sized once.
    std::vector<std::vector<tupl_relationship>> rels(ops.size());
    std::vector<CFilter> filters(ops.size());
    std::vector<tupl_write_op> cops(ops.size());
    for (size_t i = 0; i < ops.size(); i++) {
        const WriteOp& o = ops[i];
        for (const auto& r : o.relationships) {
            rels[i].push_back(c_relationship(r));
        }
        fill(filters[i], o.filter);
        static const tupl_op_kind kinds[] = {TUPL_TOUCH, TUPL_CREATE, TUPL_DELETE, TUPL_REQUIRE, TUPL_FORBID, TUPL_ENSURE, TUPL_ENSURE_NONE};
        auto kind = static_cast<size_t>(o.kind);
        if (kind >= sizeof kinds / sizeof kinds[0]) {
            throw Error(Code::invalid_argument, "an unknown write op", "invalid");
        }
        cops[i] = {kinds[kind], rels[i].data(), rels[i].size(), &filters[i].filter};
    }
    tupl_call k = c_call(consistency_, deadline_);
    tupl_token tok;
    tupl_error err;
    must(tupl_write(z, &k, cops.data(), cops.size(), &tok, &err), err);
    return tok.s;
}

Range<Relationship> Client::read(const Filter& f) const {
    tupl_client* z = get();
    CFilter cf;
    fill(cf, f);
    tupl_call k = c_call(consistency_, deadline_);
    tupl_iter* it = tupl_read(z, &k, &cf.filter);
    if (!it) {
        throw Error(Code::internal, "out of memory");
    }
    return Range<Relationship>(c_, it);
}

Range<std::string> Client::lookup(const LookupRequest& r) const {
    tupl_client* z = get();
    tupl_lookup_request req{cs(r.resource_type), cs(r.permission), c_subject(r.subject), c_context(r.context)};
    tupl_call k = c_call(consistency_, deadline_);
    tupl_iter* it = tupl_lookup(z, &k, &req);
    if (!it) {
        throw Error(Code::internal, "out of memory");
    }
    return Range<std::string>(c_, it);
}

Range<Subject> Client::lookup_subjects(const SubjectsRequest& r) const {
    tupl_client* z = get();
    tupl_subjects_request req{c_object(r.resource), cs(r.permission), cs(r.subject_type), c_context(r.context)};
    tupl_call k = c_call(consistency_, deadline_);
    tupl_iter* it = tupl_lookup_subjects(z, &k, &req);
    if (!it) {
        throw Error(Code::internal, "out of memory");
    }
    return Range<Subject>(c_, it);
}

Tree Client::expand(std::string_view type, std::string_view id, std::string_view relation) const {
    tupl_client* z = get();
    std::string t(type), i(id), r(relation);
    tupl_call k = c_call(consistency_, deadline_);
    tupl_tree* tree = nullptr;
    tupl_error err;
    must(tupl_expand(z, &k, cs(t), cs(i), cs(r), &tree, &err), err);
    std::unique_ptr<tupl_tree, void (*)(tupl_tree*)> owned(tree, tupl_tree_free);
    return tree_of(*tree);
}

SchemaRead Client::read_schema() const {
    tupl_client* z = get();
    tupl_call k = c_call(consistency_, deadline_);
    char* schema = nullptr;
    tupl_token tok;
    tupl_error err;
    must(tupl_read_schema(z, &k, &schema, &tok, &err), err);
    std::unique_ptr<char, void (*)(void*)> owned(schema, tupl_free);
    return {schema, tok.s};
}

SchemaResult Client::write_schema(std::string_view schema, SchemaOptions o) const {
    tupl_client* z = get();
    std::string s(schema);
    tupl_call k = c_call(consistency_, deadline_);
    tupl_schema_result* res = nullptr;
    tupl_error err;
    must(tupl_write_schema(z, &k, cs(s), o.force, o.dry_run, &res, &err), err);
    std::unique_ptr<tupl_schema_result, void (*)(tupl_schema_result*)> owned(res, tupl_schema_result_free);
    SchemaResult out{res->token.s, {}, {}, res->total_orphans};
    for (size_t i = 0; i < res->n_warnings; i++) {
        out.warnings.emplace_back(res->warnings[i]);
    }
    for (size_t i = 0; i < res->n_orphans; i++) {
        const tupl_orphans& g = res->orphans[i];
        Orphans group{g.reason, filter_of(g.filter), g.count, {}};
        for (size_t j = 0; j < g.n_sample; j++) {
            group.sample.push_back(relationship_of(g.sample[j]));
        }
        out.orphans.push_back(std::move(group));
    }
    return out;
}

} // namespace tupl
