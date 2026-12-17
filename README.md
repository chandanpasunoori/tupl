# tupl

tupl is relationship-based access control (ReBAC) in the style of Zanzibar and SpiceDB, built for applications with a few thousand users and plenty of traffic. You can embed it as a Go library or run it as a server.

Website, docs and a playground in the browser: [chandanpasunoori.github.io/tupl](https://chandanpasunoori.github.io/tupl/).

**The name.** tupl was first called zbar, short for Zanzibar, the Google paper it follows. It was renamed because zbar is already the name of a well-known barcode reader and its packages. tupl is for the relation tuples that Zanzibar stores.

You describe your types, relations and permissions in a schema, store relationships such as "alice is an editor of the readme", and ask questions such as "can alice edit the readme?".

Status: done are the schema language, type checker and formatter; Check, BulkCheck, Explain, Expand and the lookups; the embedded Go API and the Go client, one interface over both; memory, SQLite, PostgreSQL, MongoDB and Redis datastores (Redis tested on Valkey 9.2, using only commands Redis 7.2 also has); the server (gRPC and HTTP/JSON, API keys, consistency tokens, a watch-driven cache, metrics, decision logs); the `tupl` CLI, locally and against a server; SDKs for TypeScript, Python, Rust, Java, C, C++ and Zig; the website, with a playground that runs the engine in the browser and in the `tupl` binary; migration tools (shadow mode, replay, exhaustive compare and a guarded import); expiring relationships and caveats (conditions in CEL, with SpiceDB's syntax), on every datastore and in every SDK; and benchmarks at the target size.

## Install

The server and CLI: download the archive for your system, Linux, macOS or Windows on Intel or ARM, from the [releases](https://github.com/chandanpasunoori/tupl/releases), or run `go install github.com/chandanpasunoori/tupl/cmd/tupl@latest`, which builds it without the [playground](docs/server.md#the-playground). Each release lists the archives' SHA-256 checksums, and `gh attestation verify FILE --repo chandanpasunoori/tupl` checks that GitHub's release workflow built a file. On macOS, a binary downloaded with a browser is blocked until you allow it in System Settings, under Privacy & Security; one fetched with curl is not. The engine, to embed in a Go program: `go get github.com/chandanpasunoori/tupl`.

Clients for other languages:

| Language | Package | Install |
| :-- | :-- | :-- |
| TypeScript, JavaScript | [`tupl-client`](https://www.npmjs.com/package/tupl-client) on npm | `npm install tupl-client` |
| Python | [`tupl-client`](https://pypi.org/project/tupl-client/) on PyPI, imported as `tupl` | `pip install tupl-client` |
| Rust | [`tupl-client`](https://crates.io/crates/tupl-client) on crates.io, imported as `tupl` | `cargo add tupl-client` |
| Java | [`io.github.chandanpasunoori.tupl:tupl`](https://central.sonatype.com/artifact/io.github.chandanpasunoori.tupl/tupl) on Maven Central | see [sdk/java](sdk/java/README.md) |
| C, C++, Zig | from this repository | see [sdk/c](sdk/c/README.md), [sdk/cpp](sdk/cpp/README.md), [sdk/zig](sdk/zig/README.md) |

## Quick start

```go
ctx := context.Background()
z := tupl.New(memory.New())

_, err := z.WriteSchema(ctx, `
	definition user {}

	definition folder {
		relation viewer: user
		permission view = viewer
	}

	definition document {
		relation parent: folder
		relation editor: user
		relation banned: user
		permission edit = editor
		permission view = (edit + parent->view) - banned
	}`)

_, err = z.Grant(ctx,
	tupl.User("alice").As("editor").On("document", "readme"),
	tupl.User("bob").As("viewer").On("folder", "docs"),
	tupl.Object("folder", "docs").As("parent").On("document", "readme"),
)

ok, err := z.Check(ctx, tupl.User("bob").Can("view").On("document", "readme")) // true
_, why, err := z.Explain(ctx, tupl.User("bob").Can("view").On("document", "readme"))
fmt.Print(why)
```

```
✓ document:readme#view = (edit + parent->view) - banned
  ✓ (edit + parent->view) - banned
    ✓ edit + parent->view
      ✓ parent->view
        ✓ document:readme#parent@folder:docs
          ✓ folder:docs#view = viewer
            ✓ folder:docs#viewer
              ✓ folder:docs#viewer@user:bob
    ✗ document:readme#banned (no relationship grants user:bob)
```

Writes are atomic. A write can carry conditions checked before it or against the state it produces. To move a document and keep its account's last owner in one transaction:

```go
_, err = z.Write(ctx,
	tupl.Delete(tupl.Object("folder", "old").As("parent").On("document", "readme")),
	tupl.Touch(tupl.Object("folder", "new").As("parent").On("document", "readme")),
)
_, err = z.Write(ctx,
	tupl.Delete(tupl.User("alice").As("owner").On("account", "acme")),
	tupl.Ensure(tupl.Match("account", "acme", "owner")), // fails if no owner would remain
)
```

## Server

```
go install github.com/chandanpasunoori/tupl/cmd/tupl@latest

tupl key new --scope admin --name ops   # prints a key once, and the line for the keys file
tupl serve --datastore sqlite:tupl.db --keys-file keys

curl -s localhost:8080/tupl.v1.PermissionsService/Check -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{"resource":{"type":"document","id":"readme"},"permission":"view","subject":{"type":"user","id":"bob"}}'
```

See [docs/server.md](docs/server.md) for consistency, scopes, limits, metrics and configuration.

## CLI

Local files:

```
tupl validate tests.yaml               # schema, relationships, assertions and expected relations, in SpiceDB's format
tupl schema validate --strict s.zed    # type-check; --strict fails on warnings
tupl schema fmt -w s.zed               # format in place; --check for CI
```

Against a server (`TUPL_SERVER` and `TUPL_KEY`, or `--server` and `--key`):

```
tupl schema write s.zed                # refuses to orphan relationships; --dry-run, --force
tupl schema diff s.zed                 # what would change, and what would be orphaned
tupl rel write document:readme#viewer@user:alice
tupl rel import relationships.txt      # one relationship per line, in batches
tupl check document:readme view user:alice --explain   # exit 0 allowed, 1 denied or conditional
tupl check document:plan view user:cy --context '{"user_ip": "10.1.2.3"}'   # parameters for caveats
tupl lookup resources document view user:alice
tupl lookup subjects document:readme view user
tupl expand document:readme view
tupl rel read document:readme          # or --subject user:alice
tupl rel delete --where document --subject user:alice --dry-run
tupl rel export > backup.txt
tupl replay decisions.txt server       # the old system's decisions against tupl; exit 1 on a difference
tupl compare server server --b-schema new.zed   # every access a schema change would change
tupl rel import translated.txt --legacy old-system.txt   # refused, writing nothing, if access widens
tupl playground model.yaml             # the browser playground, opened with a validation file (make tupl)
```

## Running it in containers

`Dockerfile` builds the server image, and `deploy/compose/` has a docker-compose file for each datastore. They are written but not yet tested: the machine they were written on had no working Docker daemon.

## Docs

- [Concepts](docs/concepts.md): objects, relationships, schemas, checks, lookups and revisions, and what tupl leaves to your application.
- [Schema language](docs/schema.md): syntax, type checking, ids, evaluation semantics, schema changes, and every known difference from SpiceDB.
- [Server](docs/server.md): the API over HTTP/JSON and gRPC, consistency, API keys, limits, metrics, decision logs, configuration.
- [API reference](docs/api.md): every method, with its fields, scope and an example.
- [Operations](docs/operations.md): choosing a datastore, several instances, alerts, key rotation, schema changes, backups.
- [Datastores](docs/datastore.md): the backend contract, the backends, benchmarks, and testing against PostgreSQL.
- [SDKs](docs/sdks.md): the API every SDK shares, the rules they all follow (deny unless explicit, retries, timeouts, keys), and the Go client.
- [Benchmarks](docs/benchmarks.md): Check, cached and cold, and Lookup on every datastore at the target size, and compare's run time.
- [Migrating to tupl](docs/migration.md): the steps of a migration, shadow mode, replaying the old system's decisions, comparing all the access two sources give, and the guarded import.
- [Compared with SpiceDB and OpenFGA](docs/comparison.md): what each does today, and what tupl doesn't have yet.

## Development

```
make check                                        # tidy, fmt, vet, lint, buf lint, generated code, go test -race with PostgreSQL
make fuzz                                         # fuzz the schema parser and the relationship parser
go test ./eval -run TestMatchesReference -v -cases=5000 -seed=7   # property tests against the naive reference
make mutants                                      # plant each bug in scripts/mutants.txt; every one must be caught
make site                                         # the website, in site/dist: docs, landing page, playground
make tupl                                         # bin/tupl with the playground built in (tupl playground, serve --playground)
make site-check                                   # its tests, the engine under Node, the pages in headless Chrome
```

The website is static, so any static host serves `site/dist`. It loads nothing from anywhere else, and works from a folder (GitHub Pages serves a project's site at `/name/`). Serve `.wasm` files as `application/wasm` if the host lets you; the playground still loads when it doesn't. Run `go run ./site/build` alone to rebuild without reinstalling the TypeScript compiler.

New datastore backends run the shared suite in `datastore/conformance` unchanged.

## How tupl is built

tupl is my design. I've worked on it through several earlier versions, and this one keeps the architecture I settled on:

- SpiceDB's schema language;
- one interface over the embedded engine and the server;
- revision tokens for consistency;
- five datastores behind one conformance suite;
- SDKs that deny unless the server explicitly allows.

Most of the code in this version, including the SDKs and the website, was written by an AI coding assistant, working from my specification under my direction and review. I don't take that code on trust. Everything is checked by tests that can fail:

- property tests against a separate, deliberately simple reference evaluator;
- fuzzing of the schema and relationship parsers;
- one conformance suite across all five datastores, and one set of cases that all eight SDKs run against a real server;
- nearly 600 planted bugs that the tests must each catch (`make mutants`);
- end-to-end tests of the website and playground in a real browser.

If something is wrong, open an issue. I answer them myself.

## License

Apache-2.0; see the LICENSE and NOTICE files. Copyright 2026 Chandan Pasunoori.
