# Benchmarks

`make bench` measures zbar at the spec's target size on every datastore, with throwaway PostgreSQL, MongoDB and Redis, and prints a report like the one below (`scripts/bench`).

## Method

- **Dataset**: `internal/workload` at the target size, 199,564 relationships: 5,000 users each in 3 of 250 groups, some groups nested; a tree of 1,000 folders that groups view and edit; and 30,000 documents. Each document has a folder, an owner, three viewers and an editor; one in 60 bans a user, and one in 300 is public. Its `view` permission is `(viewer + edit + parent->view) - banned`, so a check follows the folder tree and subtracts bans. The data is dense: a user can view about 8,600 documents on average, and a few can view nearly all.
- **Load**: the time to write the schema and every relationship in batches of 1,000, through the datastore's API.
- **Through a server**: each datastore is served by `zbar serve`'s server, started in the benchmark's own process, and measured through the Go client over loopback HTTP, as an application would call it. Network latency to a real server isn't in the numbers; the HTTP and JSON work is.
- **Check, cold**: 2,000 distinct checks of `document#view`, spread over users and documents (579 of them allowed), each asked once. The server's cache hit counter is read before and after, and must not move.
- **Check, cached**: the same 2,000 again, every one answered from the server's check cache; the counter confirms all 2,000 hits.
- **Lookup**: every document 20 users can view (`LookupResources`), read whole in pages of 1,000, the server's default. The p99 of 20 lookups is the slowest of them. **First page** is the time to the first 1,000 documents.
- **Walk**: the time to walk back from the same users once, in process (`eval.Evaluator.Reach`). This is the part of a lookup that each page repeats; see below.
- **Compare**: `zbar compare` between the dataset under its schema and under one that no longer subtracts bans, in memory.

## Results

Measured 2026-12-14 at commit 76d528e, on an Apple M1 Max with 10 CPUs and 32 GB, darwin/arm64, go1.27.4. The datastores are local: PostgreSQL 18 on a Unix socket, MongoDB as a single-node replica set, and Redis with every write fsynced (appendfsync always), all on the same machine. Other desktop applications were running.

| Datastore | Load | Check, cold p50 / p99 | Check, cached p50 / p99 | Lookup p50 / p99 | First page p50 / p99 | Walk p50 / p99 |
| :-- | --: | --: | --: | --: | --: | --: |
| memory | 634 ms | 0.20 ms / 0.49 ms | 0.08 ms / 0.13 ms | 85.1 ms / 1069 ms | 16.7 ms / 47.6 ms | 4.3 ms / 30.2 ms |
| sqlite | 9775 ms | 1.5 ms / 3.0 ms | 0.08 ms / 0.15 ms | 855 ms / 9838 ms | 158 ms / 376 ms | 31.1 ms / 227 ms |
| postgres | 62.1 s | 4.4 ms / 9.7 ms | 0.08 ms / 0.17 ms | 3550 ms / 15.7 s | 489 ms / 2909 ms | 41.6 ms / 253 ms |
| mongo | 26.4 s | 18.5 ms / 40.4 ms | 0.09 ms / 0.15 ms | 9950 ms / 72.0 s | 2158 ms / 3554 ms | 135 ms / 1037 ms |
| redis | 4140 ms | 7.6 ms / 16.9 ms | 0.10 ms / 0.17 ms | 4596 ms / 30.0 s | 780 ms / 1273 ms | 63.2 ms / 369 ms |

A lookup returned 8,561 documents on average, in 9 pages.

**Compare**, the schema against one that no longer subtracts banned users, in memory with 10 workers: **3 min 44 s** for 6,002 subjects. Each side allows about 59.9 million accesses; 235 differ, in 9 groups. The Go runtime's peak memory was 2.2 GB.

## Reading them

- A cached check costs the same on every datastore, about 0.1 ms, because the store isn't asked. A cold check costs what the store's queries cost: from 0.2 ms in memory to 18 ms on MongoDB, which answers each of a check's several small queries in about a millisecond.
- Lookups grow with what a user can see, not with the number of documents. The slowest lookups are users who see nearly all 30,000 documents, which is 30 pages. **Every page walks again**, so for them the walk alone takes 0.9 s of the 1.07 s in memory, 6.8 s of 9.8 s on SQLite, 7.6 s of 15.7 s on PostgreSQL, 31 s of 72 s on MongoDB, and 11 s of 30 s on Redis. The rest is checking each candidate. Keeping a subject's walk between the pages of one lookup is the next change; until then, a larger page means fewer walks.
- Compare's time grows with the accesses it checks, about 120 million here, at roughly 14 µs of CPU each. Its answers are Check's own.
