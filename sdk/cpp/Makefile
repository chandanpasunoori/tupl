# The C++ SDK: a C++20 wrapper over sdk/c, built with it. Needs what sdk/c
# needs: the system libcurl and, for the test server, go.
CXX ?= c++
CC ?= cc
WARN = -std=c++20 -Wall -Wextra -Werror -pedantic
CWARN = -std=c11 -Wall -Wextra -Werror -pedantic
SAN = -fsanitize=address,undefined -fno-sanitize-recover=all -fno-omit-frame-pointer
C = ../c
# The same renames as sdk/c: every cJSON function becomes zbar__cJSON_*.
NAMES = -include $(C)/src/cjson_names.h
# cJSON is upstream's code, unchanged, so it's built with warnings off.
CJSON = -std=c11 -w $(NAMES)
HDR = include/zbar.hpp $(C)/include/zbar.h $(C)/src/cjson_names.h
OUT = build
LIBS = -lcurl -lpthread

.PHONY: all check test leaks symbols conformance examples clean

all: $(OUT)/libzbarpp.a

check: test leaks symbols conformance examples

$(OUT)/rel $(OUT)/san $(OUT)/plain:
	mkdir -p $@

# The library: the C++ wrapper and the C client under it.
$(OUT)/rel/zbar_cpp.o: src/zbar.cpp $(HDR) | $(OUT)/rel
	$(CXX) $(WARN) $(NAMES) -O2 -Iinclude -c -o $@ $<
$(OUT)/rel/zbar.o: $(C)/src/zbar.c $(HDR) | $(OUT)/rel
	$(CC) $(CWARN) $(NAMES) -O2 -I$(C)/include -c -o $@ $<
$(OUT)/rel/cJSON.o: $(C)/third_party/cjson/cJSON.c $(HDR) | $(OUT)/rel
	$(CC) $(CJSON) -O2 -c -o $@ $<
$(OUT)/libzbarpp.a: $(OUT)/rel/zbar_cpp.o $(OUT)/rel/zbar.o $(OUT)/rel/cJSON.o
	ar rcs $@ $^

# Each variant builds every layer the same way: san with ASan and UBSan,
# plain for macOS's leak checker.
define variant
$(OUT)/$(1)/zbar_cpp.o: src/zbar.cpp $(HDR) | $(OUT)/$(1)
	$(CXX) $(WARN) $(NAMES) -g -O1 $(2) -Iinclude -c -o $$@ $$<
$(OUT)/$(1)/%_test.o: test/%_test.cpp $(HDR) $(C)/test/fakeserver.h $(C)/test/helper.h | $(OUT)/$(1)
	$(CXX) $(WARN) $(NAMES) -g -O1 $(2) -Iinclude -c -o $$@ $$<
$(OUT)/$(1)/quickstart.o: examples/quickstart.cpp $(HDR) | $(OUT)/$(1)
	$(CXX) $(WARN) $(NAMES) -g -O1 $(2) -Iinclude -c -o $$@ $$<
$(OUT)/$(1)/zbar.o: $(C)/src/zbar.c $(HDR) | $(OUT)/$(1)
	$(CC) $(CWARN) $(NAMES) -g -O1 $(2) -I$(C)/include -c -o $$@ $$<
$(OUT)/$(1)/fakeserver.o: $(C)/test/fakeserver.c $(C)/test/fakeserver.h | $(OUT)/$(1)
	$(CC) $(CWARN) -g -O1 $(2) -c -o $$@ $$<
$(OUT)/$(1)/helper.o: $(C)/test/helper.c $(C)/test/helper.h $(HDR) | $(OUT)/$(1)
	$(CC) $(CWARN) $(NAMES) -g -O1 $(2) -c -o $$@ $$<
$(OUT)/$(1)/cJSON.o: $(C)/third_party/cjson/cJSON.c $(HDR) | $(OUT)/$(1)
	$(CC) $(CJSON) -g -O1 $(2) -c -o $$@ $$<
endef
$(eval $(call variant,san,$(SAN)))
$(eval $(call variant,plain,))

LIB_SAN = $(OUT)/san/zbar_cpp.o $(OUT)/san/zbar.o $(OUT)/san/cJSON.o
LIB_PLAIN = $(OUT)/plain/zbar_cpp.o $(OUT)/plain/zbar.o $(OUT)/plain/cJSON.o

$(OUT)/client_test: $(LIB_SAN) $(OUT)/san/client_test.o $(OUT)/san/fakeserver.o
	$(CXX) $(SAN) -o $@ $^ $(LIBS)
$(OUT)/client_test_plain: $(LIB_PLAIN) $(OUT)/plain/client_test.o $(OUT)/plain/fakeserver.o
	$(CXX) -o $@ $^ $(LIBS)
$(OUT)/conformance_test: $(LIB_SAN) $(OUT)/san/conformance_test.o $(OUT)/san/helper.o
	$(CXX) $(SAN) -o $@ $^ $(LIBS)
$(OUT)/quickstart: $(LIB_SAN) $(OUT)/san/quickstart.o
	$(CXX) $(SAN) -o $@ $^ $(LIBS)
# sdk/c's app with a cJSON of its own, linked against libzbarpp.a.
$(OUT)/plain/own_cjson_app.o: $(C)/test/own_cjson_app.c $(C)/test/fakeserver.h $(C)/include/zbar.h | $(OUT)/plain
	$(CC) $(CWARN) -g -O1 -I$(C)/include -c -o $@ $<
$(OUT)/own_cjson_app: $(OUT)/plain/own_cjson_app.o $(OUT)/plain/fakeserver.o $(OUT)/libzbarpp.a
	$(CXX) -o $@ $^ $(LIBS)

test: $(OUT)/client_test
	$(OUT)/client_test

# The same tests without sanitizers, under macOS's leak checker.
leaks: $(OUT)/client_test_plain
	leaks --atExit -- $(OUT)/client_test_plain >$(OUT)/leaks.log 2>&1 || { cat $(OUT)/leaks.log; exit 1; }
	@grep -q ' 0 leaks for 0 total leaked bytes' $(OUT)/leaks.log || { cat $(OUT)/leaks.log; exit 1; }
	@grep ' leaks for ' $(OUT)/leaks.log

# libzbarpp.a's C names are all zbar_ (nm lists them with a leading _); its
# C++ names are mangled, and none of them is cJSON's; clang's own
# __clang_call_terminate, which code that throws needs, is the one other.
# Enough are listed that an empty listing can't pass. Then sdk/c's app with
# its own cJSON.
symbols: $(OUT)/libzbarpp.a $(OUT)/own_cjson_app
	nm -gU $(OUT)/libzbarpp.a >$(OUT)/symbols.txt
	@awk 'NF == 3 { n++; s = $$3; if (s ~ /^__Z/ ? (s ~ /cJSON/ && s !~ /zbar__cJSON/) : (s !~ /^_zbar_/ && s != "___clang_call_terminate")) { print "libzbarpp.a exports " s; bad = 1 } } END { if (n < 100) { print "nm listed " n + 0 " symbols"; bad = 1 } exit bad }' $(OUT)/symbols.txt
	$(OUT)/own_cjson_app

# Against a real server: ZBAR_TESTSERVER as make sets it at the top, or
# else built here with go, so these never skip.
HELPER = $${ZBAR_TESTSERVER:-$(abspath $(OUT))/bin/zbar-testserver}
BUILD_HELPER = if [ -z "$$ZBAR_TESTSERVER" ]; then (cd ../.. && go build -o sdk/cpp/$(OUT)/bin/zbar ./cmd/zbar && go build -o sdk/cpp/$(OUT)/bin/zbar-testserver ./sdk/conformance/testserver); fi
conformance: $(OUT)/conformance_test
	@$(BUILD_HELPER)
	ZBAR_TESTSERVER="$(HELPER)" $(OUT)/conformance_test ../conformance/cases

# The quickstart, against a real server, must print what every SDK's does.
examples: $(OUT)/quickstart $(OUT)/conformance_test
	@$(BUILD_HELPER)
	ZBAR_TESTSERVER="$(HELPER)" $(OUT)/conformance_test --quickstart $(OUT)/quickstart

clean:
	rm -rf $(OUT)
