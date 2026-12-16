//! The Zig wrapper against the C tests' fake server: what Zig adds (errors
//! per code, Diagnostics, slices and NULs, views, iterators, zero-copy
//! results), and the shared tables every SDK reads.
const std = @import("std");
const tupl = @import("tupl");
const ct = @import("ct");
const testing = std.testing;

const alice_edits = tupl.user("alice").can("edit").on("document", "readme");
const bob_edits = tupl.user("bob").as("editor").on("document", "readme");
const allowed_reply = "{\"result\":\"RESULT_HAS_PERMISSION\"}";

const Server = struct {
    raw: *ct.fakeserver,

    fn start(h: ct.fs_handler, arg: ?*anyopaque) Server {
        return .{ .raw = ct.fs_start(h, arg).? };
    }
    fn url(s: Server) []const u8 {
        return std.mem.span(ct.fs_url(s.raw));
    }
    fn count(s: Server) c_int {
        return ct.fs_count(s.raw);
    }
    /// Request i's header, or "(none)", copied into buf.
    fn header(s: Server, i: c_int, name: [*:0]const u8, buf: []u8) []const u8 {
        const h = ct.fs_header(s.raw, i, name);
        defer std.c.free(h);
        if (h == null) return "(none)";
        const v = std.mem.span(h);
        @memcpy(buf[0..v.len], v);
        return buf[0..v.len];
    }
    /// Request i's body, the caller's to free.
    fn body(s: Server, i: c_int) ![]u8 {
        const b = ct.fs_body(s.raw, i);
        defer std.c.free(b);
        return testing.allocator.dupe(u8, std.mem.span(b));
    }
    fn stop(s: Server) void {
        ct.fs_stop(s.raw);
    }
};

/// A fixed JSON body, through the handler's arg.
fn replyJson(_: [*c]const ct.fs_request, r: [*c]ct.fs_reply, arg: ?*anyopaque) callconv(.c) void {
    r.*.body = @ptrCast(arg);
}

fn body(s: [:0]const u8) ?*anyopaque {
    return @ptrCast(@constCast(s.ptr));
}

const Row = struct {
    status: c_int,
    headers: [:0]const u8,
    body: [:0]const u8,
};

fn replyRow(_: [*c]const ct.fs_request, r: [*c]ct.fs_reply, arg: ?*anyopaque) callconv(.c) void {
    const row: *const Row = @ptrCast(@alignCast(arg));
    r.*.status = row.status;
    r.*.headers = row.headers.ptr;
    r.*.body = row.body.ptr;
    r.*.len = row.body.len;
}

fn client(s: Server) !tupl.Client {
    return tupl.Client.init(testing.allocator, s.url(), null, .{ .retry_backoff_ms = 1 });
}

fn jsonEql(a: std.json.Value, b: std.json.Value) bool {
    return switch (a) {
        .null => b == .null,
        .bool => |x| b == .bool and b.bool == x,
        .integer => |x| b == .integer and b.integer == x,
        .float => |x| b == .float and b.float == x,
        .number_string => |x| b == .number_string and std.mem.eql(u8, x, b.number_string),
        .string => |x| b == .string and std.mem.eql(u8, x, b.string),
        .array => |x| b == .array and x.items.len == b.array.items.len and for (x.items, b.array.items) |p, q| {
            if (!jsonEql(p, q)) break false;
        } else true,
        .object => |x| b == .object and x.count() == b.object.count() and blk: {
            var it = x.iterator();
            while (it.next()) |e| {
                const v = b.object.get(e.key_ptr.*) orelse break :blk false;
                if (!jsonEql(e.value_ptr.*, v)) break :blk false;
            }
            break :blk true;
        },
    };
}

fn sameJson(got: []const u8, want: []const u8) !bool {
    const g = try std.json.parseFromSlice(std.json.Value, testing.allocator, got, .{});
    defer g.deinit();
    const w = try std.json.parseFromSlice(std.json.Value, testing.allocator, want, .{});
    defer w.deinit();
    return jsonEql(g.value, w.value);
}

test "errors are one per code, with what went wrong in Diagnostics" {
    var row: Row = .{
        .status = 400,
        .headers = "Content-Type: application/json\r\nTupl-Error-Reason: no_schema\r\nTupl-Request-Id: R1\r\n",
        .body = "{\"code\":\"failed_precondition\",\"message\":\"no schema\"}",
    };
    const s = Server.start(&replyRow, &row);
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    var d: tupl.Diagnostics = .{};
    try testing.expectError(error.FailedPrecondition, z.check(alice_edits, .{ .diag = &d }));
    try testing.expectEqual(tupl.Code.failed_precondition, d.code());
    try testing.expectEqualStrings("failed_precondition", d.code().name());
    try testing.expectEqualStrings("no_schema", d.reason());
    try testing.expectEqualStrings("R1", d.requestId());
    try testing.expect(std.mem.indexOf(u8, d.message(), "no schema") != null);
    // Without Diagnostics, the error alone.
    try testing.expectError(error.FailedPrecondition, z.check(alice_edits, .{}));
}

test "bad URLs and keys are refused, and the key or password is shown nowhere" {
    const s = Server.start(&replyJson, body(allowed_reply));
    defer s.stop();
    var buf: [128]u8 = undefined;
    const with_nul = try std.fmt.bufPrint(&buf, "{s}\x00x", .{s.url()});
    const cases = [_]struct { url: []const u8, key: ?[]const u8 }{
        .{ .url = "ftp://x", .key = null },
        .{ .url = "http://zuser:zpass-123@127.0.0.1:1", .key = null },
        .{ .url = with_nul, .key = null },
        .{ .url = s.url(), .key = "sekrit key-456" },
        .{ .url = s.url(), .key = "sekrit\x00key-456" },
        .{ .url = s.url(), .key = "sekritkey-456\n" },
    };
    for (cases) |c| {
        var d: tupl.Diagnostics = .{};
        try testing.expectError(error.InvalidArgument, tupl.Client.init(testing.allocator, c.url, c.key, .{ .diag = &d }));
        try testing.expectEqualStrings("invalid", d.reason());
        for ([_][]const u8{ "sekrit", "key-456", "zpass" }) |part| {
            try testing.expect(std.mem.indexOf(u8, d.message(), part) == null);
        }
    }
    try testing.expectEqual(@as(c_int, 0), s.count());
}

test "a NUL in any input is refused before anything is sent" {
    const s = Server.start(&replyJson, body(allowed_reply));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    const id = "al\x00ice";
    var d: tupl.Diagnostics = .{};
    try testing.expectError(error.InvalidArgument, z.check(tupl.user(id).can("edit").on("document", "readme"), .{ .diag = &d }));
    try testing.expectEqualStrings("invalid", d.reason());
    try testing.expectError(error.InvalidArgument, z.grant(&.{tupl.user(id).as("editor").on("document", "readme")}, .{}));
    try testing.expectError(error.InvalidArgument, z.lookup(tupl.user(id).can("view").all("document"), .{}));
    try testing.expectError(error.InvalidArgument, z.read(tupl.match("document", id, ""), .{}));
    try testing.expectError(error.InvalidArgument, z.expand("document", id, "view", .{}));
    try testing.expectError(error.InvalidArgument, z.writeSchema("definition user {}\x00x", .{}, .{}));
    try testing.expectError(error.InvalidArgument, tupl.Token.of("t\x00x"));
    try testing.expectEqual(@as(c_int, 0), s.count());
}

test "a key at the edges of the range is sent as it is" {
    const s = Server.start(&replyJson, body(allowed_reply));
    defer s.stop();
    var z = try tupl.Client.init(testing.allocator, s.url(), "tupl_!x~", .{});
    defer z.deinit();
    try testing.expect(try z.check(alice_edits, .{}));
    var buf: [64]u8 = undefined;
    try testing.expectEqualStrings("Bearer tupl_!x~", s.header(0, "Authorization", &buf));
}

test "views hold their token by value, and deadlines are time left" {
    const s = Server.start(&replyJson, body("{\"result\":\"RESULT_HAS_PERMISSION\",\"writtenAt\":\"t9\"}"));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    var tok = try z.grant(&.{bob_edits}, .{});
    const v = z.using(.{ .at_least = tok });
    tok = try tupl.Token.of("something else");
    try testing.expect(try v.check(alice_edits, .{}));
    const b = try s.body(1);
    defer testing.allocator.free(b);
    try testing.expect(std.mem.indexOf(u8, b, "\"atLeastAsFresh\":\"t9\"") != null);

    var d: tupl.Diagnostics = .{};
    try testing.expectError(error.DeadlineExceeded, z.withDeadline(tupl.nowMs() - 1).check(alice_edits, .{ .diag = &d }));
    try testing.expectEqual(@as(c_int, 2), s.count());
    try testing.expect(try z.withDeadline(tupl.nowMs() + 2000).check(alice_edits, .{}));
    var buf: [32]u8 = undefined;
    const ms = try std.fmt.parseInt(i64, s.header(2, "Connect-Timeout-Ms", &buf), 10);
    try testing.expect(ms > 1000 and ms <= 2000);
}

test "options: zero is the default, a negative one is refused, a huge one is fine" {
    const s = Server.start(&replyJson, body(allowed_reply));
    defer s.stop();
    try testing.expectError(error.InvalidArgument, tupl.Client.init(testing.allocator, s.url(), null, .{ .timeout_ms = -1 }));
    try testing.expectError(error.InvalidArgument, tupl.Client.init(testing.allocator, s.url(), null, .{ .page_size = -1 }));
    var z = try tupl.Client.init(testing.allocator, s.url(), null, .{ .timeout_ms = std.math.maxInt(i64) });
    defer z.deinit();
    try testing.expect(try z.check(alice_edits, .{}));
    var buf: [32]u8 = undefined;
    // Past 10 digits of ms, as connect-go does, no Connect-Timeout-Ms.
    try testing.expectEqualStrings("(none)", s.header(0, "Connect-Timeout-Ms", &buf));
}

fn pageThen503(req: [*c]const ct.fs_request, r: [*c]ct.fs_reply, _: ?*anyopaque) callconv(.c) void {
    if (req.*.n == 1) {
        r.*.body = "{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"owner\"," ++
            "\"subject\":{\"type\":\"team\",\"id\":\"eng\",\"relation\":\"member\"}}],\"nextCursor\":\"c1\"}";
    } else {
        r.*.status = 503;
        r.*.headers = null;
        r.*.body = null;
    }
}

test "an iterator ends after an error, and sends nothing more" {
    const s = Server.start(&pageThen503, null);
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    var d: tupl.Diagnostics = .{};
    var it = try z.read(tupl.match("document", "", ""), .{ .diag = &d });
    defer it.deinit();
    const r = (try it.next()).?;
    var buf: [128]u8 = undefined;
    try testing.expectEqualStrings("document:readme#owner@team:eng#member", try std.fmt.bufPrint(&buf, "{f}", .{r}));
    try testing.expectError(error.Unavailable, it.next());
    try testing.expectEqual(tupl.Code.unavailable, d.code());
    const sent = s.count();
    try testing.expectEqual(@as(?tupl.Relationship, null), try it.next());
    try testing.expectEqual(sent, s.count());
    try testing.expectEqual(@as(c_int, 4), sent);
}

fn pages(req: [*c]const ct.fs_request, r: [*c]ct.fs_reply, _: ?*anyopaque) callconv(.c) void {
    const b = std.mem.span(req.*.body);
    const subjects = std.mem.indexOf(u8, std.mem.span(@as([*:0]const u8, @ptrCast(&req.*.path))), "LookupSubjects") != null;
    if (std.mem.indexOf(u8, b, "\"cursor\":\"\"") != null) {
        r.*.body = if (subjects) "{\"subjectIds\":[\"alice\"],\"nextCursor\":\"n\"}" else "{\"resourceIds\":[\"a\",\"b\"],\"nextCursor\":\"n\"}";
    } else {
        r.*.body = if (subjects) "{\"subjectIds\":[\"bob\"],\"everyoneElse\":true}" else "{\"resourceIds\":[\"c\"]}";
    }
}

test "items point into the page, and pages are fetched as the iterator goes" {
    const s = Server.start(&pages, null);
    defer s.stop();
    var z = try tupl.Client.init(testing.allocator, s.url(), null, .{ .page_size = 2 });
    defer z.deinit();
    var got: std.ArrayList(u8) = .empty;
    defer got.deinit(testing.allocator);
    var it = try z.lookup(tupl.user("alice").can("view").all("document"), .{});
    defer it.deinit();
    while (try it.next()) |id| try got.print(testing.allocator, "{s} ", .{id});
    try testing.expectEqualStrings("a b c ", got.items);
    const first = try s.body(0);
    defer testing.allocator.free(first);
    try testing.expect(std.mem.indexOf(u8, first, "\"limit\":2") != null);

    got.clearRetainingCapacity();
    var subs = try z.lookupSubjects(tupl.subjects("user").can("view").on("document", "readme"), .{});
    defer subs.deinit();
    while (try subs.next()) |sub| try got.print(testing.allocator, "{f} ", .{sub});
    try testing.expectEqualStrings("user:alice user:bob user:* ", got.items);
}

test "typed results are views into what C read" {
    const s = Server.start(&replyJson, body(
        "{\"result\":\"RESULT_HAS_PERMISSION\",\"explanation\":{\"kind\":\"permission\",\"allowed\":true,\"more\":2," ++
            "\"children\":[{\"kind\":\"relationship\",\"relationship\":\"document:readme#owner@user:alice\"}]}," ++
            "\"tree\":{\"kind\":\"relation\",\"relation\":\"viewer\",\"subjects\":[{\"type\":\"team\",\"id\":\"eng\",\"relation\":\"member\"}]," ++
            "\"children\":[{\"kind\":\"nil\"}]},\"schema\":\"definition user {}\",\"readAt\":\"r1\",\"writtenAt\":\"w1\"," ++
            "\"warnings\":[\"a\"],\"orphans\":[{\"reason\":\"r\",\"filter\":{\"resourceType\":\"document\",\"subject\":{\"type\":\"user\"}}," ++
            "\"count\":3,\"sample\":[{\"resource\":{\"type\":\"document\",\"id\":\"x\"},\"relation\":\"viewer\",\"subject\":{\"type\":" ++
            "\"user\",\"id\":\"bob\"}}]}]}",
    ));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();

    var x = try z.explain(alice_edits, .{});
    defer x.deinit();
    try testing.expect(x.allowed);
    const e = x.explanation.?;
    try testing.expectEqualStrings("permission", e.kind());
    try testing.expectEqual(@as(i32, 2), e.more());
    try testing.expectEqual(@as(usize, 1), e.childCount());
    try testing.expectEqualStrings("document:readme#owner@user:alice", e.child(0).relationship());

    var ex = try z.expand("document", "readme", "view", .{});
    defer ex.deinit();
    try testing.expectEqualStrings("relation", ex.tree.kind());
    try testing.expectEqual(@as(usize, 1), ex.tree.subjectCount());
    var buf: [64]u8 = undefined;
    try testing.expectEqualStrings("team:eng#member", try std.fmt.bufPrint(&buf, "{f}", .{ex.tree.subject(0)}));
    try testing.expectEqualStrings("nil", ex.tree.child(0).kind());

    var read = try z.readSchema(.{});
    defer read.deinit();
    try testing.expectEqualStrings("definition user {}", read.schema);
    try testing.expectEqualStrings("r1", read.token.slice());

    var w = try z.writeSchema("definition user {}", .{ .force = true }, .{});
    defer w.deinit();
    try testing.expectEqualStrings("w1", w.token().slice());
    try testing.expectEqual(@as(usize, 1), w.warningCount());
    try testing.expectEqualStrings("a", w.warning(0));
    try testing.expectEqual(@as(i64, 3), w.totalOrphans());
    const g = w.orphans(0);
    try testing.expectEqualStrings("r", g.reason());
    try testing.expectEqual(@as(i32, 3), g.count());
    const f = g.filter();
    try testing.expectEqualStrings("document", f.resource_type);
    try testing.expectEqualStrings("user", f.subject.?.typ);
    try testing.expectEqual(@as(?[]const u8, null), f.subject.?.relation);
    try testing.expectEqualStrings("document:x#viewer@user:bob", try std.fmt.bufPrint(&buf, "{f}", .{g.sample(0)}));
    const sent = try s.body(3);
    defer testing.allocator.free(sent);
    try testing.expect(try sameJson(sent, "{\"schema\":\"definition user {}\",\"force\":true,\"dryRun\":false}"));
}

test "builders send what every SDK sends" {
    const s = Server.start(&replyJson, body("{\"writtenAt\":\"t9\"}"));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    const team = tupl.object("team", "eng").rel("member").as("editor").on("document", "readme");
    const f2: tupl.Filter = .{ .resource_type = "document", .subject = .{ .typ = "user", .relation = "", .non_wildcard = true } };
    const f1 = tupl.match("document", "readme", "owner");
    const tok = try z.write(&.{
        tupl.touch(&.{bob_edits}),      tupl.create(&.{team}), tupl.delete(&.{bob_edits}),
        tupl.require(f1),               tupl.forbid(f2),       tupl.ensure(f1),
        tupl.ensureNone(f2),
    }, .{});
    try testing.expectEqualStrings("t9", tok.slice());
    const bob = "{\"resource\":{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"editor\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"}}";
    const f1j = "{\"resourceType\":\"document\",\"resourceId\":\"readme\",\"relation\":\"owner\"}";
    const f2j = "{\"resourceType\":\"document\",\"subject\":{\"type\":\"user\",\"relation\":\"\",\"nonWildcard\":true}}";
    const want = "{\"updates\":[{\"op\":\"OP_TOUCH\",\"relationship\":" ++ bob ++ "},{\"op\":\"OP_CREATE\",\"relationship\":{\"resource\":" ++
        "{\"type\":\"document\",\"id\":\"readme\"},\"relation\":\"editor\",\"subject\":{\"type\":\"team\",\"id\":\"eng\"," ++
        "\"relation\":\"member\"}}},{\"op\":\"OP_DELETE\",\"relationship\":" ++ bob ++ "}]," ++
        "\"preconditions\":[{\"filter\":" ++ f1j ++ ",\"must\":\"MUST_MATCH\"},{\"filter\":" ++ f2j ++ ",\"must\":\"MUST_NOT_MATCH\"}]," ++
        "\"postconditions\":[{\"filter\":" ++ f1j ++ ",\"must\":\"MUST_MATCH\"},{\"filter\":" ++ f2j ++ ",\"must\":\"MUST_NOT_MATCH\"}]}";
    const sent = try s.body(0);
    defer testing.allocator.free(sent);
    try testing.expect(try sameJson(sent, want));

    var allowed: [2]bool = undefined;
    try testing.expectError(error.InvalidArgument, z.checkAll(&.{alice_edits}, &allowed, .{}));
    try testing.expectEqual(@as(c_int, 1), s.count());
}

fn expiresSent(o: std.json.Value) ?[]const u8 {
    const v = o.object.get("relationship").?.object.get("expiresAt") orelse return null;
    return if (v == .string) v.string else "not a string";
}

test "an expiration is sent only when it is set, in UTC without trailing zeros" {
    const s = Server.start(&replyJson, body("{\"writtenAt\":\"t1\"}"));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    const whole = bob_edits.until(4115536200000000);
    const tenth = bob_edits.until(4136846706700000);
    const micro = bob_edits.until(4102444800123456);
    _ = try z.write(&.{ tupl.touch(&.{ bob_edits, whole, tenth }), tupl.create(&.{micro}) }, .{});
    _ = try z.grant(&.{micro}, .{});
    const want = [_]?[]const u8{ null, "2100-06-01T12:30:00Z", "2101-02-03T04:05:06.7Z", "2100-01-01T00:00:00.123456Z" };
    for (0..2) |i| {
        const sent = try s.body(@intCast(i));
        defer testing.allocator.free(sent);
        const b = try std.json.parseFromSlice(std.json.Value, testing.allocator, sent, .{});
        defer b.deinit();
        const updates = b.value.object.get("updates").?.array.items;
        if (i == 0) {
            try testing.expectEqual(@as(usize, 4), updates.len);
            for (updates, want) |u, w| {
                if (w) |text| try testing.expectEqualStrings(text, expiresSent(u) orelse "(none)") else try testing.expectEqual(@as(?[]const u8, null), expiresSent(u));
            }
        } else {
            try testing.expectEqual(@as(usize, 1), updates.len);
            try testing.expectEqualStrings(want[3].?, expiresSent(updates[0]) orelse "(none)");
        }
    }
    var buf: [128]u8 = undefined;
    try testing.expectEqualStrings("document:readme#editor@user:bob[expiration:2101-02-03T04:05:06.7Z]", try std.fmt.bufPrint(&buf, "{f}", .{tenth}));
    try testing.expectEqualStrings("document:readme#editor@user:bob[expiration:2100-06-01T12:30:00Z]", try std.fmt.bufPrint(&buf, "{f}", .{whole}));

    // C reads 0 as none, so the epoch is refused before C; C refuses the rest.
    const sent = s.count();
    for ([_]i64{ 0, -1, std.math.minInt(i64), 253402300800000000, std.math.maxInt(i64) }) |bad| {
        var d: tupl.Diagnostics = .{};
        try testing.expectError(error.InvalidArgument, z.grant(&.{bob_edits.until(bad)}, .{ .diag = &d }));
        try testing.expectEqualStrings("invalid", d.reason());
    }
    try testing.expectEqual(sent, s.count());
}

test "a read's expirations, and a sample's, are exact; a bad one is Internal after the items before it" {
    const s = Server.start(&replyJson, body(
        "{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":" ++
            "{\"type\":\"user\",\"id\":\"alice\"},\"expiresAt\":\"2100-01-01T00:00:00.123456Z\"}," ++
            "{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":" ++
            "{\"type\":\"user\",\"id\":\"bob\"},\"expiresAt\":\"2101-02-03T05:35:06.700000000+01:30\"}," ++
            "{\"resource\":{\"type\":\"document\",\"id\":\"c\"},\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"carol\"}}]," ++
            "\"writtenAt\":\"w1\",\"orphans\":[{\"count\":1,\"sample\":[{\"resource\":{\"type\":\"document\",\"id\":\"x\"}," ++
            "\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"},\"expiresAt\":\"2100-06-01T12:30:00.000Z\"}]}]}",
    ));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    var it = try z.read(tupl.match("document", "", ""), .{});
    defer it.deinit();
    const want = [_]?i64{ 4102444800123456, 4136846706700000, null };
    for (want) |w| try testing.expectEqual(w, (try it.next()).?.expires_us);
    try testing.expectEqual(@as(?tupl.Relationship, null), try it.next());
    var res = try z.writeSchema("definition user {}", .{ .force = true }, .{});
    defer res.deinit();
    try testing.expectEqual(@as(?i64, 4115536200000000), res.orphans(0).sample(0).expires_us);

    const bad = Server.start(&replyJson, body(
        "{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":" ++
            "{\"type\":\"user\",\"id\":\"alice\"}},{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\"," ++
            "\"subject\":{\"type\":\"user\",\"id\":\"bob\"},\"expiresAt\":\"2100-01-01T00:00:00.123456789Z\"}]}",
    ));
    defer bad.stop();
    var zb = try client(bad);
    defer zb.deinit();
    var d: tupl.Diagnostics = .{};
    var bit = try zb.read(tupl.match("document", "", ""), .{ .diag = &d });
    defer bit.deinit();
    try testing.expectEqual(@as(?i64, null), (try bit.next()).?.expires_us);
    try testing.expectError(error.Internal, bit.next());
    try testing.expectEqual(tupl.Code.internal, d.code());
    try testing.expectEqual(@as(?tupl.Relationship, null), try bit.next());
}

/// The JSON at path (as "updates", 0, "relationship", "caveat") in request
/// i's body, compact, or "(none)": the caller's to free.
fn sentAt(s: Server, i: c_int, path: []const []const u8) ![]u8 {
    const sent = try s.body(i);
    defer testing.allocator.free(sent);
    const b = try std.json.parseFromSlice(std.json.Value, testing.allocator, sent, .{});
    defer b.deinit();
    var v: ?std.json.Value = b.value;
    for (path) |key| {
        const here = v orelse break;
        v = switch (here) {
            .array => |a| if (std.fmt.parseInt(usize, key, 10) catch null) |n| (if (n < a.items.len) a.items[n] else null) else null,
            .object => |o| o.get(key),
            else => null,
        };
    }
    if (v) |x| return std.fmt.allocPrint(testing.allocator, "{f}", .{std.json.fmt(x, .{})});
    return testing.allocator.dupe(u8, "(none)");
}

fn expectSentAt(s: Server, i: c_int, path: []const []const u8, want: []const u8) !void {
    const got = try sentAt(s, i, path);
    defer testing.allocator.free(got);
    try testing.expectEqualStrings(want, got);
}

test "a caveat is sent with its name and its context as an object, and formatted before the expiration" {
    const s = Server.start(&replyJson, body("{\"writtenAt\":\"t1\"}"));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    const named = bob_edits.caveated("on_net", "");
    const held = bob_edits.caveated("on_net", "{\"cidr\": \"10.0.0.0/8\"}");
    _ = try z.write(&.{ tupl.touch(&.{ bob_edits, named, held }), tupl.delete(&.{held.until(4102444800000000)}) }, .{});
    const want = [_][]const u8{ "(none)", "{\"name\":\"on_net\"}", "{\"name\":\"on_net\",\"context\":{\"cidr\":\"10.0.0.0/8\"}}", "{\"name\":\"on_net\",\"context\":{\"cidr\":\"10.0.0.0/8\"}}" };
    const index = [_][]const u8{ "0", "1", "2", "3" };
    for (want, index) |w, i| try expectSentAt(s, 0, &.{ "updates", i, "relationship", "caveat" }, w);
    try expectSentAt(s, 0, &.{ "updates", "3", "relationship", "expiresAt" }, "\"2100-01-01T00:00:00Z\"");
    var buf: [160]u8 = undefined;
    try testing.expectEqualStrings("document:readme#editor@user:bob[on_net]", try std.fmt.bufPrint(&buf, "{f}", .{named}));
    try testing.expectEqualStrings("document:readme#editor@user:bob[on_net:{\"cidr\": \"10.0.0.0/8\"}][expiration:2100-01-01T00:00:00Z]", try std.fmt.bufPrint(&buf, "{f}", .{held.until(4102444800000000)}));
    try testing.expectEqual(@as(?tupl.Caveat, null), bob_edits.caveat);

    // A caveat without a name, or a context that isn't one JSON object, is
    // refused before anything is sent.
    const sent = s.count();
    const bad = [_]tupl.Relationship{
        bob_edits.caveated("", "{\"cidr\":\"10.0.0.0/8\"}"),
        bob_edits.caveated("", ""),
        bob_edits.caveated("on_net", "[1]"),
        bob_edits.caveated("on_net", "{} {}"),
        bob_edits.caveated("on_net", "{\"a\":\"b\"}\x00x"),
    };
    for (bad) |r| {
        var d: tupl.Diagnostics = .{};
        try testing.expectError(error.InvalidArgument, z.grant(&.{r}, .{ .diag = &d }));
        try testing.expectEqualStrings("invalid", d.reason());
    }
    try testing.expectEqual(sent, s.count());
}

fn replyByPath(req: [*c]const ct.fs_request, r: [*c]ct.fs_reply, _: ?*anyopaque) callconv(.c) void {
    const path = std.mem.sliceTo(&req.*.path, 0);
    const first = std.mem.indexOf(u8, req.*.body[0..req.*.len], "\"cursor\":\"\"") != null;
    r.*.body = if (std.mem.endsWith(u8, path, "BulkCheck"))
        "{\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"},{\"result\":\"RESULT_HAS_PERMISSION\"}]}"
    else if (std.mem.endsWith(u8, path, "LookupSubjects"))
        (if (first) "{\"subjectIds\":[\"alice\"],\"nextCursor\":\"n\"}" else "{\"subjectIds\":[\"bob\"]}")
    else if (std.mem.endsWith(u8, path, "LookupResources"))
        (if (first) "{\"resourceIds\":[\"a\"],\"nextCursor\":\"n\"}" else "{\"resourceIds\":[\"b\"]}")
    else
        allowed_reply;
}

test "a request's context is sent as an object on checks and every page of both lookups; empty sends none" {
    const s = Server.start(&replyByPath, null);
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    const ip = "{\"user_ip\": \"10.1.2.3\"}";
    const want = "{\"user_ip\":\"10.1.2.3\"}";
    const with = alice_edits.with(ip);
    try testing.expect(try z.check(with, .{}));
    var d = try z.decide(with, .{});
    d.deinit();
    try testing.expect(try z.check(alice_edits, .{}));
    var allowed: [2]bool = undefined;
    try z.checkAll(&.{ with, alice_edits }, &allowed, .{});
    try expectSentAt(s, 0, &.{"context"}, want);
    try expectSentAt(s, 1, &.{"context"}, want);
    try expectSentAt(s, 2, &.{"context"}, "(none)");
    try expectSentAt(s, 3, &.{ "items", "0", "context" }, want);
    try expectSentAt(s, 3, &.{ "items", "1", "context" }, "(none)");

    var got: std.ArrayList(u8) = .empty;
    defer got.deinit(testing.allocator);
    {
        var it = try z.lookup(tupl.user("alice").can("view").all("document").with(ip), .{});
        defer it.deinit();
        while (try it.next()) |id| try got.print(testing.allocator, "{s} ", .{id});
    }
    {
        var it = try z.lookupSubjects(tupl.subjects("user").can("view").on("document", "readme").with(ip), .{});
        defer it.deinit();
        while (try it.next()) |sub| try got.print(testing.allocator, "{f} ", .{sub});
    }
    {
        var it = try z.lookup(tupl.user("alice").can("view").all("document"), .{});
        defer it.deinit();
        while (try it.next()) |id| try got.print(testing.allocator, "{s} ", .{id});
    }
    try testing.expectEqualStrings("a b user:alice user:bob a b ", got.items);
    for (4..10) |i| try expectSentAt(s, @intCast(i), &.{"context"}, if (i < 8) want else "(none)");
    try testing.expectEqualStrings("", alice_edits.context);

    // One that isn't a JSON object is refused before anything is sent.
    const sent = s.count();
    var diag: tupl.Diagnostics = .{};
    try testing.expectError(error.InvalidArgument, z.check(alice_edits.with("[]"), .{ .diag = &diag }));
    try testing.expect(std.mem.indexOf(u8, diag.message(), "context") != null);
    try testing.expectError(error.InvalidArgument, z.decide(alice_edits.with("null"), .{}));
    try testing.expectError(error.InvalidArgument, z.checkAll(&.{ alice_edits, alice_edits.with("{") }, &allowed, .{}));
    try testing.expectError(error.InvalidArgument, z.check(alice_edits.with("{}\x00x"), .{}));
    {
        var it = try z.lookup(tupl.user("alice").can("view").all("document").with("\"x\""), .{ .diag = &diag });
        defer it.deinit();
        try testing.expectError(error.InvalidArgument, it.next());
        try testing.expect(std.mem.indexOf(u8, diag.message(), "context") != null);
    }
    {
        var it = try z.lookupSubjects(tupl.subjects("user").can("view").on("document", "readme").with("7"), .{});
        defer it.deinit();
        try testing.expectError(error.InvalidArgument, it.next());
    }
    try testing.expectEqual(sent, s.count());
}

test "a read's caveats, and a sample's, come back with their contexts sorted; a bad one is Internal after the items before it" {
    const s = Server.start(&replyJson, body(
        "{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":" ++
            "{\"type\":\"user\",\"id\":\"alice\"},\"caveat\":{\"name\":\"on_net\",\"context\":{\"z\":\"1\",\"cidr\":\"10.0.0.0/8\"}}}," ++
            "{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"}," ++
            "\"expiresAt\":\"2100-01-01T00:00:00Z\",\"caveat\":{\"name\":\"on_net\"}}," ++
            "{\"resource\":{\"type\":\"document\",\"id\":\"c\"},\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"carol\"}}]," ++
            "\"writtenAt\":\"w1\",\"orphans\":[{\"count\":1,\"sample\":[{\"resource\":{\"type\":\"document\",\"id\":\"x\"}," ++
            "\"relation\":\"viewer\",\"subject\":{\"type\":\"user\",\"id\":\"bob\"},\"caveat\":{\"name\":\"on_net\",\"context\":" ++
            "{\"b\":true,\"a\":[\"x\"]}}}]}]}",
    ));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    var it = try z.read(tupl.match("document", "", ""), .{});
    defer it.deinit();
    var buf: [160]u8 = undefined;
    const a = (try it.next()).?.caveat orelse return error.TestExpectedCaveat;
    try testing.expectEqualStrings("on_net", a.name);
    try testing.expectEqualStrings("{\"cidr\":\"10.0.0.0/8\",\"z\":\"1\"}", a.context);
    const b = (try it.next()).?;
    try testing.expectEqualStrings("document:b#viewer@user:bob[on_net][expiration:2100-01-01T00:00:00Z]", try std.fmt.bufPrint(&buf, "{f}", .{b}));
    try testing.expectEqualStrings("", (b.caveat orelse return error.TestExpectedCaveat).context);
    try testing.expectEqual(@as(?tupl.Caveat, null), (try it.next()).?.caveat);
    try testing.expectEqual(@as(?tupl.Relationship, null), try it.next());
    var res = try z.writeSchema("definition user {}", .{ .force = true }, .{});
    defer res.deinit();
    try testing.expectEqualStrings("document:x#viewer@user:bob[on_net:{\"a\":[\"x\"],\"b\":true}]", try std.fmt.bufPrint(&buf, "{f}", .{res.orphans(0).sample(0)}));

    const bad = Server.start(&replyJson, body(
        "{\"relationships\":[{\"resource\":{\"type\":\"document\",\"id\":\"a\"},\"relation\":\"viewer\",\"subject\":" ++
            "{\"type\":\"user\",\"id\":\"alice\"}},{\"resource\":{\"type\":\"document\",\"id\":\"b\"},\"relation\":\"viewer\"," ++
            "\"subject\":{\"type\":\"user\",\"id\":\"bob\"},\"caveat\":{\"context\":{}}}]}",
    ));
    defer bad.stop();
    var zb = try client(bad);
    defer zb.deinit();
    var d: tupl.Diagnostics = .{};
    var bit = try zb.read(tupl.match("document", "", ""), .{ .diag = &d });
    defer bit.deinit();
    try testing.expectEqual(@as(?tupl.Caveat, null), (try bit.next()).?.caveat);
    try testing.expectError(error.Internal, bit.next());
    try testing.expectEqual(tupl.Code.internal, d.code());
    try testing.expectEqual(@as(?tupl.Relationship, null), try bit.next());
}

test "decide tells allowed, denied and conditional apart; check and checkAll read conditional as false" {
    const Case = struct { reply: [:0]const u8, want: tupl.Decision.Result, missing: []const []const u8 };
    const cases = [_]Case{
        .{ .reply = "{\"result\":\"RESULT_HAS_PERMISSION\",\"results\":[{\"result\":\"RESULT_HAS_PERMISSION\"}]}", .want = .allowed, .missing = &.{} },
        .{ .reply = "{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[\"cidr\",\"user_ip\"],\"allowed\":true,\"results\":[{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[\"cidr\"]}]}", .want = .conditional, .missing = &.{ "cidr", "user_ip" } },
        .{ .reply = "{\"result\":\"RESULT_CONDITIONAL\",\"results\":[{\"result\":\"RESULT_CONDITIONAL\"}]}", .want = .conditional, .missing = &.{} },
        .{ .reply = "{\"result\":\"RESULT_NO_PERMISSION\",\"missingContext\":[\"user_ip\"],\"results\":[{\"result\":\"RESULT_NO_PERMISSION\"}]}", .want = .denied, .missing = &.{} },
        .{ .reply = "{\"result\":\"RESULT_SOMETHING_NEW\",\"results\":[{\"result\":\"RESULT_SOMETHING_NEW\"}]}", .want = .denied, .missing = &.{} },
    };
    for (cases) |cs| {
        const s = Server.start(&replyJson, body(cs.reply));
        defer s.stop();
        var z = try client(s);
        defer z.deinit();
        var d = try z.decide(alice_edits, .{});
        defer d.deinit();
        try testing.expectEqual(cs.want, d.result);
        try testing.expectEqual(cs.missing.len, d.missingCount());
        for (cs.missing, 0..) |m, i| try testing.expectEqualStrings(m, d.missing(i));
        try testing.expectEqual(cs.want == .allowed, try z.check(alice_edits, .{}));
        var allowed: [1]bool = undefined;
        try z.checkAll(&.{alice_edits}, &allowed, .{});
        try testing.expectEqual(cs.want == .allowed, allowed[0]);
    }
    const s = Server.start(&replyJson, body("{\"result\":\"RESULT_CONDITIONAL\",\"missingContext\":[1]}"));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    try testing.expectError(error.Internal, z.decide(alice_edits, .{}));
}

test "an explanation's conditional is read on every node, nested ones too" {
    const s = Server.start(&replyJson, body("{\"result\":\"RESULT_CONDITIONAL\",\"explanation\":{\"kind\":\"permission\",\"conditional\":true,\"children\":[{\"kind\":\"union\",\"conditional\":true,\"children\":[{\"kind\":\"relationship\",\"conditional\":true,\"relationship\":\"document:readme#viewer@user:alice[on_net]\"},{\"kind\":\"relationship\",\"conditional\":false},{\"kind\":\"nil\"}]}]}}"));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    var x = try z.explain(alice_edits, .{});
    defer x.deinit();
    try testing.expect(!x.allowed);
    const e = x.explanation orelse return error.TestExpectedExplanation;
    try testing.expectEqual(@as(usize, 1), e.childCount());
    const u = e.child(0);
    try testing.expectEqual(@as(usize, 3), u.childCount());
    try testing.expectEqual([5]bool{ true, true, true, false, false }, [5]bool{ e.conditional(), u.conditional(), u.child(0).conditional(), u.child(1).conditional(), u.child(2).conditional() });
}

fn legacySent(o: std.json.Value) []const u8 {
    const v = o.object.get("legacyAllowed") orelse return "unset";
    return if (v != .bool) "not a bool" else if (v.bool) "true" else "false";
}

test "another system's decision is sent only when it was given" {
    // false is a decision too, so an unset one must not go out as false.
    const yes = "{\"result\":\"RESULT_HAS_PERMISSION\"}";
    const s = Server.start(&replyJson, body("{\"result\":\"RESULT_HAS_PERMISSION\",\"results\":[" ++ yes ++ "," ++ yes ++ "," ++ yes ++ "]}"));
    defer s.stop();
    var z = try client(s);
    defer z.deinit();
    var said_yes = alice_edits;
    said_yes.legacy_allowed = true;
    var said_no = alice_edits;
    said_no.legacy_allowed = false;
    const reqs = [_]tupl.CheckRequest{ said_yes, said_no, alice_edits };
    const want = [_][]const u8{ "true", "false", "unset" };
    for (reqs) |r| try testing.expect(try z.check(r, .{}));
    var allowed: [3]bool = undefined;
    try z.checkAll(&reqs, &allowed, .{});
    try testing.expectEqual([3]bool{ true, true, true }, allowed);
    for (0..4) |i| {
        const sent = try s.body(@intCast(i));
        defer testing.allocator.free(sent);
        const b = try std.json.parseFromSlice(std.json.Value, testing.allocator, sent, .{});
        defer b.deinit();
        if (i < 3) {
            try testing.expectEqualStrings(want[i], legacySent(b.value));
        } else {
            const items = b.value.object.get("items").?.array.items;
            try testing.expectEqual(@as(usize, 3), items.len);
            for (items, want) |it, w| try testing.expectEqualStrings(w, legacySent(it));
        }
    }
}

fn readTable(name: []const u8) !std.json.Parsed(std.json.Value) {
    var path: [128]u8 = undefined;
    const p = try std.fmt.bufPrint(&path, "../conformance/{s}", .{name});
    const text = try std.Io.Dir.cwd().readFileAlloc(testing.io, p, testing.allocator, .limited(1 << 20));
    defer testing.allocator.free(text);
    return std.json.parseFromSlice(std.json.Value, testing.allocator, text, .{ .allocate = .alloc_always });
}

test "the shared table of replies that aren't successes (sdk/conformance/http-errors.json)" {
    const t = try readTable("http-errors.json");
    defer t.deinit();
    const rows = t.value.object.get("replies").?.array.items;
    try testing.expect(rows.len > 10);
    for (rows) |w| {
        var headers: std.ArrayList(u8) = .empty;
        defer headers.deinit(testing.allocator);
        var hs = w.object.get("headers").?.object.iterator();
        while (hs.next()) |h| try headers.print(testing.allocator, "{s}: {s}\r\n", .{ h.key_ptr.*, h.value_ptr.*.string });
        const hz = try testing.allocator.dupeSentinel(u8, headers.items, 0);
        defer testing.allocator.free(hz);
        const bz = try testing.allocator.dupeSentinel(u8, w.object.get("body").?.string, 0);
        defer testing.allocator.free(bz);
        var row: Row = .{ .status = @intCast(w.object.get("status").?.integer), .headers = hz, .body = bz };
        const sends = [2]i64{ w.object.get("write_sends").?.integer, w.object.get("read_sends").?.integer };
        for (0..2) |k| {
            const s = Server.start(&replyRow, &row);
            defer s.stop();
            var z = try client(s);
            defer z.deinit();
            var d: tupl.Diagnostics = .{};
            const failed = if (k == 0)
                (if (z.grant(&.{bob_edits}, .{ .diag = &d })) |_| false else |_| true)
            else
                (if (z.check(alice_edits, .{ .diag = &d })) |ok| ok and false else |_| true);
            try testing.expect(failed);
            const name = w.object.get("name").?.string;
            testing.expectEqualStrings(w.object.get("code").?.string, d.code().name()) catch |e| {
                std.debug.print("{s}\n", .{name});
                return e;
            };
            try testing.expectEqualStrings(w.object.get("reason").?.string, d.reason());
            try testing.expectEqual(sends[k], @as(i64, s.count()));
        }
    }
}

test "the shared table of replies every SDK must deny (sdk/conformance/deny.json)" {
    const t = try readTable("deny.json");
    defer t.deinit();
    const rows = t.value.object.get("replies").?.array.items;
    try testing.expect(rows.len >= 10);
    for (rows) |w| {
        const bz = try testing.allocator.dupeSentinel(u8, w.object.get("body").?.string, 0);
        defer testing.allocator.free(bz);
        var row: Row = .{ .status = 200, .headers = "Content-Type: application/json\r\n", .body = bz };
        const s = Server.start(&replyRow, &row);
        defer s.stop();
        var z = try client(s);
        defer z.deinit();
        const allowed = z.check(alice_edits, .{}) catch false;
        testing.expect(!allowed) catch |e| {
            std.debug.print("allowed: {s}\n", .{w.object.get("name").?.string});
            return e;
        };
        // Nor is a decision.
        if (z.decide(alice_edits, .{})) |dec| {
            var d = dec;
            defer d.deinit();
            testing.expect(d.result != .allowed) catch |e| {
                std.debug.print("decided allowed: {s}\n", .{w.object.get("name").?.string});
                return e;
            };
        } else |_| {}
    }
}

fn checks(z: tupl.Client, ok: *usize) void {
    for (0..25) |_| {
        if (z.check(alice_edits, .{}) catch false) ok.* += 1;
    }
}

test "threads share a client, with a thread-safe allocator" {
    const s = Server.start(&replyJson, body(allowed_reply));
    defer s.stop();
    // testing.allocator is thread-safe; the copies of each call's strings
    // come from it.
    var z = try client(s);
    defer z.deinit();
    var ok = [2]usize{ 0, 0 };
    const t0 = try std.Thread.spawn(.{}, checks, .{ z, &ok[0] });
    const t1 = try std.Thread.spawn(.{}, checks, .{ z, &ok[1] });
    t0.join();
    t1.join();
    try testing.expectEqual(@as(usize, 50), ok[0] + ok[1]);
}
