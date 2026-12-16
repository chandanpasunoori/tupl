# Benchmarks

`make bench` measures tupl at the spec's target size on every datastore, with throwaway PostgreSQL, MongoDB and Redis, and prints a report like the one below (`scripts/bench`).

## Method

- **Dataset**: `internal/workload` at the target size, 199,564 relationships: 5,000 users each in 3 of 250 groups, some groups nested; a tree of 1,000 folders that groups view and edit; and 30,000 documents. Each document has a folder, an owner, three viewers and an editor; one in 60 bans a user, and one in 300 is public. Its `view` permission is `(viewer + edit + parent->view) - banned`, so a check follows the folder tree and subtracts bans. The data is dense: a user can view about 8,600 documents on average, and a few can view nearly all.
- **Load**: the time to write the schema and every relationship in batches of 1,000, through the datastore's API.
- **Through a server**: each datastore is served by `tupl serve`'s server, started in the benchmark's own process, and measured through the Go client over loopback HTTP, as an application would call it. Network latency to a real server isn't in the numbers; the HTTP and JSON work is.
- **Check, cold**: 2,000 distinct checks of `document#view`, spread over users and documents (579 of them allowed), each asked once. The server's cache hit counter is read before and after, and must not move.
- **Check, cached**: the same 2,000 again, every one answered from the server's check cache; the counter confirms all 2,000 hits.
- **Lookup**: every document 20 users can view (`LookupResources`), read whole in pages of 1,000, the server's default. The p99 of 20 lookups is the slowest of them. **First page** is the time to the first 1,000 documents.
- **Walk**: the time to walk back from the same users once, in process (`eval.Evaluator.Reach`). A lookup's first page does this walk before it checks; the later pages find it in the server's walk cache.
- **Walk cache**: the server's `tupl_walk_cache_requests_total` and `tupl_walk_cache_evictions_total`, read before and after the lookups. Each lookup must miss once, on its first page, and hit on every later page, or the datastore's row fails.
- **Compare**: `tupl compare` between the dataset under its schema and under one that no longer subtracts bans, in memory.

## Results

Measured 2026-12-15 at commit db6876b, on an Apple M1 Max with 10 CPUs and 32 GB, darwin/arm64, go1.27.4. The datastores are local: PostgreSQL 18 on a Unix socket, MongoDB as a single-node replica set, and Redis with every write fsynced (appendfsync always), all on the same machine. Other desktop applications were running.

| Datastore | Load | Check, cold p50 / p99 | Check, cached p50 / p99 | Lookup p50 / p99 | First page p50 / p99 | Walk p50 / p99 |
| :-- | --: | --: | --: | --: | --: | --: |
| memory | 582 ms | 0.17 ms / 0.32 ms | 0.07 ms / 0.11 ms | 51.3 ms / 342 ms | 15.6 ms / 45.4 ms | 3.8 ms / 25.9 ms |
| sqlite | 9645 ms | 1.4 ms / 2.8 ms | 0.08 ms / 0.18 ms | 689 ms / 4359 ms | 159 ms / 381 ms | 31.4 ms / 215 ms |
| postgres | 27.1 s | 4.2 ms / 8.9 ms | 0.08 ms / 0.19 ms | 1778 ms / 13.0 s | 386 ms / 708 ms | 30.4 ms / 223 ms |
| mongo | 26.2 s | 18.6 ms / 38.0 ms | 0.07 ms / 0.13 ms | 9149 ms / 85.3 s | 1826 ms / 2880 ms | 138 ms / 881 ms |
| redis | 3995 ms | 7.6 ms / 15.5 ms | 0.07 ms / 0.13 ms | 3675 ms / 24.8 s | 800 ms / 1314 ms | 60.0 ms / 389 ms |

A lookup returned 8,561 documents on average, in 9 pages.

The server's walk cache over the 20 lookups, and the slowest lookup taken apart: its first page walks and checks, and its later pages find the walk in the cache and only check.

| Datastore | Walk cache hits / misses / evictions | Slowest lookup | Pages | First page | Later pages | Its walk |
| :-- | --: | --: | --: | --: | --: | --: |
| memory | 160 / 20 / 0 | 342 ms | 25 | 32.9 ms | 309 ms | 16.4 ms |
| sqlite | 160 / 20 / 0 | 4359 ms | 25 | 317 ms | 4042 ms | 123 ms |
| postgres | 160 / 20 / 0 | 13.0 s | 25 | 641 ms | 12.3 s | 134 ms |
| mongo | 160 / 20 / 0 | 85.3 s | 25 | 2880 ms | 82.4 s | 452 ms |
| redis | 160 / 20 / 0 | 24.8 s | 25 | 1314 ms | 23.4 s | 220 ms |

**Compare**, the schema against one that no longer subtracts banned users, in memory with 10 workers: **3 min 37 s** for 6,002 subjects. Each side allows about 59.9 million accesses; 235 differ, in 9 groups. The Go runtime's peak memory was 2.2 GB.

### Before the walk cache

Measured 2026-12-14 at commit 76d528e, on the same machine, before lookups kept their walk between pages (commit 588405f). Every page walked again. Checks and Compare are unchanged by it; the lookups:

| Datastore | Lookup p50 / p99 | First page p50 / p99 | Walk p50 / p99 |
| :-- | --: | --: | --: |
| memory | 85.1 ms / 1069 ms | 16.7 ms / 47.6 ms | 4.3 ms / 30.2 ms |
| sqlite | 855 ms / 9838 ms | 158 ms / 376 ms | 31.1 ms / 227 ms |
| postgres | 3550 ms / 15.7 s | 489 ms / 2909 ms | 41.6 ms / 253 ms |
| mongo | 9950 ms / 72.0 s | 2158 ms / 3554 ms | 135 ms / 1037 ms |
| redis | 4596 ms / 30.0 s | 780 ms / 1273 ms | 63.2 ms / 369 ms |

Both runs measure the same 20 users. Each of the slowest user's 25 pages used to walk; now 24 of those walks are saved. By its walk above, that's about 3.2 s on PostgreSQL and 5.3 s on Redis, and its lookup fell by about that much: from 15.7 s to 13.0 s, and from 30.0 s to 24.8 s. In memory and on SQLite it fell by more than the walks account for, from 1069 ms to 342 ms and from 9.8 s to 4.4 s. On MongoDB it saved 24 walks of 452 ms, about 11 s, yet measured 72.0 s before and 85.3 s now: there, the checks vary between runs by more than the walks cost.

What's left of a lookup is one walk, and checking the candidates page by page. On the slowest user's later pages, a page of checks takes about 13 ms in memory, 170 ms on SQLite, 0.5 s on PostgreSQL, 1 s on Redis and 3.4 s on MongoDB. Reading a page's candidates in batches is the next step.

**Noise.** Each p99 here is the slowest of 20 lookups, a single user, so it moves from run to run. A run at commit 5ab8650, with the same engine under its old name, measured MongoDB's at 65.2 s, against 85.3 s here. Compare p50s between runs, and trust a p99 only for a large difference.

## Reading them

- A cached check costs the same on every datastore, about 0.1 ms, because the store isn't asked. A cold check costs what the store's queries cost: from 0.2 ms in memory to 18 ms on MongoDB, which answers each of a check's several small queries in about a millisecond.
- Lookups grow with what a user can see, not with the number of documents. The slowest of the 20 users here sees between 24,000 and 25,000 documents, which is 25 pages. The first page walks; the server keeps the walk, by revision, and later pages only check (see the server docs). On a store a check reaches over the network, checking candidates one at a time is most of a lookup.
- Compare's time grows with the accesses it checks, about 120 million here, at roughly 14 µs of CPU each. Its answers are Check's own.
