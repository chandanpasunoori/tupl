# The C SDK. Needs the system libcurl (with an asynchronous resolver and
# thread safety, checked at run time) and, for fuzz, Homebrew LLVM.
CC ?= cc
LLVM ?= /opt/homebrew/opt/llvm
WARN = -std=c11 -Wall -Wextra -Werror -pedantic
SAN = -fsanitize=address,undefined -fno-sanitize-recover=all -fno-omit-frame-pointer
TSAN = -fsanitize=thread
FUZZ = -fsanitize=fuzzer-no-link,address,undefined -fno-sanitize-recover=all
# Every cJSON function is renamed zbar__cJSON_*, in every file that
# touches it, so libzbar.a exports only zbar_ names (src/cjson_names.h).
NAMES = -include src/cjson_names.h
# cJSON is upstream's code, unchanged, so it's built with warnings off.
CJSON = -std=c11 -w $(NAMES)
HDR = include/zbar.h src/internal.h src/cjson_names.h third_party/cjson/cJSON.h
OUT = build
LIBS = -lcurl -lpthread

.PHONY: all check vendor-check test tsan leaks symbols conformance examples fuzz clean

all: $(OUT)/libzbar.a

check: vendor-check test tsan leaks symbols conformance examples fuzz

# The vendored cJSON is unmodified upstream 1.7.19.
vendor-check:
	@cd third_party/cjson && shasum -a 256 -c -s SHA256SUMS || { echo "third_party/cjson differs from upstream 1.7.19"; exit 1; }
	@grep -q '#define CJSON_VERSION_PATCH 19' third_party/cjson/cJSON.h

$(OUT)/rel $(OUT)/san $(OUT)/tsan $(OUT)/plain $(OUT)/fuzz:
	mkdir -p $@

# The library.
$(OUT)/rel/zbar.o: src/zbar.c $(HDR) | $(OUT)/rel
	$(CC) $(WARN) $(NAMES) -O2 -Iinclude -c -o $@ $<
$(OUT)/rel/cJSON.o: third_party/cjson/cJSON.c $(HDR) | $(OUT)/rel
	$(CC) $(CJSON) -O2 -c -o $@ $<
$(OUT)/libzbar.a: $(OUT)/rel/zbar.o $(OUT)/rel/cJSON.o
	ar rcs $@ $^

# With ASan and UBSan.
$(OUT)/san/%.o: src/%.c $(HDR) | $(OUT)/san
	$(CC) $(WARN) $(NAMES) -g -O1 $(SAN) -Iinclude -c -o $@ $<
$(OUT)/san/%.o: test/%.c $(HDR) test/fakeserver.h test/helper.h | $(OUT)/san
	$(CC) $(WARN) $(NAMES) -g -O1 $(SAN) -Iinclude -c -o $@ $<
$(OUT)/san/%.o: examples/%.c $(HDR) | $(OUT)/san
	$(CC) $(WARN) $(NAMES) -g -O1 $(SAN) -Iinclude -c -o $@ $<
$(OUT)/san/cJSON.o: third_party/cjson/cJSON.c $(HDR) | $(OUT)/san
	$(CC) $(CJSON) -g -O1 $(SAN) -c -o $@ $<

# With TSan, which can't be combined with ASan.
$(OUT)/tsan/%.o: src/%.c $(HDR) | $(OUT)/tsan
	$(CC) $(WARN) $(NAMES) -g -O1 $(TSAN) -Iinclude -c -o $@ $<
$(OUT)/tsan/%.o: test/%.c $(HDR) test/fakeserver.h | $(OUT)/tsan
	$(CC) $(WARN) $(NAMES) -g -O1 $(TSAN) -Iinclude -c -o $@ $<
$(OUT)/tsan/cJSON.o: third_party/cjson/cJSON.c $(HDR) | $(OUT)/tsan
	$(CC) $(CJSON) -g -O1 $(TSAN) -c -o $@ $<

# Without sanitizers, for macOS's leak checker.
$(OUT)/plain/%.o: src/%.c $(HDR) | $(OUT)/plain
	$(CC) $(WARN) $(NAMES) -g -O1 -Iinclude -c -o $@ $<
$(OUT)/plain/%.o: test/%.c $(HDR) test/fakeserver.h | $(OUT)/plain
	$(CC) $(WARN) $(NAMES) -g -O1 -Iinclude -c -o $@ $<
$(OUT)/plain/cJSON.o: third_party/cjson/cJSON.c $(HDR) | $(OUT)/plain
	$(CC) $(CJSON) -g -O1 -c -o $@ $<

# For libFuzzer, with Homebrew LLVM (Apple's clang has no libFuzzer).
$(OUT)/fuzz/%.o: src/%.c $(HDR) | $(OUT)/fuzz
	$(LLVM)/bin/clang $(WARN) $(NAMES) -g -O1 $(FUZZ) -Iinclude -c -o $@ $<
$(OUT)/fuzz/%.o: test/%.c $(HDR) | $(OUT)/fuzz
	$(LLVM)/bin/clang $(WARN) $(NAMES) -g -O1 $(FUZZ) -Iinclude -c -o $@ $<
$(OUT)/fuzz/cJSON.o: third_party/cjson/cJSON.c $(HDR) | $(OUT)/fuzz
	$(LLVM)/bin/clang $(CJSON) -g -O1 $(FUZZ) -c -o $@ $<

$(OUT)/client_test: $(OUT)/san/zbar.o $(OUT)/san/cJSON.o $(OUT)/san/client_test.o $(OUT)/san/fakeserver.o
	$(CC) $(SAN) -o $@ $^ $(LIBS)
$(OUT)/client_test_tsan: $(OUT)/tsan/zbar.o $(OUT)/tsan/cJSON.o $(OUT)/tsan/client_test.o $(OUT)/tsan/fakeserver.o
	$(CC) $(TSAN) -o $@ $^ $(LIBS)
$(OUT)/client_test_plain: $(OUT)/plain/zbar.o $(OUT)/plain/cJSON.o $(OUT)/plain/client_test.o $(OUT)/plain/fakeserver.o
	$(CC) -o $@ $^ $(LIBS)
$(OUT)/conformance_test: $(OUT)/san/zbar.o $(OUT)/san/cJSON.o $(OUT)/san/conformance_test.o $(OUT)/san/helper.o
	$(CC) $(SAN) -o $@ $^ $(LIBS)
$(OUT)/quickstart: $(OUT)/san/zbar.o $(OUT)/san/cJSON.o $(OUT)/san/quickstart.o
	$(CC) $(SAN) -o $@ $^ $(LIBS)
$(OUT)/fuzz_reply: $(OUT)/fuzz/zbar.o $(OUT)/fuzz/cJSON.o $(OUT)/fuzz/fuzz_reply.o
	$(LLVM)/bin/clang -fsanitize=fuzzer,address,undefined -o $@ $^ $(LIBS)
# An app with a cJSON of its own, linked against libzbar.a as an app is:
# built without the renames, and its cJSON_ParseWithLength aborts.
$(OUT)/plain/own_cjson_app.o: test/own_cjson_app.c test/fakeserver.h include/zbar.h | $(OUT)/plain
	$(CC) $(WARN) -g -O1 -Iinclude -c -o $@ $<
$(OUT)/plain/app_fakeserver.o: test/fakeserver.c test/fakeserver.h | $(OUT)/plain
	$(CC) $(WARN) -g -O1 -c -o $@ $<
$(OUT)/own_cjson_app: $(OUT)/plain/own_cjson_app.o $(OUT)/plain/app_fakeserver.o $(OUT)/libzbar.a
	$(CC) -o $@ $^ $(LIBS)

test: $(OUT)/client_test
	$(OUT)/client_test

# The same tests under TSan, which stops at its first report.
tsan: $(OUT)/client_test_tsan
	TSAN_OPTIONS=halt_on_error=1 $(OUT)/client_test_tsan

# The same tests without sanitizers, under macOS's leak checker.
leaks: $(OUT)/client_test_plain
	leaks --atExit -- $(OUT)/client_test_plain >$(OUT)/leaks.log 2>&1 || { cat $(OUT)/leaks.log; exit 1; }
	@grep -q ' 0 leaks for 0 total leaked bytes' $(OUT)/leaks.log || { cat $(OUT)/leaks.log; exit 1; }
	@grep ' leaks for ' $(OUT)/leaks.log

# libzbar.a exports nothing but zbar_ names (nm lists them with a leading
# _), and enough of them that an empty listing can't pass; and an app with
# a cJSON of its own links, and zbar still reads with its own.
symbols: $(OUT)/libzbar.a $(OUT)/own_cjson_app
	nm -gU $(OUT)/libzbar.a >$(OUT)/symbols.txt
	@awk 'NF == 3 { n++; if ($$3 !~ /^_zbar_/) { print "libzbar.a exports " $$3; bad = 1 } } END { if (n < 100) { print "nm listed " n + 0 " symbols"; bad = 1 } exit bad }' $(OUT)/symbols.txt
	$(OUT)/own_cjson_app

# Against a real server: ZBAR_TESTSERVER as make sets it at the top, or
# else built here with go, so these never skip.
HELPER = $${ZBAR_TESTSERVER:-$(abspath $(OUT))/bin/zbar-testserver}
BUILD_HELPER = if [ -z "$$ZBAR_TESTSERVER" ]; then (cd ../.. && go build -o sdk/c/$(OUT)/bin/zbar ./cmd/zbar && go build -o sdk/c/$(OUT)/bin/zbar-testserver ./sdk/conformance/testserver); fi
conformance: $(OUT)/conformance_test
	@$(BUILD_HELPER)
	ZBAR_TESTSERVER="$(HELPER)" $(OUT)/conformance_test ../conformance/cases

# The quickstart, against a real server, must print what the README says.
examples: $(OUT)/quickstart $(OUT)/conformance_test
	@$(BUILD_HELPER)
	ZBAR_TESTSERVER="$(HELPER)" $(OUT)/conformance_test --quickstart $(OUT)/quickstart

# Fuzzes the reply decoder for FUZZ_SECONDS, from the seeds in test/corpus.
# LeakSanitizer is off on macOS unless asked for.
FUZZ_SECONDS ?= 30
fuzz: $(OUT)/fuzz_reply
	mkdir -p $(OUT)/corpus
	ASAN_OPTIONS=detect_leaks=1 LSAN_OPTIONS=suppressions=test/lsan.supp $(OUT)/fuzz_reply -max_total_time=$(FUZZ_SECONDS) -max_len=4096 -timeout=10 -print_final_stats=1 $(OUT)/corpus test/corpus >$(OUT)/fuzz.log 2>&1 || { grep -m 1 -E '==ERROR|runtime error' $(OUT)/fuzz.log; tail -40 $(OUT)/fuzz.log; exit 1; }
	@grep -E 'stat::number_of_executed_units' $(OUT)/fuzz.log

clean:
	rm -rf $(OUT)
