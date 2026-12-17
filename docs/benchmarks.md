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

Measured 2026-12-16 at commit 8db60ee, on an Apple M1 Max with 10 CPUs and 32 GB, darwin/arm64, go1.27.4. The datastores are local: PostgreSQL 18 on a Unix socket, MongoDB as a single-node replica set, and Redis with every write fsynced (appendfsync always), all on the same machine. Other desktop applications were running.

| Datastore | Load | Check, cold p50 / p99 | Check, cached p50 / p99 | Bulk check of 1,000, cold p50 / max | Lookup p50 / p99 | First page p50 / p99 | Walk p50 / p99 |
| :-- | --: | --: | --: | --: | --: | --: | --: |
| memory | 609 ms | 0.23 ms / 0.52 ms | 0.10 ms / 0.15 ms | 108 ms / 116 ms | 75.9 ms / 432 ms | 18.9 ms / 67.7 ms | 5.4 ms / 32.4 ms |
| sqlite | 10.0 s | 1.4 ms / 3.3 ms | 0.07 ms / 0.13 ms | 1225 ms / 1244 ms | 337 ms / 2021 ms | 92.9 ms / 382 ms | 39.0 ms / 298 ms |
| postgres | 29.0 s | 3.1 ms / 6.3 ms | 0.07 ms / 0.15 ms | 1551 ms / 1607 ms | 520 ms / 2171 ms | 112 ms / 215 ms | 19.1 ms / 132 ms |
| mongo | 24.9 s | 11.6 ms / 24.2 ms | 0.07 ms / 0.13 ms | 1010 ms / 1092 ms | 339 ms / 2083 ms | 103 ms / 475 ms | 52.3 ms / 356 ms |
| redis | 4058 ms | 5.3 ms / 11.1 ms | 0.06 ms / 0.12 ms | 877 ms / 904 ms | 711 ms / 4155 ms | 167 ms / 412 ms | 31.9 ms / 210 ms |

A lookup returned 8,561 documents on average, in 9 pages. A bulk check is 1,000 checks other than the single ones, sent in one request with none in the cache; there were five of them.

The server's walk cache over the 20 lookups, and the slowest lookup taken apart: its first page walks and checks, and its later pages find the walk in the cache and only check.

| Datastore | Walk cache hits / misses / evictions | Slowest lookup | Pages | First page | Later pages | Its walk |
| :-- | --: | --: | --: | --: | --: | --: |
| memory | 160 / 20 / 0 | 432 ms | 25 | 39.1 ms | 393 ms | 19.6 ms |
| sqlite | 160 / 20 / 0 | 2021 ms | 25 | 382 ms | 1639 ms | 298 ms |
| postgres | 160 / 20 / 0 | 2171 ms | 25 | 215 ms | 1955 ms | 132 ms |
| mongo | 160 / 20 / 0 | 2083 ms | 25 | 475 ms | 1608 ms | 356 ms |
| redis | 160 / 20 / 0 | 4155 ms | 25 | 389 ms | 3766 ms | 210 ms |

**Compare**, the schema against one that no longer subtracts banned users, in memory with 10 workers: **4 min 33 s** for 6,002 subjects. Each side allows about 59.9 million accesses; 235 differ, in 9 groups. The Go runtime's peak memory was 2.7 GB.

A lookup is one walk and, page by page, a prefetch of the page's candidates' reads and their checks. The walk reads a level at a time, and the prefetch a hop at a time, each in one batched read. On the slowest user's later pages a page takes about 16 ms in memory, 68 ms on SQLite, 81 ms on PostgreSQL, 67 ms on MongoDB and 157 ms on Redis. Redis was the slowest: a hop there was one pipeline, but of one script call per filter. Since commit 3548833 one call reads up to 100 filters. Run back to back with the commit before it, Redis's lookups fell from 710 / 4199 ms to 393 / 2399 ms at the median and the slowest, a later page of the slowest lookup from 160 ms to 88 ms, and a bulk check of 1,000 from 881 ms to 531 ms.

A bulk check reads ahead for all its items the same way, so 1,000 cold checks cost about what a lookup's page does. MongoDB sends a hop of many clauses as one aggregation per index, told which to use; left to choose, its planner took seconds over a bulk check's thousands of `$or` branches.

### Before the batched walk and bulk checks

Measured 2026-12-16 at commit be321b8, on the same machine, before the walk read a level at a time (commit 47e9880) and bulk checks read ahead (commits 1de2e15 and 8c792b4).

| Datastore | Load | Check, cold p50 / p99 | Check, cached p50 / p99 | Lookup p50 / p99 | First page p50 / p99 | Walk p50 / p99 |
| :-- | --: | --: | --: | --: | --: | --: |
| memory | 694 ms | 0.22 ms / 0.46 ms | 0.07 ms / 0.12 ms | 75.6 ms / 501 ms | 19.8 ms / 62.8 ms | 5.5 ms / 38.9 ms |
| sqlite | 11.0 s | 1.5 ms / 3.2 ms | 0.07 ms / 0.15 ms | 383 ms / 2174 ms | 104 ms / 352 ms | 40.1 ms / 276 ms |
| postgres | 30.1 s | 3.3 ms / 6.6 ms | 0.08 ms / 0.20 ms | 596 ms / 2384 ms | 153 ms / 361 ms | 39.3 ms / 244 ms |
| mongo | 27.9 s | 12.7 ms / 25.6 ms | 0.07 ms / 0.12 ms | 463 ms / 2698 ms | 216 ms / 1024 ms | 160 ms / 979 ms |
| redis | 4897 ms | 5.3 ms / 10.7 ms | 0.07 ms / 0.11 ms | 860 ms / 5045 ms | 215 ms / 618 ms | 79.6 ms / 417 ms |

| Datastore | Walk cache hits / misses / evictions | Slowest lookup | Pages | First page | Later pages | Its walk |
| :-- | --: | --: | --: | --: | --: | --: |
| memory | 160 / 20 / 0 | 501 ms | 25 | 44.8 ms | 456 ms | 22.2 ms |
| sqlite | 160 / 20 / 0 | 2174 ms | 25 | 352 ms | 1823 ms | 276 ms |
| postgres | 160 / 20 / 0 | 2384 ms | 25 | 361 ms | 2024 ms | 244 ms |
| mongo | 160 / 20 / 0 | 2698 ms | 25 | 1024 ms | 1673 ms | 979 ms |
| redis | 160 / 20 / 0 | 5045 ms | 25 | 618 ms | 4427 ms | 417 ms |

The walk's median fell from 39 ms to 19 ms on PostgreSQL, from 160 ms to 52 ms on MongoDB and from 80 ms to 32 ms on Redis, and a first page's with it, from 153 ms to 112 ms, 216 ms to 103 ms and 215 ms to 167 ms. Bulk checks of 1,000, timed with the same benchmark on commit 58ff208, before they read ahead, took 1192 ms on SQLite, 3480 ms on PostgreSQL, 14.8 s on MongoDB and 6028 ms on Redis, against 1225 ms, 1551 ms, 1010 ms and 877 ms now. SQLite, with its round trips in process, gains nothing.

### Before page batching

Measured 2026-12-16 at commit 832a471, on the same machine, before a lookup read its candidates' relationships a hop at a time (commit be321b8). Each check read what it needed as it went.

| Datastore | Load | Check, cold p50 / p99 | Check, cached p50 / p99 | Lookup p50 / p99 | First page p50 / p99 | Walk p50 / p99 |
| :-- | --: | --: | --: | --: | --: | --: |
| memory | 647 ms | 0.20 ms / 0.50 ms | 0.07 ms / 0.21 ms | 69.1 ms / 441 ms | 18.7 ms / 60.7 ms | 5.0 ms / 32.5 ms |
| sqlite | 10.0 s | 1.3 ms / 2.7 ms | 0.07 ms / 0.14 ms | 584 ms / 3822 ms | 140 ms / 365 ms | 32.5 ms / 215 ms |
| postgres | 27.2 s | 3.0 ms / 6.3 ms | 0.08 ms / 0.17 ms | 1508 ms / 9637 ms | 308 ms / 617 ms | 34.0 ms / 228 ms |
| mongo | 24.7 s | 12.4 ms / 25.2 ms | 0.07 ms / 0.11 ms | 6324 ms / 43.5 s | 1339 ms / 2239 ms | 123 ms / 851 ms |
| redis | 3990 ms | 5.2 ms / 11.0 ms | 0.07 ms / 0.12 ms | 2710 ms / 17.9 s | 577 ms / 937 ms | 62.9 ms / 456 ms |

| Datastore | Walk cache hits / misses / evictions | Slowest lookup | Pages | First page | Later pages | Its walk |
| :-- | --: | --: | --: | --: | --: | --: |
| memory | 160 / 20 / 0 | 441 ms | 25 | 41.6 ms | 399 ms | 20.9 ms |
| sqlite | 160 / 20 / 0 | 3822 ms | 25 | 288 ms | 3534 ms | 123 ms |
| postgres | 160 / 20 / 0 | 9637 ms | 25 | 552 ms | 9086 ms | 131 ms |
| mongo | 160 / 20 / 0 | 43.5 s | 25 | 2239 ms | 41.3 s | 473 ms |
| redis | 160 / 20 / 0 | 17.9 s | 25 | 936 ms | 16.9 s | 216 ms |

The median lookup fell from 1508 ms to 596 ms on PostgreSQL, from 6324 ms to 463 ms on MongoDB and from 2710 ms to 860 ms on Redis, and the slowest from 9.6 s to 2.4 s, 43.5 s to 2.7 s and 17.9 s to 5.0 s. SQLite gained less, from 584 ms to 383 ms, since its round trips are in process. Checks and walks are unchanged by it.

### Before batched reads

Measured 2026-12-15 at commit db6876b, on the same machine, before a check read each relation's subject, wildcard and subject sets in one round trip (commit 832a471, in the table above this one). Counted in memory over 2,000 random checks of this dataset, that takes an allowed check from 76 round trips to 49, and a denied one from 117 to 72.

| Datastore | Load | Check, cold p50 / p99 | Check, cached p50 / p99 | Lookup p50 / p99 | First page p50 / p99 | Walk p50 / p99 |
| :-- | --: | --: | --: | --: | --: | --: |
| memory | 582 ms | 0.17 ms / 0.32 ms | 0.07 ms / 0.11 ms | 51.3 ms / 342 ms | 15.6 ms / 45.4 ms | 3.8 ms / 25.9 ms |
| sqlite | 9645 ms | 1.4 ms / 2.8 ms | 0.08 ms / 0.18 ms | 689 ms / 4359 ms | 159 ms / 381 ms | 31.4 ms / 215 ms |
| postgres | 27.1 s | 4.2 ms / 8.9 ms | 0.08 ms / 0.19 ms | 1778 ms / 13.0 s | 386 ms / 708 ms | 30.4 ms / 223 ms |
| mongo | 26.2 s | 18.6 ms / 38.0 ms | 0.07 ms / 0.13 ms | 9149 ms / 85.3 s | 1826 ms / 2880 ms | 138 ms / 881 ms |
| redis | 3995 ms | 7.6 ms / 15.5 ms | 0.07 ms / 0.13 ms | 3675 ms / 24.8 s | 800 ms / 1314 ms | 60.0 ms / 389 ms |

A cold check fell by about 30% where the store is over the network: from 4.2 ms to 3.0 ms on PostgreSQL, 18.6 ms to 12.4 ms on MongoDB and 7.6 ms to 5.2 ms on Redis. SQLite, in process, gained less, from 1.4 ms to 1.3 ms, and memory nothing. The slowest lookup, which is mostly checks, fell from 13.0 s to 9.6 s on PostgreSQL and from 24.8 s to 17.9 s on Redis; on MongoDB from 85.3 s to 43.5 s, more than the checks account for, since its p99 is noisy (below).

### Before the walk cache

Measured 2026-12-14 at commit 76d528e, on the same machine, before lookups kept their walk between pages (commit 588405f). Every page walked again. Checks and Compare are unchanged by it; the lookups:

| Datastore | Lookup p50 / p99 | First page p50 / p99 | Walk p50 / p99 |
| :-- | --: | --: | --: |
| memory | 85.1 ms / 1069 ms | 16.7 ms / 47.6 ms | 4.3 ms / 30.2 ms |
| sqlite | 855 ms / 9838 ms | 158 ms / 376 ms | 31.1 ms / 227 ms |
| postgres | 3550 ms / 15.7 s | 489 ms / 2909 ms | 41.6 ms / 253 ms |
| mongo | 9950 ms / 72.0 s | 2158 ms / 3554 ms | 135 ms / 1037 ms |
| redis | 4596 ms / 30.0 s | 780 ms / 1273 ms | 63.2 ms / 369 ms |

Both runs measure the same 20 users. Each of the slowest user's 25 pages used to walk; at db6876b, 24 of those walks were saved. By its walk above, that's about 3.2 s on PostgreSQL and 5.3 s on Redis, and its lookup fell by about that much: from 15.7 s to 13.0 s, and from 30.0 s to 24.8 s. In memory and on SQLite it fell by more than the walks account for, from 1069 ms to 342 ms and from 9.8 s to 4.4 s. On MongoDB it saved 24 walks of 452 ms, about 11 s, yet measured 72.0 s before and 85.3 s at db6876b: there, the checks vary between runs by more than the walks cost.

**Noise.** Each p99 here is the slowest of 20 lookups, a single user, so it moves from run to run. A run at commit 5ab8650, with the same engine under its old name, measured MongoDB's at 65.2 s, against 85.3 s at db6876b. Compare p50s between runs, and trust a p99 only for a large difference.

## Reading them

- A cached check costs the same on every datastore, about 0.1 ms, because the store isn't asked. A cold check costs what the store's round trips cost: from 0.2 ms in memory to 12 ms on MongoDB. A check reads each relation it visits in one round trip, about 49 for an allowed check and 72 for a denied one here, so on MongoDB each costs about 0.2 ms.
- Lookups grow with what a user can see, not with the number of documents. The slowest of the 20 users here sees between 24,000 and 25,000 documents, which is 25 pages. The first page walks; the server keeps the walk, by revision, and later pages only check (see the server docs). A page's checks read what they need from a prefetch, a round trip or a few per hop rather than dozens per check, so on these stores the slowest lookup now takes 5 to 10 times as long as in memory, where it took 9 to 99 times before page batching.
- Compare's time grows with the accesses it checks, about 120 million here, at roughly 14 µs of CPU each. Its answers are Check's own.
