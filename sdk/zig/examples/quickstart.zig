//! Write a schema, grant, check and look up. Run it against a server:
//!
//!     ZBAR_URL=http://localhost:8080 ZBAR_KEY=zbar_... zig-out/bin/quickstart
const std = @import("std");
const zbar = @import("zbar");

pub fn main(init: std.process.Init) !void {
    var buf: [1024]u8 = undefined;
    var stdout = std.Io.File.stdout().writer(init.io, &buf);
    const out = &stdout.interface;
    var diag: zbar.Diagnostics = .{};
    run(init, out, &diag) catch |e| {
        std.debug.print("{s}: {s}\n", .{ diag.code().name(), diag.message() });
        return e;
    };
    try out.flush();
}

fn run(init: std.process.Init, out: *std.Io.Writer, diag: *zbar.Diagnostics) !void {
    const url = init.environ_map.get("ZBAR_URL") orelse "http://localhost:8080";
    var z = try zbar.Client.init(init.gpa, url, init.environ_map.get("ZBAR_KEY"), .{ .diag = diag });
    defer z.deinit();
    const opts: zbar.CallOptions = .{ .diag = diag };
    var res = try z.writeSchema(
        \\definition user {}
        \\
        \\definition document {
        \\  relation editor: user
        \\  relation viewer: user
        \\  permission edit = editor
        \\  permission view = viewer + edit
        \\}
        \\
    , .{}, opts);
    res.deinit();
    const tok = try z.grant(&.{
        zbar.user("alice").as("editor").on("document", "readme"),
        zbar.user("bob").as("viewer").on("document", "readme"),
    }, opts);
    // Read at least as fresh as the grant, so the check sees it.
    const fresh = z.using(.{ .at_least = tok });
    for ([_][]const u8{ "alice", "bob", "carol" }) |who| {
        const ok = try fresh.check(zbar.user(who).can("edit").on("document", "readme"), opts);
        try out.print("{s} can edit readme: {}\n", .{ who, ok });
    }
    var it = try fresh.lookup(zbar.user("bob").can("view").all("document"), opts);
    defer it.deinit();
    while (try it.next()) |id| {
        try out.print("bob can view document:{s}\n", .{id});
    }
}
