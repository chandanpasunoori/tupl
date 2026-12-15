# The Zig SDK: a wrapper over sdk/c, built with it by build.zig. Needs Zig
# 0.17.x, the system libcurl and, for the test server, go.
ZIG ?= zig
BIN = zig-out/bin

.PHONY: all check version build test leaks conformance examples

all: build

check: version build test leaks conformance examples

# std's API changes between minor releases; any 0.17.x will do.
version:
	@$(ZIG) version | grep -q '^0\.17\.' || { echo "sdk/zig needs Zig 0.17.x, not $$($(ZIG) version)"; exit 1; }

build:
	$(ZIG) build --summary none

# The test binary, run as it is, not through zig build's test runner, so
# what's checked is the real process.
test: build
	$(BIN)/tupl-test

# The same binary under macOS's leak checker, for C's allocations (Zig's are
# checked by std.testing.allocator). Zig's linker doesn't mark it
# debuggable, so leaks couldn't read it: it's signed with get-task-allow.
leaks: build
	codesign -f -s - --entitlements test/debuggable.plist $(BIN)/tupl-test
	leaks --atExit -- $(BIN)/tupl-test >zig-out/leaks.log 2>&1 || { cat zig-out/leaks.log; exit 1; }
	@grep -q ' 0 leaks for 0 total leaked bytes' zig-out/leaks.log || { cat zig-out/leaks.log; exit 1; }
	@grep ' leaks for ' zig-out/leaks.log

# Against a real server: TUPL_TESTSERVER as make sets it at the top, or
# else built here with go, so these never skip.
HELPER = $${TUPL_TESTSERVER:-$(abspath zig-out)/bin/tupl-testserver}
BUILD_HELPER = if [ -z "$$TUPL_TESTSERVER" ]; then (cd ../.. && go build -o sdk/zig/zig-out/bin/tupl ./cmd/tupl && go build -o sdk/zig/zig-out/bin/tupl-testserver ./sdk/conformance/testserver); fi
conformance: build
	@$(BUILD_HELPER)
	TUPL_TESTSERVER="$(HELPER)" $(BIN)/tupl-conformance ../conformance/cases

# The quickstart, against a real server, must print what every SDK's does.
examples: build
	@$(BUILD_HELPER)
	TUPL_TESTSERVER="$(HELPER)" $(BIN)/tupl-conformance --quickstart $(BIN)/quickstart
