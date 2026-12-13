fmt:   ; golangci-lint fmt ./...
tidy:  ; go mod tidy
lint:  ; golangci-lint run ./... && buf lint
build: ; go build ./...
test:  ; go test -count=1 -race ./...
fuzz:  ; go test ./schema -run='^$$' -fuzz=FuzzParseFormat -fuzztime=30s && go test ./tuple -run='^$$' -fuzz=FuzzParse -fuzztime=15s
mutants: ; ./scripts/mutants.sh

# Protos: buf is the installed binary; the Go plugins are tool directives in go.mod.
GEN_CHECK := $(or $(TMPDIR),/tmp)/zbar-gen-check
generate:  ; buf generate
# Regenerates into a scratch directory (buf's clean option empties it first)
# and fails if the committed code differs.
gen-check: ; buf generate -o $(GEN_CHECK) && diff -r gen $(GEN_CHECK)/gen
# buf breaking needs a baseline commit to compare against. Once one exists,
# add `buf breaking --against '.git#branch=main'` to check.

# A throwaway PostgreSQL for tests: its own data dir and socket, a
# non-default port, no TCP listener, never a system service. Its ICU en-US
# collation sorts differently from byte order, so code that forgets
# COLLATE "C" on keys fails the tests.
PG_DIR  := $(or $(TMPDIR),/tmp)/zbar-pg-icu
PG_PORT := 54329
PG_DSN  := host=$(PG_DIR) port=$(PG_PORT) user=zbar dbname=postgres sslmode=disable
pg-start: ; @test -f $(PG_DIR)/PG_VERSION || initdb -D $(PG_DIR) -A trust -U zbar --locale-provider=icu --icu-locale=en-US --locale=C.UTF-8 >/dev/null && \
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
dbs-start: pg-start mongo-start redis-start
dbs-stop:  ; @$(MAKE) -s pg-stop; ./scripts/testdb.sh mongo-stop; ./scripts/testdb.sh redis-stop

# Database tests skip only when their ZBAR_TEST_* variable is unset; check
# starts every server and sets them all.
TEST_ENV = ZBAR_TEST_POSTGRES="$(PG_DSN)" ZBAR_TEST_MONGO="$$(./scripts/testdb.sh mongo-uri)" ZBAR_TEST_REDIS="$$(./scripts/testdb.sh redis-url)"
test-all: dbs-start ; $(TEST_ENV) go test -count=1 -race ./...; s=$$?; $(MAKE) -s dbs-stop; exit $$s

check: ; go mod tidy -diff && golangci-lint fmt --diff ./... && go vet ./... && golangci-lint run ./... && buf lint && $(MAKE) -s gen-check && go build ./... && $(MAKE) -s test-all

.PHONY: fmt tidy lint build test test-all fuzz mutants generate gen-check check pg-start pg-stop pg-dsn mongo-start mongo-stop redis-start redis-stop dbs-start dbs-stop
