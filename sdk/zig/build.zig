//! The Zig SDK: a wrapper over sdk/c, built with it. Needs the system
//! libcurl, as sdk/c does.
const std = @import("std");
const builtin = @import("builtin");

// std's API changes between minor releases; patch releases keep it.
comptime {
    if (builtin.zig_version.major != 0 or builtin.zig_version.minor != 17)
        @compileError("sdk/zig needs Zig 0.17.x");
}

pub fn build(b: *std.Build) void {
    const target = b.standardTargetOptions(.{});
    const optimize = b.standardOptimizeOption(.{});
    // The C sources are built through small wrappers (src/zbar_c.c, ...)
    // that include sdk/c's cjson_names.h first: the same renames as sdk/c,
    // every cJSON function becoming zbar__cJSON_*.
    const strict: []const []const u8 = &.{ "-std=c11", "-Wall", "-Wextra", "-Werror", "-pedantic" };
    // cJSON is upstream's code, unchanged, so it's built with warnings off.
    const loose: []const []const u8 = &.{ "-std=c11", "-w" };

    const c = b.addTranslateC(.{ .root_source_file = b.path("src/c.h"), .target = target, .optimize = optimize });
    c.addIncludePath(b.path("../c/include"));
    const zbar = b.addModule("zbar", .{
        .root_source_file = b.path("src/zbar.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = true,
    });
    zbar.addImport("c", c.createModule());
    zbar.addIncludePath(b.path("../c/include"));
    zbar.addCSourceFiles(.{ .files = &.{"src/zbar_c.c"}, .flags = strict });
    zbar.addCSourceFiles(.{ .files = &.{"src/cjson_c.c"}, .flags = loose });
    zbar.linkSystemLibrary("curl", .{});

    // C's fake server and conformance helper, for the tests and the runner.
    const ct = b.addTranslateC(.{ .root_source_file = b.path("test/c_test.h"), .target = target, .optimize = optimize });
    ct.addIncludePath(b.path("../c/test"));
    ct.addIncludePath(b.path("../c/third_party/cjson"));

    const tests_mod = b.createModule(.{
        .root_source_file = b.path("test/client_test.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = true,
    });
    tests_mod.addImport("zbar", zbar);
    tests_mod.addImport("ct", ct.createModule());
    tests_mod.addCSourceFiles(.{ .root = b.path("../c"), .files = &.{"test/fakeserver.c"}, .flags = strict });
    const tests = b.addTest(.{ .name = "zbar-test", .root_module = tests_mod });
    b.installArtifact(tests);
    const run_tests = b.addRunArtifact(tests);
    run_tests.setCwd(b.path("."));
    b.step("test", "Run the unit tests").dependOn(&run_tests.step);

    const conf_mod = b.createModule(.{
        .root_source_file = b.path("test/conformance.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = true,
    });
    conf_mod.addImport("zbar", zbar);
    conf_mod.addImport("ct", ct.createModule());
    conf_mod.addCSourceFiles(.{ .files = &.{"test/helper_c.c"}, .flags = strict });
    b.installArtifact(b.addExecutable(.{ .name = "zbar-conformance", .root_module = conf_mod }));

    const qs_mod = b.createModule(.{
        .root_source_file = b.path("examples/quickstart.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = true,
    });
    qs_mod.addImport("zbar", zbar);
    b.installArtifact(b.addExecutable(.{ .name = "quickstart", .root_module = qs_mod }));
}
