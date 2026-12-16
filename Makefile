fmt:   ; golangci-lint fmt ./...
tidy:  ; go mod tidy
lint:  ; golangci-lint run ./... && buf lint && $(MAKE) -s breaking
# The API in proto/ against the last commit on main: renumbered, removed or
# retyped fields fail.
breaking: ; buf breaking --against '.git#branch=main'
build: ; go build ./...
test:  ; go test -count=1 -race ./...
fuzz:  ; go test ./schema -run='^$$' -fuzz=FuzzParseFormat -fuzztime=30s && go test ./tuple -run='^$$' -fuzz=FuzzParse -fuzztime=15s
mutants: ; ./scripts/mutants.sh
# Every planted bug's pattern still occurs exactly once in its file, and the
# check itself catches one that doesn't.
mutants-lint: ; python3 scripts/mutants-lint.py --self-test && python3 scripts/mutants-lint.py

# Protos: buf is the installed binary; the Go plugins are tool directives in go.mod.
GEN_CHECK := $(or $(TMPDIR),/tmp)/tupl-gen-check
generate:  ; buf generate
# Regenerates into a scratch directory (buf's clean option empties it first)
# and fails if the committed code differs.
gen-check: ; buf generate -o $(GEN_CHECK) && diff -r gen $(GEN_CHECK)/gen

# A throwaway PostgreSQL for tests: its own data dir and socket, a
# non-default port, no TCP listener, never a system service. Its ICU en-US
# collation sorts differently from byte order, so code that forgets
# COLLATE "C" on keys fails the tests.
PG_DIR  := $(or $(TMPDIR),/tmp)/tupl-pg-icu
PG_PORT := 54329
PG_DSN  := host=$(PG_DIR) port=$(PG_PORT) user=tupl dbname=postgres sslmode=disable
pg-start: ; @test -f $(PG_DIR)/PG_VERSION || initdb -D $(PG_DIR) -A trust -U tupl --locale-provider=icu --icu-locale=en-US --locale=C.UTF-8 >/dev/null && \
	(pg_ctl -D $(PG_DIR) status >/dev/null 2>&1 || pg_ctl -D $(PG_DIR) -l $(PG_DIR)/server.log -w \
	-o "-p $(PG_PORT) -k $(PG_DIR) -c listen_addresses=''" start >/dev/null)
pg-stop: ; @! pg_ctl -D $(PG_DIR) status >/dev/null 2>&1 || pg_ctl -D $(PG_DIR) -m fast -w stop >/dev/null
pg-dsn: ; @echo "$(PG_DSN)"

# Throwaway MongoDB (a single-node replica set) and Redis or Valkey; see
# scripts/testdb.sh.
mongo-start: ; @./scripts/testdb.sh mongo-start
mongo-stop:  ; @./scripts/testdb.sh mongo-stop
redis-start: ; @./scripts/testdb.sh redis-start
redis-stop:  ; @./scripts/testdb.sh redis-stop
# One run at a time owns them: a second fails fast instead of stopping the
# databases under the first. mkdir is atomic, and macOS has no flock. A run
# that died leaves the lock behind; make dbs-stop clears it.
DBS_LOCK := $(or $(TMPDIR),/tmp)/tupl-dbs.lock
dbs-lock:  ; @mkdir "$(DBS_LOCK)" 2>/dev/null || { echo "another run holds the test databases ($(DBS_LOCK)); if none is running, make dbs-stop clears it" >&2; exit 1; }
dbs-start: dbs-lock pg-start mongo-start redis-start
dbs-stop:  ; @$(MAKE) -s pg-stop; ./scripts/testdb.sh mongo-stop; ./scripts/testdb.sh redis-stop; rmdir "$(DBS_LOCK)" 2>/dev/null || true

# The SDK conformance cases (sdk/conformance/cases) run against a real
# `tupl serve`, which the helper starts for each case. Runners find the
# helper in TUPL_TESTSERVER; it finds tupl next to itself.
SDK_BIN := $(or $(TMPDIR),/tmp)/tupl-sdk-bin
sdk-bin: ; go build -o $(SDK_BIN)/tupl ./cmd/tupl && go build -o $(SDK_BIN)/tupl-testserver ./sdk/conformance/testserver
# Every SDK's gate and conformance runner: the Go client against the server
# and the embedded engine, then TypeScript, Python, Rust, Java, C, C++ and Zig.
sdk-check: sdk-bin ; TUPL_TESTSERVER=$(SDK_BIN)/tupl-testserver go test -count=1 -run Conformance ./client . && \
	TUPL_TESTSERVER=$(SDK_BIN)/tupl-testserver $(MAKE) -s sdk-ts && \
	TUPL_TESTSERVER=$(SDK_BIN)/tupl-testserver $(MAKE) -s sdk-python && \
	TUPL_TESTSERVER=$(SDK_BIN)/tupl-testserver $(MAKE) -s sdk-rust && \
	TUPL_TESTSERVER=$(SDK_BIN)/tupl-testserver $(MAKE) -s sdk-java && \
	TUPL_TESTSERVER=$(SDK_BIN)/tupl-testserver $(MAKE) -s sdk-c && \
	TUPL_TESTSERVER=$(SDK_BIN)/tupl-testserver $(MAKE) -s sdk-cpp && \
	TUPL_TESTSERVER=$(SDK_BIN)/tupl-testserver $(MAKE) -s sdk-zig
# C: the system libcurl and the vendored cJSON (checked against upstream's
# hashes, its functions renamed tupl__cJSON_*); the tests under ASan and
# UBSan, under TSan, under leaks, the exported names, the shared cases, the
# quickstart, and 30s of libFuzzer from Homebrew LLVM. See sdk/c/README.md.
sdk-c: ; $(MAKE) -s -C sdk/c check
# C++: a wrapper over sdk/c, built with it under the same renames; its tests
# under ASan and UBSan, under leaks, its exported names, the shared cases
# and the quickstart. See sdk/cpp/README.md.
sdk-cpp: ; $(MAKE) -s -C sdk/cpp check
# Zig: a wrapper over sdk/c built by build.zig with Zig 0.17.x; its tests
# (run as a plain process), under leaks, the shared cases and the
# quickstart. See sdk/zig/README.md.
sdk-zig: ; $(MAKE) -s -C sdk/zig check
# Java: release 21, built with the JDK below (make TUPL_JAVA_HOME=... to use
# another); dependencies from Maven Central only (settings.xml), checked
# strictly against their checksums (-C); javac's lint as errors.
TUPL_JAVA_HOME ?= /opt/homebrew/opt/openjdk@21
sdk-java: ; cd sdk/java && JAVA_HOME=$(TUPL_JAVA_HOME) mvn -B -q -C -s settings.xml verify
# Rust: the locked dependencies; formatting, clippy with warnings as errors,
# the library without its default features, then every test with every
# feature (the tests use both clients).
sdk-rust: ; cd sdk/rust && cargo fmt --check && cargo clippy --all-targets --all-features --locked -q -- -D warnings && \
	cargo build --no-default-features --locked -q && $(MAKE) -s -C ../.. sdk-rust-test
sdk-rust-test: ; cd sdk/rust && cargo test --all-features --locked -q
# Python: the oldest supported version and the newest installed one, each in
# its own locked environment. uv never downloads an interpreter: that would be
# a toolchain install.
PY_VERSIONS := 3.12 3.15
PY_ENV := UV_PYTHON_DOWNLOADS=never
sdk-python: ; cd sdk/python && $(PY_ENV) uv lock --check && \
	for v in $(PY_VERSIONS); do $(PY_ENV) UV_PROJECT_ENVIRONMENT=.venv-$$v uv sync --locked --python $$v -q || exit 1; done && \
	$(MAKE) -s -C ../.. sdk-python-test
sdk-python-test: ; cd sdk/python && $(PY_ENV) UV_PROJECT_ENVIRONMENT=.venv-3.12 uv run --locked --no-sync ruff format --check . && \
	$(PY_ENV) UV_PROJECT_ENVIRONMENT=.venv-3.12 uv run --locked --no-sync ruff check . && \
	for v in $(PY_VERSIONS); do $(PY_ENV) UV_PROJECT_ENVIRONMENT=.venv-$$v uv run --locked --no-sync --python $$v pytest -q -p no:cacheprovider || exit 1; done
# TypeScript: exactly the locked dev dependencies, no install scripts; then
# both builds, the type check of tests and examples, and the tests: the
# examples on Node.js, Bun and Deno, and the browser tests in headless Chrome.
sdk-ts: ; cd sdk/ts && npm ci --ignore-scripts --no-audit --no-fund --loglevel=error && $(MAKE) -s -C ../.. sdk-ts-test
sdk-ts-test: ; cd sdk/ts && npm run -s build && npm run -s check && npm test

# Database tests skip only when their TUPL_TEST_* variable is unset; check
# starts every server and sets them all.
TEST_ENV = TUPL_TEST_POSTGRES="$(PG_DSN)" TUPL_TEST_MONGO="$$(./scripts/testdb.sh mongo-uri)" TUPL_TEST_REDIS="$$(./scripts/testdb.sh redis-url)" TUPL_TESTSERVER=$(SDK_BIN)/tupl-testserver
test-all: dbs-start sdk-bin ; $(TEST_ENV) go test -count=1 -race ./...; s=$$?; $(MAKE) -s dbs-stop; exit $$s

# The website, written to site/dist and published nowhere: the TypeScript,
# compiled by the locked dev dependencies (no install scripts); then the
# pages from the docs and site/src, the landing page's snippets cut from
# files the tests run, and the playground's engine built to WebAssembly with
# this Go. The build fails on a broken link, a missing snippet source, an
# asset from elsewhere, or inline script or style. It also builds the
# standalone playground, as tupl serves it, in internal/playground/dist.
site: ; cd site && npm ci --ignore-scripts --no-audit --no-fund --loglevel=error && npx tsc -p tsconfig.json && cd .. && go run ./site/build -playground internal/playground/dist
# bin/tupl with the playground in it (the playground build tag); a plain go
# build or go install has none, and says so when asked for it.
tupl: site ; go build -tags playground -o bin/tupl ./cmd/tupl
# The site's Go tests, the packages that serve the playground built with it,
# the engine's JavaScript API under Node, and the pages in the installed
# Chrome, from a static server and from bin/tupl: headless, with a
# throwaway profile, failing on any request to anywhere but the local server.
site-check: tupl ; go test -count=1 ./site/... && go test -count=1 -tags nocel ./site/engine/playground && \
	go test -count=1 -tags playground ./internal/playground ./server ./cmd/tupl && \
	TUPL_BIN=$(CURDIR)/bin/tupl node --test site/test/engine.test.mjs site/test/e2e.test.mjs

# Benchmarks at the target size on every datastore (scripts/bench), with
# throwaway databases. The report goes to stdout; docs/benchmarks.md holds
# the last one published, with its machine and commit.
bench: dbs-start ; $(TEST_ENV) go run ./scripts/bench -lookups 20; s=$$?; $(MAKE) -s dbs-stop; exit $$s

check: ; go mod tidy -diff && golangci-lint fmt --diff ./... && go vet ./... && golangci-lint run ./... && buf lint && $(MAKE) -s mutants-lint && $(MAKE) -s breaking && $(MAKE) -s gen-check && go build ./... && $(MAKE) -s test-all && $(MAKE) -s sdk-check && $(MAKE) -s site-check

.PHONY: bench site tupl site-check sdk-bin sdk-check sdk-c sdk-cpp sdk-zig sdk-ts sdk-ts-test sdk-python sdk-python-test sdk-rust sdk-rust-test sdk-java breaking mutants-lint dbs-lock fmt tidy lint build test test-all fuzz mutants generate gen-check check pg-start pg-stop pg-dsn mongo-start mongo-stop redis-start redis-stop dbs-start dbs-stop
