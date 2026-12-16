# Compared with SpiceDB and OpenFGA

tupl, SpiceDB and OpenFGA answer the same question, in the style of Google's Zanzibar paper: given the relationships stored, does this subject have this permission on this object? This page sets out what tupl does today next to the other two.

The tupl column is checked against this repository. The other two columns were written from memory of each project's documentation and haven't been checked against it, so every row about them is marked unverified. Both projects move quickly: read their docs before you decide.

## In short

- **Choose SpiceDB or OpenFGA** if you need years of production use behind you.
- **Consider tupl** if you want access control embedded in a Go process with the same interface as a remote server, on a datastore you already run, with an explanation for every check. It is built for applications with a few thousand users and plenty of traffic.

## Side by side

| | tupl | SpiceDB | OpenFGA | Status |
| :-- | :-- | :-- | :-- | :-- |
| License | Apache-2.0 | Apache-2.0 | Apache-2.0 | others unverified |
| Written in | Go | Go | Go | others unverified |
| Schema | SpiceDB's language; many SpiceDB schemas load unchanged, and the differences are listed | its schema language | its own modeling language, as a DSL or JSON | others unverified |
| Conditions at check time | caveats, in CEL, with SpiceDB's syntax | caveats, in CEL | conditions, in CEL | others unverified |
| Expiring relationships | yes, swept from storage after a grace | yes | through a condition on the time | others unverified |
| Datastores | memory, SQLite, PostgreSQL, MongoDB, Redis | memory, PostgreSQL, CockroachDB, Spanner, MySQL | memory, PostgreSQL, MySQL, SQLite | others unverified |
| Consistency per request | the newest revision seen, at least as fresh as a token, an exact snapshot, or the head | the same four modes | a choice between lower latency and higher consistency | others unverified |
| Client libraries | Go, TypeScript, Python, Rust, Java, C, C++, Zig | Go, Java, Python, Ruby, Node.js, .NET, among others | Go, JavaScript, Python, Java, .NET, among others | others unverified |
| Production use | none yet | years, at many companies | years, at many companies | others unverified |

## What tupl has that this page doesn't compare

These are checked in this repository. Whether the other projects have something like them isn't, so they aren't in the table.

- **One interface, embedded or remote.** In Go, `tupl.API` is implemented by the engine, which runs in your process over a datastore, and by the client, which talks to a server. The conformance cases run against both.
- **Explain** returns the tree behind any check: the relationships that granted it, or where each path stopped.
- **Postconditions** on writes: a write can require that some relationships still match in the state it produces, in the same transaction.
- **Cycles in the data** are solved as a least fixpoint, and are an error only when the answer is undefined.
- **Schema changes** that would strand stored relationships are refused unless forced, and `tupl schema diff` shows what would be stranded.
- **The type checker warns** when a permission mixes operators without parentheses, because the precedence isn't what most people expect.
- **Deny unless explicit** in every SDK: a check is allowed only when the server's result is exactly `RESULT_HAS_PERMISSION`, and a shared table of replies that must be denied runs in every SDK's tests.
- **A caveat that fails to evaluate is an unknown, not an abort**: a union with an allowed branch elsewhere still allows, and the answer doesn't depend on the order the evaluator met things in. A property test checks three-valued answers against a reference.

## What tupl doesn't have yet

- Production use, and a tested container image: the Dockerfile and compose files are written but haven't run.
