//! The SDK conformance cases (sdk/conformance/cases) against a real server,
//! through the Zig API. See sdk/conformance/README.md. The server is
//! started by sdk/c's helper; cases are read with std.json.
const std = @import("std");
const tupl = @import("tupl");
const ct = @import("ct");
const Value = std.json.Value;
const Allocator = std.mem.Allocator;

var failures: usize = 0;
var steps_run: usize = 0;

fn fail(where: []const u8, comptime fmt: []const u8, args: anytype) void {
    failures += 1;
    std.debug.print("{s}: " ++ fmt ++ "\n", .{where} ++ args);
}

fn str(o: Value, k: []const u8) []const u8 {
    const v = o.object.get(k) orelse return "";
    return if (v == .string) v.string else "";
}

fn flag(o: Value, k: []const u8) bool {
    const v = o.object.get(k) orelse return false;
    return v == .bool and v.bool;
}

fn items(o: Value, k: []const u8) []const Value {
    const v = o.object.get(k) orelse return &.{};
    return if (v == .array) v.array.items else &.{};
}

/// "document:readme": the first ':' splits.
fn object(s: []const u8) tupl.Object {
    const i = std.mem.indexOfScalar(u8, s, ':') orelse return .{ .typ = s, .id = "" };
    return .{ .typ = s[0..i], .id = s[i + 1 ..] };
}

/// "team:eng#member": then '#', which ids never hold.
fn subject(s: []const u8) tupl.Subject {
    const o = object(s);
    const h = std.mem.indexOfScalar(u8, o.id, '#') orelse return .{ .typ = o.typ, .id = o.id };
    return .{ .typ = o.typ, .id = o.id[0..h], .relation = o.id[h + 1 ..] };
}

/// The length of the JSON object at the start of s, skipping braces inside
/// strings; null if it doesn't close.
fn jsonObjectLen(s: []const u8) ?usize {
    var depth: usize = 0;
    var in_string = false;
    var escaped = false;
    for (s, 0..) |ch, i| {
        if (in_string) {
            if (escaped) {
                escaped = false;
            } else if (ch == '\\') {
                escaped = true;
            } else if (ch == '"') {
                in_string = false;
            }
            continue;
        }
        switch (ch) {
            '"' => in_string = true,
            '{' => depth += 1,
            '}' => {
                if (depth == 0) return null;
                depth -= 1;
                if (depth == 0) return i + 1;
            },
            else => {},
        }
    }
    return null;
}

/// "document:readme#owner@user:alice": '@' may be in a subject id, but not
/// before the relation ends. Then, in either order, it may have a caveat,
/// [name] or [name:<JSON object>], and [expiration:<RFC 3339 time>]; '['
/// ends the subject, as ids never hold one.
fn relationship(a: Allocator, s: []const u8) !tupl.Relationship {
    const h = std.mem.indexOfScalar(u8, s, '#').?;
    const at = h + std.mem.indexOfScalar(u8, s[h..], '@').?;
    const end = std.mem.indexOfScalarPos(u8, s, at, '[') orelse s.len;
    var r: tupl.Relationship = .{ .resource = object(s[0..h]), .relation = s[h + 1 .. at], .subject = subject(s[at + 1 .. end]) };
    var rest = s[end..];
    while (rest.len > 0) {
        if (rest[0] != '[') return error.BadSuffix;
        const n = std.mem.indexOfAny(u8, rest[1..], ":]") orelse return error.BadSuffix;
        const name = rest[1 .. 1 + n];
        const has_value = rest[1 + n] == ':';
        var value: []const u8 = "";
        rest = rest[2 + n ..];
        if (has_value) {
            const len = if (!std.mem.eql(u8, name, "expiration") and rest.len > 0 and rest[0] == '{')
                jsonObjectLen(rest) orelse return error.BadSuffix
            else
                std.mem.indexOfScalar(u8, rest, ']') orelse return error.BadSuffix;
            if (len >= rest.len or rest[len] != ']') return error.BadSuffix;
            value = rest[0..len];
            rest = rest[len + 1 ..];
        }
        if (std.mem.eql(u8, name, "expiration")) {
            var us: i64 = 0;
            if (!ct.tupl__parse_time(try a.dupeSentinel(u8, value, 0), &us)) return error.BadExpiration;
            r.expires_us = us;
        } else {
            r = r.caveated(name, value);
        }
    }
    return r;
}

fn relationships(a: Allocator, vs: []const Value) ![]tupl.Relationship {
    const out = try a.alloc(tupl.Relationship, vs.len);
    for (vs, out) |v, *r| r.* = try relationship(a, v.string);
    return out;
}

fn filter(f: Value) tupl.Filter {
    var out: tupl.Filter = .{ .resource_type = str(f, "resource_type"), .resource_id = str(f, "resource_id"), .relation = str(f, "relation") };
    if (f.object.get("subject")) |s| {
        out.subject = .{
            .typ = str(s, "type"),
            .id = str(s, "id"),
            .relation = if (s.object.get("relation")) |r| r.string else null,
            .non_wildcard = flag(s, "non_wildcard"),
        };
    }
    return out;
}

/// A step's context, as the text the SDK takes; "" when it has none.
fn contextOf(a: Allocator, o: Value) ![]const u8 {
    const v = o.object.get("context") orelse return "";
    if (v != .object) return error.ContextNotAnObject;
    return std.fmt.allocPrint(a, "{f}", .{std.json.fmt(v, .{})});
}

fn checkOf(a: Allocator, o: Value) !tupl.CheckRequest {
    var r: tupl.CheckRequest = .{ .resource = object(str(o, "resource")), .permission = str(o, "permission"), .subject = subject(str(o, "subject")) };
    if (o.object.get("legacy_allowed")) |l| r.legacy_allowed = l.bool;
    return r.with(try contextOf(a, o));
}

/// The compared op, read by sdk/c's helper: the server's compared checks by
/// outcome.
fn compared(a: Allocator, where: []const u8, srv: *ct.test_server) !?Value {
    var why: [512]u8 = undefined;
    const text = ct.test_compared(srv, &why, why.len);
    if (text == null) {
        fail(where, "{s}", .{std.mem.sliceTo(&why, 0)});
        return null;
    }
    defer std.c.free(text);
    return try std.json.parseFromSliceLeaky(Value, a, std.mem.span(text), .{ .allocate = .alloc_always });
}

fn walkExplanation(e: tupl.Explanation, found: *std.StringHashMap(void)) !void {
    if (e.relationship().len > 0) try found.put(e.relationship(), {});
    for (0..e.childCount()) |i| try walkExplanation(e.child(i), found);
}

fn walkTree(a: Allocator, t: tupl.Tree, found: *std.StringHashMap(void)) !void {
    for (0..t.subjectCount()) |i| try found.put(try std.fmt.allocPrint(a, "{f}", .{t.subject(i)}), {});
    for (0..t.childCount()) |i| try walkTree(a, t.child(i), found);
}

fn lessThan(_: void, x: []const u8, y: []const u8) bool {
    return std.mem.lessThan(u8, x, y);
}

fn strings(a: Allocator, list: []const []const u8) !Value {
    var arr = std.json.Array.init(a);
    for (list) |s| try arr.append(.{ .string = s });
    return .{ .array = arr };
}

/// What a step's op gave, as JSON (null for nothing), and its token.
fn call(a: Allocator, where: []const u8, z: tupl.Client, s: Value, tok: *tupl.Token, diag: *tupl.Diagnostics) !?Value {
    const op = str(s, "op");
    const o: tupl.CallOptions = .{ .diag = diag };
    if (std.mem.eql(u8, op, "check")) {
        // decide, so that false is a denial and a conditional answer is
        // "conditional", with what it lacks.
        var d = try z.decide(try checkOf(a, s), o);
        defer d.deinit();
        if (d.result != .conditional) return .{ .bool = d.result == .allowed };
        if (s.object.get("missing")) |want| {
            var same = want.array.items.len == d.missingCount();
            if (same) for (want.array.items, 0..) |w, i| {
                if (!std.mem.eql(u8, w.string, d.missing(i))) same = false;
            };
            if (!same) {
                var got: std.ArrayList(u8) = .empty;
                for (0..d.missingCount()) |i| try got.print(a, " {s}", .{d.missing(i)});
                fail(where, "conditional, lacking{s}; want it to lack {f}", .{ got.items, std.json.fmt(want, .{}) });
            }
        }
        return .{ .string = "conditional" };
    }
    if (std.mem.eql(u8, op, "check_all")) {
        const cs = items(s, "checks");
        const reqs = try a.alloc(tupl.CheckRequest, cs.len);
        for (cs, reqs) |v, *r| r.* = try checkOf(a, v);
        const allowed = try a.alloc(bool, cs.len);
        try z.checkAll(reqs, allowed, o);
        var arr = std.json.Array.init(a);
        for (allowed) |b| try arr.append(.{ .bool = b });
        return .{ .array = arr };
    }
    if (std.mem.eql(u8, op, "explain")) {
        var x = try z.explain(try checkOf(a, s), o);
        defer x.deinit();
        var found = std.StringHashMap(void).init(a);
        if (x.explanation) |e| try walkExplanation(e, &found);
        for (items(s, "relationships")) |want| {
            if (!found.contains(want.string)) fail(where, "the explanation doesn't show {s}", .{want.string});
        }
        return .{ .bool = x.allowed };
    }
    if (std.mem.eql(u8, op, "grant")) {
        tok.* = try z.grant(try relationships(a, items(s, "relationships")), o);
        return null;
    }
    if (std.mem.eql(u8, op, "revoke")) {
        tok.* = try z.revoke(try relationships(a, items(s, "relationships")), o);
        return null;
    }
    if (std.mem.eql(u8, op, "write")) {
        var ops: std.ArrayList(tupl.WriteOp) = .empty;
        const touch = try relationships(a, items(s, "touch"));
        if (touch.len > 0) try ops.append(a, tupl.touch(touch));
        const create = try relationships(a, items(s, "create"));
        if (create.len > 0) try ops.append(a, tupl.create(create));
        const delete = try relationships(a, items(s, "delete"));
        if (delete.len > 0) try ops.append(a, tupl.delete(delete));
        for (items(s, "require")) |f| try ops.append(a, tupl.require(filter(f)));
        for (items(s, "forbid")) |f| try ops.append(a, tupl.forbid(filter(f)));
        for (items(s, "ensure")) |f| try ops.append(a, tupl.ensure(filter(f)));
        for (items(s, "ensure_none")) |f| try ops.append(a, tupl.ensureNone(filter(f)));
        tok.* = try z.write(ops.items, o);
        return null;
    }
    if (std.mem.eql(u8, op, "read")) {
        var it = try z.read(filter(s.object.get("filter").?), o);
        defer it.deinit();
        var got: std.ArrayList([]const u8) = .empty;
        while (try it.next()) |r| try got.append(a, try std.fmt.allocPrint(a, "{f}", .{r}));
        return try strings(a, got.items);
    }
    if (std.mem.eql(u8, op, "lookup")) {
        var it = try z.lookup(.{ .resource_type = str(s, "resource_type"), .permission = str(s, "permission"), .subject = subject(str(s, "subject")), .context = try contextOf(a, s) }, o);
        defer it.deinit();
        var got: std.ArrayList([]const u8) = .empty;
        while (try it.next()) |id| try got.append(a, try a.dupe(u8, id));
        return try strings(a, got.items);
    }
    if (std.mem.eql(u8, op, "lookup_subjects")) {
        var it = try z.lookupSubjects(.{ .resource = object(str(s, "resource")), .permission = str(s, "permission"), .subject_type = str(s, "subject_type"), .context = try contextOf(a, s) }, o);
        defer it.deinit();
        var got: std.ArrayList([]const u8) = .empty;
        while (try it.next()) |sub| try got.append(a, try std.fmt.allocPrint(a, "{f}", .{sub}));
        return try strings(a, got.items);
    }
    if (std.mem.eql(u8, op, "expand")) {
        const r = object(str(s, "resource"));
        var ex = try z.expand(r.typ, r.id, str(s, "relation"), o);
        defer ex.deinit();
        var found = std.StringHashMap(void).init(a);
        try walkTree(a, ex.tree, &found);
        var keys: std.ArrayList([]const u8) = .empty;
        var it = found.keyIterator();
        while (it.next()) |key| try keys.append(a, key.*);
        std.mem.sort([]const u8, keys.items, {}, lessThan);
        return try strings(a, keys.items);
    }
    if (std.mem.eql(u8, op, "read_schema")) {
        var r = try z.readSchema(o);
        defer r.deinit();
        tok.* = r.token;
        return .{ .string = try a.dupe(u8, r.schema) };
    }
    if (std.mem.eql(u8, op, "write_schema")) {
        var r = try z.writeSchema(str(s, "schema"), .{ .force = flag(s, "force"), .dry_run = flag(s, "dry_run") }, o);
        defer r.deinit();
        tok.* = r.token();
        var m: std.json.ObjectMap = .empty;
        try m.put(a, "orphans", .{ .integer = r.totalOrphans() });
        try m.put(a, "warnings", .{ .integer = @intCast(r.warningCount()) });
        return .{ .object = m };
    }
    fail(where, "unknown op {s}", .{op});
    return null;
}

fn jsonEql(x: Value, y: Value) bool {
    return switch (x) {
        .null => y == .null,
        .bool => |b| y == .bool and y.bool == b,
        .integer => |n| y == .integer and y.integer == n,
        .float => |f| y == .float and y.float == f,
        .number_string => |n| y == .number_string and std.mem.eql(u8, n, y.number_string),
        .string => |s| y == .string and std.mem.eql(u8, s, y.string),
        .array => |arr| y == .array and arr.items.len == y.array.items.len and for (arr.items, y.array.items) |p, q| {
            if (!jsonEql(p, q)) break false;
        } else true,
        .object => |m| y == .object and m.count() == y.object.count() and blk: {
            var it = m.iterator();
            while (it.next()) |e| {
                const v = y.object.get(e.key_ptr.*) orelse break :blk false;
                if (!jsonEql(e.value_ptr.*, v)) break :blk false;
            }
            break :blk true;
        },
    };
}

fn keyOf(srv: *ct.test_server, scope: []const u8, buf: []u8) ?[]const u8 {
    const z = std.fmt.bufPrintSentinel(buf, "{s}", .{scope}, 0) catch return null;
    const k = ct.test_server_key(srv, z.ptr);
    return if (k == null) null else std.mem.span(k);
}

fn run(a: Allocator, gpa: Allocator, file: []const u8, cs: Value, srv: *ct.test_server) !void {
    var tokens = std.StringHashMap(tupl.Token).init(a);
    const url = std.mem.sliceTo(&srv.url, 0);
    const schema = str(cs, "schema");
    var kb: [32]u8 = undefined;
    {
        const where = try std.fmt.allocPrint(a, "{s} setup", .{file});
        var diag: tupl.Diagnostics = .{};
        var admin = try tupl.Client.init(gpa, url, keyOf(srv, "admin", &kb), .{});
        defer admin.deinit();
        if (schema.len > 0) {
            if (admin.writeSchema(schema, .{}, .{ .diag = &diag })) |r| {
                var res = r;
                try tokens.put("schema", res.token());
                res.deinit();
            } else |_| fail(where, "write_schema: {s}", .{diag.message()});
        }
        const setup = items(cs, "relationships");
        if (setup.len > 0) {
            if (admin.grant(try relationships(a, setup), .{ .diag = &diag })) |t| {
                try tokens.put("setup", t);
            } else |_| fail(where, "grant: {s}", .{diag.message()});
        }
    }
    for (items(cs, "steps"), 0..) |s, i| {
        const where = try std.fmt.allocPrint(a, "{s} step {d} ({s})", .{ file, i, str(s, "op") });
        const key = if (str(s, "key").len > 0) str(s, "key") else "admin";
        const ps: c_int = if (s.object.get("page_size")) |p| @intCast(p.integer) else 0;
        const cons = str(s, "consistency");
        const colon = std.mem.indexOfScalar(u8, cons, ':');
        const mode = cons[0 .. colon orelse cons.len];
        var token: tupl.Token = .{};
        if (colon) |c| {
            const t = cons[c + 1 ..];
            if (t.len > 0 and t[0] == '$') {
                token = tokens.get(t[1..]) orelse blk: {
                    fail(where, "no token {s}", .{t});
                    break :blk .{};
                };
            } else {
                token = try tupl.Token.of(t);
            }
        }
        const k: tupl.Consistency = if (std.mem.eql(u8, mode, "latest"))
            .latest
        else if (std.mem.eql(u8, mode, "at_least"))
            .{ .at_least = token }
        else if (std.mem.eql(u8, mode, "exact"))
            .{ .exact = token }
        else
            .full;
        if (mode.len > 0 and !std.mem.eql(u8, mode, "latest") and !std.mem.eql(u8, mode, "at_least") and
            !std.mem.eql(u8, mode, "exact") and !std.mem.eql(u8, mode, "full")) fail(where, "unknown consistency {s}", .{mode});

        var z = try tupl.Client.init(gpa, url, keyOf(srv, key, &kb), .{ .page_size = ps });
        defer z.deinit();
        var v = z.using(k);
        if (flag(s, "expired_deadline")) v = v.withDeadline(tupl.nowMs() - 1000);
        var diag: tupl.Diagnostics = .{};
        var tok: tupl.Token = .{};
        const want_error = str(s, "error");
        const result = if (std.mem.eql(u8, str(s, "op"), "compared")) compared(a, where, srv) else call(a, where, v, s, &tok, &diag);
        if (result) |got| {
            if (want_error.len > 0) {
                fail(where, "succeeded; want {s}", .{want_error});
            } else {
                if (str(s, "save").len > 0) try tokens.put(str(s, "save"), tok);
                const want: ?Value = s.object.get("want") orelse
                    if (std.mem.eql(u8, str(s, "op"), "read_schema")) Value{ .string = schema } else null;
                if (want) |w| {
                    if (got == null) {
                        fail(where, "got nothing, want {f}", .{std.json.fmt(w, .{})});
                    } else if (!jsonEql(got.?, w)) {
                        fail(where, "got {f}, want {f}", .{ std.json.fmt(got.?, .{}), std.json.fmt(w, .{}) });
                    }
                }
            }
        } else |e| {
            if (e == error.OutOfMemory) return e;
            const code = diag.code().name();
            if (want_error.len == 0) {
                fail(where, "{s}: {s}", .{ code, diag.message() });
            } else if (!std.mem.eql(u8, code, want_error)) {
                fail(where, "got {s} ({s}), want {s}", .{ code, diag.message(), want_error });
            } else if (str(s, "reason").len > 0 and !std.mem.eql(u8, diag.reason(), str(s, "reason"))) {
                fail(where, "got reason {s} ({s}), want {s}", .{ diag.reason(), diag.message(), str(s, "reason") });
            }
        }
        steps_run += 1;
    }
}

pub fn main(init: std.process.Init) !u8 {
    const args = try init.minimal.args.toSlice(init.arena.allocator());
    var why: [4096]u8 = undefined;
    if (args.len == 3 and std.mem.eql(u8, args[1], "--quickstart")) {
        const good = ct.test_example(args[2].ptr, ct.TEST_QUICKSTART_OUTPUT, &why, why.len);
        std.debug.print("{s} {s}\n", .{ if (good) "ok  " else "FAIL", args[2] });
        if (!good) std.debug.print("{s}\n", .{std.mem.sliceTo(&why, 0)});
        return if (good) 0 else 1;
    }
    if (args.len != 2) {
        std.debug.print("usage: tupl-conformance <cases dir> | --quickstart <binary>\n", .{});
        return 2;
    }
    var names: [256][*c]u8 = undefined;
    const n = ct.test_case_files(args[1].ptr, &names, 256);
    if (n < 0) {
        std.debug.print("can't open {s}\n", .{args[1]});
        return 1;
    }
    var ran: usize = 0;
    var cases: usize = 0;
    for (names[0..@intCast(n)]) |name_c| {
        defer std.c.free(name_c);
        const name = std.mem.span(name_c);
        var arena = std.heap.ArenaAllocator.init(init.gpa);
        defer arena.deinit();
        const a = arena.allocator();
        const path = try std.fmt.allocPrintSentinel(a, "{s}/{s}", .{ args[1], name }, 0);
        const text_c = ct.test_slurp(path.ptr);
        defer std.c.free(text_c);
        if (text_c == null) {
            fail(name, "can't read the case", .{});
            continue;
        }
        const parsed = std.json.parseFromSlice(Value, a, std.mem.span(text_c), .{}) catch {
            fail(name, "the case isn't JSON", .{});
            continue;
        };
        const cs = parsed.value;
        if (cs.object.get("skip")) |skip| {
            if (skip.object.contains("remote")) {
                std.debug.print("skip {s}\n", .{name});
                continue;
            }
        }
        cases += 1;
        const before = failures;
        var srv: ct.test_server = undefined;
        if (!ct.test_server_start_text(&srv, text_c, &why, why.len)) {
            fail(name, "{s}", .{std.mem.sliceTo(&why, 0)});
        } else {
            run(a, init.gpa, name, cs, &srv) catch |e| fail(name, "{t}", .{e});
            if (!ct.test_server_stop(&srv, &why, why.len)) fail(name, "{s}", .{std.mem.sliceTo(&why, 0)});
            ran += 1;
        }
        std.debug.print("{s} {s}\n", .{ if (failures == before) "ok  " else "FAIL", name });
    }
    if (n == 0 or ran != cases) {
        std.debug.print("{d} of {d} cases ran\n", .{ ran, cases });
        failures += 1;
    }
    std.debug.print("{d} cases, {d} steps, {d} failures\n", .{ ran, steps_run, failures });
    return if (failures == 0) 0 else 1;
}
