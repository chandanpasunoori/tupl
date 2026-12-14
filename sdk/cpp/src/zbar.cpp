#include "zbar.hpp"

#include <cstdint>
#include <type_traits>

#include "../../c/include/zbar.h"

namespace zbar {

static_assert(static_cast<int>(Code::unauthenticated) == ZBAR_UNAUTHENTICATED, "zbar::Code follows zbar_code");
static_assert(static_cast<int>(Code::failed_precondition) == ZBAR_FAILED_PRECONDITION, "zbar::Code follows zbar_code");

std::string_view name(Code code) noexcept {
    return zbar_code_name(static_cast<zbar_code>(code));
}

Error::Error(Code code, const std::string& message, std::string reason, std::string request_id)
    : std::runtime_error(message), code_(code), reason_(std::move(reason)), request_id_(std::move(request_id)) {}

namespace {

const char* const url_message = "the URL must be http:// or https:// with a host, and no user, password, query or fragment";
const char* const key_message =
    "the key must be visible ASCII, with no space or control character; a key read from a file may end in a newline";

[[noreturn]] void raise(const zbar_error& e) {
    throw Error(static_cast<Code>(e.code), e.message, e.reason, e.request_id);
}

void must(zbar_code c, const zbar_error& e) {
    if (c != ZBAR_OK) {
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

zbar_object c_object(const Object& o) {
    return {cs(o.type), cs(o.id)};
}

zbar_subject c_subject(const Subject& s) {
    return {cs(s.type), cs(s.id), cs(s.relation)};
}

zbar_relationship c_relationship(const Relationship& r) {
    return {c_object(r.resource), cs(r.relation), c_subject(r.subject)};
}

zbar_check_request c_check(const CheckRequest& r) {
    return {c_object(r.resource), cs(r.permission), c_subject(r.subject)};
}

// A filter and its subject, which the filter points at: filled in place,
// never copied after.
struct CFilter {
    zbar_subject_filter subject{};
    zbar_filter filter{};
};

void fill(CFilter& c, const Filter& f) {
    c.filter = {cs(f.resource_type), cs(f.resource_id), cs(f.relation), nullptr};
    if (f.subject) {
        c.subject = {cs(f.subject->type), cs(f.subject->id), f.subject->relation ? cs(*f.subject->relation) : nullptr,
                     f.subject->non_wildcard};
        c.filter.subject = &c.subject;
    }
}

Object object_of(const zbar_object& o) {
    return {o.type, o.id};
}

Subject subject_of(const zbar_subject& s) {
    return {s.type, s.id, s.relation ? s.relation : ""};
}

Relationship relationship_of(const zbar_relationship& r) {
    return {object_of(r.resource), r.relation, subject_of(r.subject)};
}

Filter filter_of(const zbar_filter& f) {
    Filter out{f.resource_type, f.resource_id, f.relation, std::nullopt};
    if (f.subject) {
        out.subject = SubjectFilter{f.subject->type, f.subject->id,
                                    f.subject->relation ? std::optional<std::string>(f.subject->relation) : std::nullopt,
                                    f.subject->non_wildcard};
    }
    return out;
}

Explanation explanation_of(const zbar_explanation& e) {
    Explanation out{e.kind, e.allowed, object_of(e.object), e.relation, e.expr, e.relationship, e.note, {}, e.more};
    out.children.reserve(e.n_children);
    for (size_t i = 0; i < e.n_children; i++) {
        out.children.push_back(explanation_of(e.children[i]));
    }
    return out;
}

Tree tree_of(const zbar_tree& t) {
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
    int64_t now = zbar_now_ms();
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

void detail::IterDeleter::operator()(zbar_iter* it) const noexcept {
    zbar_iter_free(it);
}

std::string Subject::to_string() const {
    return type + ":" + id + (relation.empty() ? "" : "#" + relation);
}

std::string Relationship::to_string() const {
    return resource.type + ":" + resource.id + "#" + relation + "@" + subject.to_string();
}

CheckRequest Asking::on(std::string_view type, std::string_view id) const {
    return {{std::string(type), std::string(id)}, permission_, subject_};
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
    zbar_error err;
    zbar_code c = zbar_next(it_.get(), &item, &err);
    if (c != ZBAR_OK) {
        done_ = true;
        raise(err);
    }
    if (!item) {
        done_ = true;
        return;
    }
    if constexpr (std::is_same_v<T, Relationship>) {
        item_ = relationship_of(*zbar_item_relationship(it_.get()));
    } else if constexpr (std::is_same_v<T, Subject>) {
        item_ = subject_of(*zbar_item_subject(it_.get()));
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
std::shared_ptr<zbar_client> open(std::string_view url, const char* key, Options opts) {
    if (url.find('\0') != std::string_view::npos) {
        throw Error(Code::invalid_argument, url_message, "invalid");
    }
    std::string u(url);
    zbar_options o{opts.timeout.count(), opts.page_size, opts.retry_backoff.count()};
    zbar_error err;
    zbar_client* z = zbar_client_new(u.c_str(), key, &o, &err);
    if (!z) {
        raise(err);
    }
    return std::shared_ptr<zbar_client>(z, zbar_client_free);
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

zbar_client* Client::get() const {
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
zbar_call c_call(const Consistency& c, const std::optional<std::chrono::steady_clock::time_point>& d) {
    zbar_call k{};
    switch (c.mode) {
    case Consistency::Mode::latest:
        k.consistency = ZBAR_LATEST;
        break;
    case Consistency::Mode::at_least:
        k.consistency = ZBAR_AT_LEAST;
        break;
    case Consistency::Mode::exact:
        k.consistency = ZBAR_EXACT;
        break;
    case Consistency::Mode::full:
        k.consistency = ZBAR_FULL;
        break;
    }
    k.token = c.token.empty() ? nullptr : cs(c.token);
    k.deadline_ms = deadline_ms(d);
    return k;
}

} // namespace

bool Client::check(const CheckRequest& r) const {
    zbar_client* z = get();
    zbar_check_request req = c_check(r);
    zbar_call k = c_call(consistency_, deadline_);
    bool allowed = false;
    zbar_error err;
    must(zbar_check(z, &k, &req, &allowed, &err), err);
    return allowed;
}

std::vector<bool> Client::check_all(const std::vector<CheckRequest>& rs) const {
    zbar_client* z = get();
    std::vector<zbar_check_request> reqs;
    reqs.reserve(rs.size());
    for (const auto& r : rs) {
        reqs.push_back(c_check(r));
    }
    zbar_call k = c_call(consistency_, deadline_);
    std::unique_ptr<bool[]> allowed(new bool[rs.size() + 1]());
    zbar_error err;
    must(zbar_check_all(z, &k, reqs.data(), reqs.size(), allowed.get(), &err), err);
    return std::vector<bool>(allowed.get(), allowed.get() + rs.size());
}

Explained Client::explain(const CheckRequest& r) const {
    zbar_client* z = get();
    zbar_check_request req = c_check(r);
    zbar_call k = c_call(consistency_, deadline_);
    bool allowed = false;
    zbar_explanation* e = nullptr;
    zbar_error err;
    must(zbar_explain(z, &k, &req, &allowed, &e, &err), err);
    std::unique_ptr<zbar_explanation, void (*)(zbar_explanation*)> owned(e, zbar_explanation_free);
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
    zbar_client* z = get();
    // Every pointer the C ops hold points into these, sized once.
    std::vector<std::vector<zbar_relationship>> rels(ops.size());
    std::vector<CFilter> filters(ops.size());
    std::vector<zbar_write_op> cops(ops.size());
    for (size_t i = 0; i < ops.size(); i++) {
        const WriteOp& o = ops[i];
        for (const auto& r : o.relationships) {
            rels[i].push_back(c_relationship(r));
        }
        fill(filters[i], o.filter);
        static const zbar_op_kind kinds[] = {ZBAR_TOUCH, ZBAR_CREATE, ZBAR_DELETE, ZBAR_REQUIRE, ZBAR_FORBID, ZBAR_ENSURE, ZBAR_ENSURE_NONE};
        auto kind = static_cast<size_t>(o.kind);
        if (kind >= sizeof kinds / sizeof kinds[0]) {
            throw Error(Code::invalid_argument, "an unknown write op", "invalid");
        }
        cops[i] = {kinds[kind], rels[i].data(), rels[i].size(), &filters[i].filter};
    }
    zbar_call k = c_call(consistency_, deadline_);
    zbar_token tok;
    zbar_error err;
    must(zbar_write(z, &k, cops.data(), cops.size(), &tok, &err), err);
    return tok.s;
}

Range<Relationship> Client::read(const Filter& f) const {
    zbar_client* z = get();
    CFilter cf;
    fill(cf, f);
    zbar_call k = c_call(consistency_, deadline_);
    zbar_iter* it = zbar_read(z, &k, &cf.filter);
    if (!it) {
        throw Error(Code::internal, "out of memory");
    }
    return Range<Relationship>(c_, it);
}

Range<std::string> Client::lookup(const LookupRequest& r) const {
    zbar_client* z = get();
    zbar_lookup_request req{cs(r.resource_type), cs(r.permission), c_subject(r.subject)};
    zbar_call k = c_call(consistency_, deadline_);
    zbar_iter* it = zbar_lookup(z, &k, &req);
    if (!it) {
        throw Error(Code::internal, "out of memory");
    }
    return Range<std::string>(c_, it);
}

Range<Subject> Client::lookup_subjects(const SubjectsRequest& r) const {
    zbar_client* z = get();
    zbar_subjects_request req{c_object(r.resource), cs(r.permission), cs(r.subject_type)};
    zbar_call k = c_call(consistency_, deadline_);
    zbar_iter* it = zbar_lookup_subjects(z, &k, &req);
    if (!it) {
        throw Error(Code::internal, "out of memory");
    }
    return Range<Subject>(c_, it);
}

Tree Client::expand(std::string_view type, std::string_view id, std::string_view relation) const {
    zbar_client* z = get();
    std::string t(type), i(id), r(relation);
    zbar_call k = c_call(consistency_, deadline_);
    zbar_tree* tree = nullptr;
    zbar_error err;
    must(zbar_expand(z, &k, cs(t), cs(i), cs(r), &tree, &err), err);
    std::unique_ptr<zbar_tree, void (*)(zbar_tree*)> owned(tree, zbar_tree_free);
    return tree_of(*tree);
}

SchemaRead Client::read_schema() const {
    zbar_client* z = get();
    zbar_call k = c_call(consistency_, deadline_);
    char* schema = nullptr;
    zbar_token tok;
    zbar_error err;
    must(zbar_read_schema(z, &k, &schema, &tok, &err), err);
    std::unique_ptr<char, void (*)(void*)> owned(schema, zbar_free);
    return {schema, tok.s};
}

SchemaResult Client::write_schema(std::string_view schema, SchemaOptions o) const {
    zbar_client* z = get();
    std::string s(schema);
    zbar_call k = c_call(consistency_, deadline_);
    zbar_schema_result* res = nullptr;
    zbar_error err;
    must(zbar_write_schema(z, &k, cs(s), o.force, o.dry_run, &res, &err), err);
    std::unique_ptr<zbar_schema_result, void (*)(zbar_schema_result*)> owned(res, zbar_schema_result_free);
    SchemaResult out{res->token.s, {}, {}, res->total_orphans};
    for (size_t i = 0; i < res->n_warnings; i++) {
        out.warnings.emplace_back(res->warnings[i]);
    }
    for (size_t i = 0; i < res->n_orphans; i++) {
        const zbar_orphans& g = res->orphans[i];
        Orphans group{g.reason, filter_of(g.filter), g.count, {}};
        for (size_t j = 0; j < g.n_sample; j++) {
            group.sample.push_back(relationship_of(g.sample[j]));
        }
        out.orphans.push_back(std::move(group));
    }
    return out;
}

} // namespace zbar
