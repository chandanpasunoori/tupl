//! tupl for Zig: a wrapper over the C client (sdk/c). Every rule of the C
//! client applies as it is: retries, timeouts, connections, and how replies
//! are read. Zig parses nothing a server sends.
//!
//!     var z = try tupl.Client.init(gpa, "http://localhost:8080", key, .{});
//!     defer z.deinit();
//!     const tok = try z.grant(&.{tupl.user("alice").as("editor").on("document", "readme")}, .{});
//!     const ok = try z.using(.{ .at_least = tok }).check(tupl.user("alice").can("edit").on("document", "readme"), .{});
//!
//! Every failure is an error of `Error`, one per code; pass a `*Diagnostics`
//! in the options to get its message, reason and request id. A check is
//! allowed only when the server answers RESULT_HAS_PERMISSION; an error is
//! never an "allowed".
//!
//! Strings passed in are slices. The C client takes strings that end at a
//! NUL, so a slice holding one is refused (InvalidArgument) before anything
//! is sent; each is copied, with the client's allocator, for the call. So a
//! Client used by many threads at once needs a thread-safe allocator.

const std = @import("std");
pub const c = @import("c");

/// Every way a call fails: one error per code, and OutOfMemory for the
/// copies of the strings passed in.
pub const Error = error{
    Canceled,
    Unknown,
    InvalidArgument,
    DeadlineExceeded,
    NotFound,
    AlreadyExists,
    PermissionDenied,
    ResourceExhausted,
    FailedPrecondition,
    Aborted,
    OutOfRange,
    Unimplemented,
    Internal,
    Unavailable,
    DataLoss,
    Unauthenticated,
    OutOfMemory,
};

/// The kind of an error, as the server reports it.
pub const Code = enum(c_uint) {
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
    _,

    /// The code's wire name, such as "failed_precondition".
    pub fn name(code: Code) []const u8 {
        return std.mem.span(c.tupl_code_name(@intFromEnum(code)));
    }
};

/// What went wrong, filled in by a call that fails when its options carry
/// one. It holds no allocation.
pub const Diagnostics = struct {
    raw: c.tupl_error = std.mem.zeroes(c.tupl_error),

    pub fn code(d: *const Diagnostics) Code {
        return @enumFromInt(d.raw.code);
    }
    pub fn message(d: *const Diagnostics) []const u8 {
        return std.mem.sliceTo(&d.raw.message, 0);
    }
    /// Names the specific error when a code covers several: precondition,
    /// no_schema, orphans, ...
    pub fn reason(d: *const Diagnostics) []const u8 {
        return std.mem.sliceTo(&d.raw.reason, 0);
    }
    pub fn requestId(d: *const Diagnostics) []const u8 {
        return std.mem.sliceTo(&d.raw.request_id, 0);
    }
};

const url_message = "the URL must be http:// or https:// with a host, and no user, password, query or fragment";
const key_message = "the key must be visible ASCII, with no space or control character; a key read from a file may end in a newline";
const nul_message = "a string holds a NUL character, which would cut it short";

fn raise(e: *const c.tupl_error, diag: ?*Diagnostics) Error {
    if (diag) |d| d.raw = e.*;
    const code: Code = @enumFromInt(e.code);
    return switch (code) {
        .canceled => error.Canceled,
        .invalid_argument => error.InvalidArgument,
        .deadline_exceeded => error.DeadlineExceeded,
        .not_found => error.NotFound,
        .already_exists => error.AlreadyExists,
        .permission_denied => error.PermissionDenied,
        .resource_exhausted => error.ResourceExhausted,
        .failed_precondition => error.FailedPrecondition,
        .aborted => error.Aborted,
        .out_of_range => error.OutOfRange,
        .unimplemented => error.Unimplemented,
        .internal => error.Internal,
        .unavailable => error.Unavailable,
        .data_loss => error.DataLoss,
        .unauthenticated => error.Unauthenticated,
        else => error.Unknown,
    };
}

fn put(dst: []u8, s: []const u8) void {
    const n = @min(s.len, dst.len - 1);
    @memcpy(dst[0..n], s[0..n]);
    dst[n] = 0;
}

/// The caller's mistake, found before C is called: invalid_argument, reason
/// invalid, with a fixed message.
fn invalid(diag: ?*Diagnostics, msg: []const u8) Error {
    if (diag) |d| {
        d.raw = std.mem.zeroes(c.tupl_error);
        d.raw.code = @intFromEnum(Code.invalid_argument);
        put(&d.raw.message, msg);
        put(&d.raw.reason, "invalid");
    }
    return error.InvalidArgument;
}

fn hasNul(s: []const u8) bool {
    return std.mem.indexOfScalar(u8, s, 0) != null;
}

/// A copy of s that ends at a NUL, for C; a NUL inside s is refused.
fn cstr(a: std.mem.Allocator, s: []const u8, diag: ?*Diagnostics) Error![*:0]const u8 {
    if (hasNul(s)) return invalid(diag, nul_message);
    return (try a.dupeSentinel(u8, s, 0)).ptr;
}

fn span(p: [*c]const u8) []const u8 {
    return if (p == null) "" else std.mem.span(p);
}

/// An opaque revision token: what a write returns. Held by value.
pub const Token = struct {
    raw: c.tupl_token = std.mem.zeroes(c.tupl_token),

    /// A token from text, as one read back from storage.
    pub fn of(s: []const u8) Error!Token {
        var t: Token = .{};
        if (hasNul(s) or s.len >= t.raw.s.len) return error.InvalidArgument;
        put(&t.raw.s, s);
        return t;
    }
    pub fn slice(t: *const Token) []const u8 {
        return std.mem.sliceTo(&t.raw.s, 0);
    }
};

pub const Object = struct {
    typ: []const u8,
    id: []const u8,
};

/// A subject: an object, every object of a type (id "*"), or a subject set
/// (with a relation, as in team:eng#member). It starts the builders:
/// user("alice").can("edit").on("document", "readme").
pub const Subject = struct {
    typ: []const u8,
    id: []const u8,
    relation: []const u8 = "",

    /// The subject set of the holders of relation on this object.
    pub fn rel(s: Subject, relation: []const u8) Subject {
        return .{ .typ = s.typ, .id = s.id, .relation = relation };
    }
    pub fn can(s: Subject, permission: []const u8) Asking {
        return .{ .subject = s, .permission = permission };
    }
    pub fn as(s: Subject, relation: []const u8) Granting {
        return .{ .subject = s, .relation = relation };
    }
    /// type:id, or type:id#relation.
    pub fn format(s: Subject, w: *std.Io.Writer) std.Io.Writer.Error!void {
        try w.print("{s}:{s}", .{ s.typ, s.id });
        if (s.relation.len > 0) try w.print("#{s}", .{s.relation});
    }
};

/// A caveat a relationship holds under: the name of a caveat in the schema,
/// and the context stored with it, the text of a JSON object such as
/// {"cidr":"10.0.0.0/8"}, or "" for none. A write refuses a context that
/// isn't one JSON object with error.InvalidArgument; the server refuses a
/// caveat the relation doesn't allow. A read gives the context compact,
/// with its keys sorted.
pub const Caveat = struct {
    name: []const u8,
    context: []const u8 = "",
};

pub const Relationship = struct {
    resource: Object,
    relation: []const u8,
    subject: Subject,
    /// When the relationship stops counting, in microseconds since the Unix
    /// epoch, in UTC, where the schema allows that; null for never. A write
    /// refuses one at or before 1970, or past the year 9999, with
    /// error.InvalidArgument; the server refuses one that has already passed.
    expires_us: ?i64 = null,
    /// The condition it holds under, where the schema allows that; null for
    /// none. A write refuses one without a name with error.InvalidArgument.
    caveat: ?Caveat = null,

    /// The relationship, stopping at us:
    /// user("carol").as("viewer").on("document", "readme").until(us).
    pub fn until(r: Relationship, us: i64) Relationship {
        var out = r;
        out.expires_us = us;
        return out;
    }

    /// The relationship, under caveat name with context stored with it (the
    /// text of a JSON object, or "" for none):
    /// user("alice").as("viewer").on("document", "readme").caveated("on_net", "{\"cidr\":\"10.0.0.0/8\"}").
    pub fn caveated(r: Relationship, name: []const u8, context: []const u8) Relationship {
        var out = r;
        out.caveat = .{ .name = name, .context = context };
        return out;
    }

    /// document:readme#owner@user:alice, then [on_net] or
    /// [on_net:{"cidr":"10.0.0.0/8"}] under a caveat (its context as it is
    /// held), and [expiration:2026-12-31T00:00:00Z] when it expires.
    pub fn format(r: Relationship, w: *std.Io.Writer) std.Io.Writer.Error!void {
        try w.print("{s}:{s}#{s}@{f}", .{ r.resource.typ, r.resource.id, r.relation, r.subject });
        if (r.caveat) |cav| {
            try w.print("[{s}", .{cav.name});
            if (cav.context.len > 0) try w.print(":{s}", .{cav.context});
            try w.writeAll("]");
        }
        if (r.expires_us) |us| {
            try w.writeAll("[expiration:");
            try writeTime(w, us);
            try w.writeAll("]");
        }
    }
};

/// The last microsecond RFC 3339 can write: the end of the year 9999.
const max_expires_us: i64 = 253402300799999999;

/// us as RFC 3339 in UTC, the fraction without trailing zeros. One a write
/// would refuse is shown as its number.
fn writeTime(w: *std.Io.Writer, us: i64) std.Io.Writer.Error!void {
    if (us <= 0 or us > max_expires_us) return w.print("{d}us", .{us});
    const es: std.time.epoch.EpochSeconds = .{ .secs = @intCast(@divTrunc(us, 1_000_000)) };
    const yd = es.getEpochDay().calculateYearDay();
    const md = yd.calculateMonthDay();
    const ds = es.getDaySeconds();
    try w.print("{d:0>4}-{d:0>2}-{d:0>2}T{d:0>2}:{d:0>2}:{d:0>2}", .{
        yd.year,                md.month.numeric(),       md.day_index + 1,
        ds.getHoursIntoDay(), ds.getMinutesIntoHour(), ds.getSecondsIntoMinute(),
    });
    var frac: u64 = @intCast(@rem(us, 1_000_000));
    if (frac != 0) {
        var digits: [6]u8 = undefined;
        var i: usize = digits.len;
        while (i > 0) : (frac /= 10) {
            i -= 1;
            digits[i] = '0' + @as(u8, @intCast(frac % 10));
        }
        var n: usize = digits.len;
        while (digits[n - 1] == '0') n -= 1;
        try w.print(".{s}", .{digits[0..n]});
    }
    try w.writeAll("Z");
}

/// A request's context gives caveats' parameters: the text of a JSON object,
/// such as {"user_ip":"10.1.2.3"}; "", the default, sends none. Where a
/// relationship stores a value for the same parameter, the stored one wins.
/// One that isn't a JSON object is error.InvalidArgument, and nothing is
/// sent.
pub const CheckRequest = struct {
    resource: Object,
    permission: []const u8,
    subject: Subject,
    /// Another system's decision for the same question, such as the system
    /// tupl replaces. The answer doesn't change: the server compares the
    /// two, counts the outcome and logs a disagreement. null sends none.
    legacy_allowed: ?bool = null,
    /// Caveats' parameters; "" sends none.
    context: []const u8 = "",

    /// The check, with caveats' parameters:
    /// user("alice").can("view").on("document", "readme").with("{\"user_ip\":\"10.1.2.3\"}").
    /// A caveat they don't decide makes the answer conditional, which
    /// decide tells apart from a denial.
    pub fn with(r: CheckRequest, context: []const u8) CheckRequest {
        var out = r;
        out.context = context;
        return out;
    }
};

/// A lookup gives only what is allowed, never what a caveat leaves
/// conditional.
pub const LookupRequest = struct {
    resource_type: []const u8,
    permission: []const u8,
    subject: Subject,
    /// Caveats' parameters; "" sends none.
    context: []const u8 = "",

    /// The lookup, with caveats' parameters.
    pub fn with(r: LookupRequest, context: []const u8) LookupRequest {
        var out = r;
        out.context = context;
        return out;
    }
};

pub const SubjectsRequest = struct {
    resource: Object,
    permission: []const u8,
    subject_type: []const u8,
    /// Caveats' parameters; "" sends none.
    context: []const u8 = "",

    /// The lookup, with caveats' parameters.
    pub fn with(r: SubjectsRequest, context: []const u8) SubjectsRequest {
        var out = r;
        out.context = context;
        return out;
    }
};

/// The subject part of a filter. A null relation matches any; "" only
/// plain subjects.
pub const SubjectFilter = struct {
    typ: []const u8,
    id: []const u8 = "",
    relation: ?[]const u8 = null,
    non_wildcard: bool = false,
};

/// Selects relationships; empty fields match anything.
pub const Filter = struct {
    resource_type: []const u8 = "",
    resource_id: []const u8 = "",
    relation: []const u8 = "",
    subject: ?SubjectFilter = null,
};

pub const Asking = struct {
    subject: Subject,
    permission: []const u8,

    pub fn on(a: Asking, typ: []const u8, id: []const u8) CheckRequest {
        return .{ .resource = .{ .typ = typ, .id = id }, .permission = a.permission, .subject = a.subject };
    }
    /// Every resource of a type the subject has the permission on.
    pub fn all(a: Asking, resource_type: []const u8) LookupRequest {
        return .{ .resource_type = resource_type, .permission = a.permission, .subject = a.subject };
    }
};

pub const Granting = struct {
    subject: Subject,
    relation: []const u8,

    pub fn on(g: Granting, typ: []const u8, id: []const u8) Relationship {
        return .{ .resource = .{ .typ = typ, .id = id }, .relation = g.relation, .subject = g.subject };
    }
};

pub const SubjectsOf = struct {
    typ: []const u8,

    pub fn can(s: SubjectsOf, permission: []const u8) SubjectsAsking {
        return .{ .typ = s.typ, .permission = permission };
    }
};

pub const SubjectsAsking = struct {
    typ: []const u8,
    permission: []const u8,

    pub fn on(s: SubjectsAsking, typ: []const u8, id: []const u8) SubjectsRequest {
        return .{ .resource = .{ .typ = typ, .id = id }, .permission = s.permission, .subject_type = s.typ };
    }
};

/// The subject user:id.
pub fn user(id: []const u8) Subject {
    return .{ .typ = "user", .id = id };
}
/// The subject type:id.
pub fn object(typ: []const u8, id: []const u8) Subject {
    return .{ .typ = typ, .id = id };
}
/// type:*, every subject of a type. It can be granted where the schema
/// allows it, and can't be checked.
pub fn everyone(typ: []const u8) Subject {
    return .{ .typ = typ, .id = "*" };
}
/// Starts a subject lookup: subjects("user").can("view").on("document", "readme").
pub fn subjects(typ: []const u8) SubjectsOf {
    return .{ .typ = typ };
}
/// A filter on a resource type, id and relation; empty parts match anything.
pub fn match(resource_type: []const u8, resource_id: []const u8, relation: []const u8) Filter {
    return .{ .resource_type = resource_type, .resource_id = resource_id, .relation = relation };
}

/// How fresh a read must be. Tokens are held by value.
pub const Consistency = union(enum) {
    /// A recent revision; the default.
    latest,
    /// At least as fresh as the token.
    at_least: Token,
    /// Exactly the token's revision.
    exact: Token,
    /// The head.
    full,
};

/// One part of an atomic write.
pub const WriteOp = union(enum) {
    /// Writes relationships, leaving existing ones in place.
    touch: []const Relationship,
    /// Writes relationships, and fails if any exists.
    create: []const Relationship,
    /// Removes relationships; missing ones are ignored.
    delete: []const Relationship,
    /// Fails the write unless the filter matches before it.
    require: Filter,
    /// Fails the write if the filter matches before it.
    forbid: Filter,
    /// Fails the write unless the filter matches after it.
    ensure: Filter,
    /// Fails the write if the filter matches after it.
    ensure_none: Filter,
};

pub fn touch(rels: []const Relationship) WriteOp {
    return .{ .touch = rels };
}
pub fn create(rels: []const Relationship) WriteOp {
    return .{ .create = rels };
}
pub fn delete(rels: []const Relationship) WriteOp {
    return .{ .delete = rels };
}
pub fn require(f: Filter) WriteOp {
    return .{ .require = f };
}
pub fn forbid(f: Filter) WriteOp {
    return .{ .forbid = f };
}
pub fn ensure(f: Filter) WriteOp {
    return .{ .ensure = f };
}
pub fn ensureNone(f: Filter) WriteOp {
    return .{ .ensure_none = f };
}

/// The monotonic clock, in milliseconds, for withDeadline.
pub fn nowMs() i64 {
    return c.tupl_now_ms();
}

/// Zero takes the default; a negative value is InvalidArgument.
pub const Options = struct {
    /// Each request; default 10s.
    timeout_ms: i64 = 0,
    /// Each page of an iterator; default the server's maximum.
    page_size: c_int = 0,
    /// The first retry's maximum wait; default 100ms.
    retry_backoff_ms: i64 = 0,
    /// Filled in if init fails.
    diag: ?*Diagnostics = null,
};

/// Per call.
pub const CallOptions = struct {
    /// Filled in if the call fails.
    diag: ?*Diagnostics = null,
};

pub const SchemaOptions = struct {
    /// Write even if stored relationships are orphaned.
    force: bool = false,
    /// Report what the write would do without writing.
    dry_run: bool = false,
};

/// How a check was decided: for an allowed check, the relationships that
/// grant access; for a denied one, where each path stopped. A view into
/// what C read; it lives until its Explained's deinit.
pub const Explanation = struct {
    raw: *const c.tupl_explanation,

    pub fn kind(e: Explanation) []const u8 {
        return span(e.raw.kind);
    }
    pub fn allowed(e: Explanation) bool {
        return e.raw.allowed;
    }
    pub fn object(e: Explanation) Object {
        return objectOf(e.raw.object);
    }
    pub fn relation(e: Explanation) []const u8 {
        return span(e.raw.relation);
    }
    pub fn expr(e: Explanation) []const u8 {
        return span(e.raw.expr);
    }
    /// For relationship and wildcard nodes.
    pub fn relationship(e: Explanation) []const u8 {
        return span(e.raw.relationship);
    }
    pub fn note(e: Explanation) []const u8 {
        return span(e.raw.note);
    }
    /// Children not listed.
    pub fn more(e: Explanation) i32 {
        return e.raw.more;
    }
    /// Neither allowed nor denied: the node rests on a caveat the context
    /// leaves undecided, or one that failed.
    pub fn conditional(e: Explanation) bool {
        return e.raw.conditional;
    }
    pub fn childCount(e: Explanation) usize {
        return e.raw.n_children;
    }
    pub fn child(e: Explanation, i: usize) Explanation {
        const kids: [*]const c.tupl_explanation = e.raw.children;
        return .{ .raw = &kids[i] };
    }
};

pub const Explained = struct {
    allowed: bool,
    /// Null if the server sent none.
    explanation: ?Explanation,
    raw: ?*c.tupl_explanation,

    pub fn deinit(x: *Explained) void {
        c.tupl_explanation_free(x.raw);
        x.* = undefined;
    }
};

/// What a check decides: allowed, denied, or conditional, when a caveat the
/// request's context doesn't decide stands in the way. Its missing names
/// live until its deinit.
pub const Decision = struct {
    result: Result,
    raw: *c.tupl_decision,

    pub const Result = enum { denied, allowed, conditional };

    /// For a conditional one, how many parameters the context lacks.
    pub fn missingCount(d: Decision) usize {
        return d.raw.n_missing;
    }
    /// The i-th parameter the context lacks, in sorted order.
    pub fn missing(d: Decision, i: usize) []const u8 {
        return std.mem.span(d.raw.missing[i]);
    }
    pub fn deinit(d: *Decision) void {
        c.tupl_decision_free(d.raw);
        d.* = undefined;
    }
};

/// The expansion of a relation or permission. A view into what C read; it
/// lives until its Expansion's deinit.
pub const Tree = struct {
    raw: *const c.tupl_tree,

    pub fn kind(t: Tree) []const u8 {
        return span(t.raw.kind);
    }
    pub fn object(t: Tree) Object {
        return objectOf(t.raw.object);
    }
    pub fn relation(t: Tree) []const u8 {
        return span(t.raw.relation);
    }
    pub fn expr(t: Tree) []const u8 {
        return span(t.raw.expr);
    }
    pub fn subjectCount(t: Tree) usize {
        return t.raw.n_subjects;
    }
    pub fn subject(t: Tree, i: usize) Subject {
        return subjectOf(t.raw.subjects[i]);
    }
    pub fn childCount(t: Tree) usize {
        return t.raw.n_children;
    }
    pub fn child(t: Tree, i: usize) Tree {
        const kids: [*]const c.tupl_tree = t.raw.children;
        return .{ .raw = &kids[i] };
    }
};

pub const Expansion = struct {
    tree: Tree,
    raw: *c.tupl_tree,

    pub fn deinit(x: *Expansion) void {
        c.tupl_tree_free(x.raw);
        x.* = undefined;
    }
};

pub const SchemaRead = struct {
    schema: []const u8,
    token: Token,
    raw: [*c]u8,

    pub fn deinit(r: *SchemaRead) void {
        c.tupl_free(r.raw);
        r.* = undefined;
    }
};

/// One kind of stored relationship a schema change strands.
pub const Orphans = struct {
    raw: *const c.tupl_orphans,

    pub fn reason(o: Orphans) []const u8 {
        return span(o.raw.reason);
    }
    pub fn count(o: Orphans) i32 {
        return o.raw.count;
    }
    pub fn filter(o: Orphans) Filter {
        const f = o.raw.filter;
        var out: Filter = .{ .resource_type = span(f.resource_type), .resource_id = span(f.resource_id), .relation = span(f.relation) };
        if (f.subject != null) {
            const s = f.subject.*;
            out.subject = .{
                .typ = span(s.type),
                .id = span(s.id),
                .relation = if (s.relation == null) null else std.mem.span(s.relation),
                .non_wildcard = s.non_wildcard,
            };
        }
        return out;
    }
    /// The first few, in key order.
    pub fn sampleCount(o: Orphans) usize {
        return o.raw.n_sample;
    }
    pub fn sample(o: Orphans, i: usize) Relationship {
        return relationshipOf(o.raw.sample[i]);
    }
};

/// What a schema write did, or for a dry run would do. Its strings live
/// until its deinit.
pub const SchemaResult = struct {
    raw: *c.tupl_schema_result,

    /// Empty for a dry run.
    pub fn token(r: SchemaResult) Token {
        return .{ .raw = r.raw.token };
    }
    pub fn warningCount(r: SchemaResult) usize {
        return r.raw.n_warnings;
    }
    pub fn warning(r: SchemaResult, i: usize) []const u8 {
        return std.mem.span(r.raw.warnings[i]);
    }
    pub fn orphanCount(r: SchemaResult) usize {
        return r.raw.n_orphans;
    }
    pub fn orphans(r: SchemaResult, i: usize) Orphans {
        const groups: [*]const c.tupl_orphans = r.raw.orphans;
        return .{ .raw = &groups[i] };
    }
    /// The counts' sum.
    pub fn totalOrphans(r: SchemaResult) i64 {
        return r.raw.total_orphans;
    }
    pub fn deinit(r: *SchemaResult) void {
        c.tupl_schema_result_free(r.raw);
        r.* = undefined;
    }
};

fn objectOf(o: c.tupl_object) Object {
    return .{ .typ = span(o.type), .id = span(o.id) };
}

fn subjectOf(s: c.tupl_subject) Subject {
    return .{ .typ = span(s.type), .id = span(s.id), .relation = span(s.relation) };
}

fn relationshipOf(r: c.tupl_relationship) Relationship {
    return .{
        .resource = objectOf(r.resource),
        .relation = span(r.relation),
        .subject = subjectOf(r.subject),
        .expires_us = if (r.expires_us != c.TUPL_NO_EXPIRATION) r.expires_us else null,
        .caveat = if (span(r.caveat.name).len > 0) .{ .name = span(r.caveat.name), .context = span(r.caveat.context) } else null,
    };
}

/// A paged read: items one at a time, pages fetched as it goes. It keeps
/// the *Diagnostics of the call that made it, to fill in on an error, so
/// that Diagnostics must outlive it.
pub fn Iterator(comptime T: type) type {
    return struct {
        const Self = @This();
        raw: ?*c.tupl_iter,
        diag: ?*Diagnostics,
        done: bool = false,

        /// The next item, or null at the end. An item points into the
        /// current page and lives until the next next() or deinit(): copy
        /// what you keep. After an error the read is over: next() gives
        /// null, and nothing more is sent.
        pub fn next(it: *Self) Error!?T {
            if (it.done) return null;
            var item: [*c]const u8 = null;
            var err: c.tupl_error = undefined;
            if (c.tupl_next(it.raw, &item, &err) != c.TUPL_OK) {
                it.done = true;
                return raise(&err, it.diag);
            }
            if (item == null) {
                it.done = true;
                return null;
            }
            if (T == Relationship) return relationshipOf(c.tupl_item_relationship(it.raw).*);
            if (T == Subject) return subjectOf(c.tupl_item_subject(it.raw).*);
            return std.mem.span(item);
        }

        pub fn deinit(it: *Self) void {
            c.tupl_iter_free(it.raw);
            it.* = undefined;
        }
    };
}

/// A client of a tupl server. It owns the C client and frees it in deinit.
/// using and withDeadline return views that borrow it: valid while it
/// lives, and with nothing to deinit.
pub const Client = struct {
    allocator: std.mem.Allocator,
    raw: *c.tupl_client,
    consistency: Consistency = .latest,
    deadline_ms: i64 = 0,
    view: bool = false,

    /// A client of the server at url, with key, or null (or "") for none.
    /// A bad URL or key is InvalidArgument (reason invalid). The allocator
    /// is for each call's copies of its strings: thread-safe if the client
    /// is shared between threads.
    pub fn init(allocator: std.mem.Allocator, url: []const u8, key: ?[]const u8, options: Options) Error!Client {
        if (hasNul(url)) return invalid(options.diag, url_message);
        if (key) |k| if (hasNul(k)) return invalid(options.diag, key_message);
        const url_z = try allocator.dupeSentinel(u8, url, 0);
        defer allocator.free(url_z);
        const key_z: ?[:0]u8 = if (key) |k| (if (k.len == 0) null else try allocator.dupeSentinel(u8, k, 0)) else null;
        // The copy of the key is zeroed before it's freed, as C does its own.
        defer if (key_z) |k| {
            std.crypto.secureZero(u8, k);
            allocator.free(k);
        };
        const o: c.tupl_options = .{ .timeout_ms = options.timeout_ms, .page_size = options.page_size, .retry_backoff_ms = options.retry_backoff_ms };
        var err: c.tupl_error = undefined;
        const z = c.tupl_client_new(url_z.ptr, if (key_z) |k| k.ptr else null, &o, &err) orelse return raise(&err, options.diag);
        return .{ .allocator = allocator, .raw = z };
    }

    /// Frees the C client; nothing for a view.
    pub fn deinit(self: *Client) void {
        if (!self.view) c.tupl_client_free(self.raw);
        self.* = undefined;
    }

    /// A view whose reads have this consistency.
    pub fn using(self: Client, consistency: Consistency) Client {
        var v = self;
        v.view = true;
        v.consistency = consistency;
        return v;
    }

    /// A view whose calls end by deadline_ms, on nowMs()'s clock, if that's
    /// sooner than the timeout.
    pub fn withDeadline(self: Client, deadline_ms: i64) Client {
        var v = self;
        v.view = true;
        v.deadline_ms = deadline_ms;
        return v;
    }

    /// The C form of a call. Its token points into self.
    fn call(self: *const Client) c.tupl_call {
        return .{
            .consistency = switch (self.consistency) {
                .latest => c.TUPL_LATEST,
                .at_least => c.TUPL_AT_LEAST,
                .exact => c.TUPL_EXACT,
                .full => c.TUPL_FULL,
            },
            .token = switch (self.consistency) {
                .at_least, .exact => |*t| &t.raw.s,
                .latest, .full => null,
            },
            .deadline_ms = self.deadline_ms,
        };
    }

    fn cObject(a: std.mem.Allocator, o: Object, d: ?*Diagnostics) Error!c.tupl_object {
        return .{ .type = try cstr(a, o.typ, d), .id = try cstr(a, o.id, d) };
    }

    fn cSubject(a: std.mem.Allocator, s: Subject, d: ?*Diagnostics) Error!c.tupl_subject {
        return .{ .type = try cstr(a, s.typ, d), .id = try cstr(a, s.id, d), .relation = try cstr(a, s.relation, d) };
    }

    /// A context for C: null, none, for "". C checks it's a JSON object.
    fn cContext(a: std.mem.Allocator, context: []const u8, d: ?*Diagnostics) Error![*c]const u8 {
        return if (context.len == 0) null else try cstr(a, context, d);
    }

    fn cRelationship(a: std.mem.Allocator, r: Relationship, d: ?*Diagnostics) Error!c.tupl_relationship {
        var caveat: c.tupl_caveat = .{ .name = null, .context = null };
        if (r.caveat) |cav| {
            // C reads an empty name as no caveat: a caveat set without one is
            // refused here, never sent as a relationship without its condition.
            if (cav.name.len == 0) return invalid(d, "a caveat needs its name");
            caveat = .{ .name = try cstr(a, cav.name, d), .context = try cContext(a, cav.context, d) };
        }
        var expires_us: i64 = c.TUPL_NO_EXPIRATION;
        if (r.expires_us) |us| {
            // C reads 0 as none, so the epoch itself is refused here, not
            // sent as a relationship that never expires. C refuses the rest.
            if (us <= 0) return invalid(d, "an expiration must be after 1970 and before the year 10000");
            expires_us = us;
        }
        return .{ .resource = try cObject(a, r.resource, d), .relation = try cstr(a, r.relation, d), .subject = try cSubject(a, r.subject, d), .expires_us = expires_us, .caveat = caveat };
    }

    fn cCheck(a: std.mem.Allocator, r: CheckRequest, d: ?*Diagnostics) Error!c.tupl_check_request {
        const legacy: c.tupl_legacy = if (r.legacy_allowed) |allowed| (if (allowed) c.TUPL_LEGACY_ALLOWED else c.TUPL_LEGACY_DENIED) else c.TUPL_LEGACY_NONE;
        return .{ .resource = try cObject(a, r.resource, d), .permission = try cstr(a, r.permission, d), .subject = try cSubject(a, r.subject, d), .legacy = legacy, .context = try cContext(a, r.context, d) };
    }

    /// A filter in the arena, so its subject's address stays put.
    fn cFilter(a: std.mem.Allocator, f: Filter, d: ?*Diagnostics) Error!*c.tupl_filter {
        const out = try a.create(c.tupl_filter);
        out.* = .{ .resource_type = try cstr(a, f.resource_type, d), .resource_id = try cstr(a, f.resource_id, d), .relation = try cstr(a, f.relation, d), .subject = null };
        if (f.subject) |s| {
            const sf = try a.create(c.tupl_subject_filter);
            sf.* = .{ .type = try cstr(a, s.typ, d), .id = try cstr(a, s.id, d), .relation = if (s.relation) |r| try cstr(a, r, d) else null, .non_wildcard = s.non_wildcard };
            out.subject = sf;
        }
        return out;
    }

    /// True only when allowed: a conditional answer is false, as a denial is.
    pub fn check(self: Client, req: CheckRequest, opts: CallOptions) Error!bool {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const r = try cCheck(arena.allocator(), req, opts.diag);
        const k = self.call();
        var allowed = false;
        var err: c.tupl_error = undefined;
        if (c.tupl_check(self.raw, &k, &r, &allowed, &err) != c.TUPL_OK) return raise(&err, opts.diag);
        return allowed;
    }

    /// A check that tells a denial from a conditional answer:
    /// RESULT_HAS_PERMISSION is allowed, RESULT_CONDITIONAL conditional, with
    /// the parameters the context lacks, and anything else denied.
    pub fn decide(self: Client, req: CheckRequest, opts: CallOptions) Error!Decision {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const r = try cCheck(arena.allocator(), req, opts.diag);
        const k = self.call();
        var d: ?*c.tupl_decision = null;
        var err: c.tupl_error = undefined;
        if (c.tupl_decide(self.raw, &k, &r, &d, &err) != c.TUPL_OK) return raise(&err, opts.diag);
        const result: Decision.Result = switch (d.?.result) {
            c.TUPL_ALLOWED => .allowed,
            c.TUPL_CONDITIONAL => .conditional,
            else => .denied,
        };
        return .{ .result = result, .raw = d.? };
    }

    /// Answers several requests at one revision, into allowed (as long as
    /// reqs), each true only when allowed; fails if any fails.
    pub fn checkAll(self: Client, reqs: []const CheckRequest, allowed: []bool, opts: CallOptions) Error!void {
        if (allowed.len != reqs.len) return invalid(opts.diag, "allowed must be as long as the checks");
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const a = arena.allocator();
        const rs = try a.alloc(c.tupl_check_request, reqs.len);
        for (reqs, rs) |r, *cr| cr.* = try cCheck(a, r, opts.diag);
        const k = self.call();
        var err: c.tupl_error = undefined;
        if (c.tupl_check_all(self.raw, &k, rs.ptr, rs.len, allowed.ptr, &err) != c.TUPL_OK) return raise(&err, opts.diag);
    }

    pub fn explain(self: Client, req: CheckRequest, opts: CallOptions) Error!Explained {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const r = try cCheck(arena.allocator(), req, opts.diag);
        const k = self.call();
        var allowed = false;
        var e: ?*c.tupl_explanation = null;
        var err: c.tupl_error = undefined;
        if (c.tupl_explain(self.raw, &k, &r, &allowed, &e, &err) != c.TUPL_OK) return raise(&err, opts.diag);
        return .{ .allowed = allowed, .explanation = if (e) |p| .{ .raw = p } else null, .raw = e };
    }

    pub fn grant(self: Client, rels: []const Relationship, opts: CallOptions) Error!Token {
        return self.write(&.{touch(rels)}, opts);
    }

    pub fn revoke(self: Client, rels: []const Relationship, opts: CallOptions) Error!Token {
        return self.write(&.{delete(rels)}, opts);
    }

    pub fn write(self: Client, ops: []const WriteOp, opts: CallOptions) Error!Token {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const a = arena.allocator();
        const d = opts.diag;
        const cops = try a.alloc(c.tupl_write_op, ops.len);
        for (ops, cops) |o, *co| {
            switch (o) {
                .touch, .create, .delete => |rs| {
                    const crs = try a.alloc(c.tupl_relationship, rs.len);
                    for (rs, crs) |r, *cr| cr.* = try cRelationship(a, r, d);
                    const kind: c.tupl_op_kind = switch (o) {
                        .touch => c.TUPL_TOUCH,
                        .create => c.TUPL_CREATE,
                        else => c.TUPL_DELETE,
                    };
                    co.* = .{ .kind = kind, .relationships = crs.ptr, .n = crs.len, .filter = null };
                },
                .require, .forbid, .ensure, .ensure_none => |f| {
                    const kind: c.tupl_op_kind = switch (o) {
                        .require => c.TUPL_REQUIRE,
                        .forbid => c.TUPL_FORBID,
                        .ensure => c.TUPL_ENSURE,
                        else => c.TUPL_ENSURE_NONE,
                    };
                    co.* = .{ .kind = kind, .relationships = null, .n = 0, .filter = try cFilter(a, f, d) };
                },
            }
        }
        const k = self.call();
        var tok: Token = .{};
        var err: c.tupl_error = undefined;
        if (c.tupl_write(self.raw, &k, cops.ptr, cops.len, &tok.raw, &err) != c.TUPL_OK) return raise(&err, d);
        return tok;
    }

    /// The relationships that match f, in key order. Items live until the
    /// iterator's next next(); opts.diag, if any, must outlive it.
    pub fn read(self: Client, f: Filter, opts: CallOptions) Error!Iterator(Relationship) {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const cf = try cFilter(arena.allocator(), f, opts.diag);
        const k = self.call();
        const it = c.tupl_read(self.raw, &k, cf) orelse return error.OutOfMemory;
        return .{ .raw = it, .diag = opts.diag };
    }

    /// The ids of the resources the request's subject has the permission on.
    /// Items live until the iterator's next next(); opts.diag, if any, must
    /// outlive it.
    pub fn lookup(self: Client, req: LookupRequest, opts: CallOptions) Error!Iterator([]const u8) {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const a = arena.allocator();
        const r: c.tupl_lookup_request = .{ .resource_type = try cstr(a, req.resource_type, opts.diag), .permission = try cstr(a, req.permission, opts.diag), .subject = try cSubject(a, req.subject, opts.diag), .context = try cContext(a, req.context, opts.diag) };
        const k = self.call();
        const it = c.tupl_lookup(self.raw, &k, &r) orelse return error.OutOfMemory;
        return .{ .raw = it, .diag = opts.diag };
    }

    /// The subjects that have the permission; a last one with id * means
    /// every other subject of the type has it too. Items live until the
    /// iterator's next next(); opts.diag, if any, must outlive it.
    pub fn lookupSubjects(self: Client, req: SubjectsRequest, opts: CallOptions) Error!Iterator(Subject) {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const a = arena.allocator();
        const r: c.tupl_subjects_request = .{ .resource = try cObject(a, req.resource, opts.diag), .permission = try cstr(a, req.permission, opts.diag), .subject_type = try cstr(a, req.subject_type, opts.diag), .context = try cContext(a, req.context, opts.diag) };
        const k = self.call();
        const it = c.tupl_lookup_subjects(self.raw, &k, &r) orelse return error.OutOfMemory;
        return .{ .raw = it, .diag = opts.diag };
    }

    pub fn expand(self: Client, typ: []const u8, id: []const u8, relation: []const u8, opts: CallOptions) Error!Expansion {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const a = arena.allocator();
        const t = try cstr(a, typ, opts.diag);
        const i = try cstr(a, id, opts.diag);
        const r = try cstr(a, relation, opts.diag);
        const k = self.call();
        var tree: ?*c.tupl_tree = null;
        var err: c.tupl_error = undefined;
        if (c.tupl_expand(self.raw, &k, t, i, r, &tree, &err) != c.TUPL_OK) return raise(&err, opts.diag);
        return .{ .tree = .{ .raw = tree.? }, .raw = tree.? };
    }

    pub fn readSchema(self: Client, opts: CallOptions) Error!SchemaRead {
        const k = self.call();
        var schema: [*c]u8 = null;
        var tok: Token = .{};
        var err: c.tupl_error = undefined;
        if (c.tupl_read_schema(self.raw, &k, &schema, &tok.raw, &err) != c.TUPL_OK) return raise(&err, opts.diag);
        return .{ .schema = span(schema), .token = tok, .raw = schema };
    }

    pub fn writeSchema(self: Client, schema: []const u8, o: SchemaOptions, opts: CallOptions) Error!SchemaResult {
        var arena = std.heap.ArenaAllocator.init(self.allocator);
        defer arena.deinit();
        const s = try cstr(arena.allocator(), schema, opts.diag);
        const k = self.call();
        var res: ?*c.tupl_schema_result = null;
        var err: c.tupl_error = undefined;
        if (c.tupl_write_schema(self.raw, &k, s, o.force, o.dry_run, &res, &err) != c.TUPL_OK) return raise(&err, opts.diag);
        return .{ .raw = res.? };
    }
};
