# 0011. Scale-out by measured need: first round

- Status: accepted
- Date: 2026-11-28

## Context

BUILD-PLAN Phase 8 lists partitioning `media_moments`, read replicas, more crawler nodes, per-language text search and a wider frontier from Common Crawl, each "by measured need". This record covers the first round of measurements on the development machine and what they led to.

The machine has 7.75 GB of memory for Docker, one NVMe disk and an RTX 4060 for embeddings. Its database is 20 GB:

| Table | Rows | Size | Note |
|---|---|---|---|
| `moment_windows` | 4.3M | 14 GB | including a 4.9 GB HNSW index |
| `media_moments` | 9.6M | 5.6 GB | |
| `canonical_works` / `availability_routes` | 425k each | 0.6 GB together | |

Captions are mostly English (2.0M windows), German (1.1M) and French (0.57M).

## Measurements

- **Live moment search** took 1–6 s per query, and one query ("the president said") hit the 10 s limit. No single stage explained it on its own:

  | Stage | Time |
  |---|---|
  | Text match | 0.05–0.7 s |
  | Query embedding | 0.26–0.67 s |
  | Vector search | 30–400 ms |
  | Reranking | 0.16–1.1 s |

  Every stage was slowed by one disk shared with the embedding backlog. Embedding updates spent their time in `IO:DataFileRead` on the HNSW index.
- **Postgres ran nearly stock:** 128 MB of shared buffers, 1 GB of WAL between checkpoints (a checkpoint about every minute under load) and JIT on.
- **Embedding falls behind.** About 140 new windows a second arrive from caption fetching, and at most about 93 a second are embedded. The backlog grew from 1.77M to 2.19M during the session.
- **The crawl frontier is nearly empty:** 99 URLs.

## Decisions

### Kept: checkpoint, I/O and JIT settings

`max_wal_size` goes to 4 GB with a 15 min checkpoint timeout, plus `wal_compression=lz4`, `random_page_cost=1.1`, `effective_io_concurrency=200`, `maintenance_work_mem=512MB`, `work_mem=16MB` and `jit=off`. These are set in `deploy/docker-compose.yml`.

- Warm moment searches now take 1.0–1.8 s, and none time out.
- Title search is faster, for example "climate change" went from 1.4 s to 0.17–0.29 s.

### Rejected: larger shared buffers

With 1.5 GB of shared buffers, embedding dropped from 93 to 45 windows a second, and warm searches were no faster. On this machine the kernel's page cache holds the HNSW index better than Postgres's buffers do, and every gigabyte of buffers is taken from it. Shared buffers stay at 128 MB, overridable with `VISION_PG_SHARED_BUFFERS` on bigger hosts.

### Rejected: binary-quantized HNSW with re-scoring

An index on `binary_quantize(embedding)::bit(768)` (Hamming distance, m=16) took 52 minutes to build and was 988 MB instead of 4.9 GB. Search took 400–1,000 Hamming candidates and re-scored them with the exact halfvec. Compared with the existing index on the same data:

| | Existing index | Binary index |
|---|---|---|
| Main set, hybrid: exact phrase first | 80% | 50% |
| Main set, hybrid: paraphrase in top 10 | 40% | 30% |
| Main set, reranked: paraphrase in top 10 | 60% | 40% |
| Held-out set, reranked: paraphrase in top 10 | 100% | 50% |
| Median time, hybrid | 0.9–1.4 s | 1.3–1.8 s |

It was worse on both quality and speed. One bit per dimension loses too much of multilingual-e5-base's compressed distances (ADR 0007). Re-scoring 1,000 full vectors costs 1,000 random reads, which outweighs the smaller index.

### Rejected: per-language stemming of moment windows

This used an expression GIN index on `to_tsvector(vision_ts_config(lang), text)`: 10 minutes to build, 323 MB. Each window was stemmed in its own language. The query was stemmed once per language and matched only against windows of that language, with the literal match kept as one more arm.

The planner used it, and for "volcanic eruptions" stemming found 44 English windows where the literal match found 30. But on the test sets:

| | Literal | Stemmed |
|---|---|---|
| Text only: exact phrase first | 100% | 90% |
| Text only: median / 90th percentile | 54 / 244 ms | 208 / 982 ms |
| Hybrid: paraphrase in top 10 | 40% | 30% |
| Reranked: paraphrase in top 10 | 60% | 50% |

The looser matches crowd the text list in rank fusion and push good meaning matches down. Ranking them also means stemming each matched window on the fly. The test sets contain no "different word form" queries, which is where stemming helps, so a fair retrial needs that category first. The migration, code and index were removed.

### Kept: caption fetching is throttled to the embedding rate

The `moments` worker stops fetching captions while at least 50,000 windows wait for an embedding, and resumes at 20,000 (`-backlog-high`, `-backlog-low`; 0 disables).

- **Pause and resume.** The gap between the two thresholds stops it switching back and forth. While paused it re-checks once a minute.
- **The check is cheap.** It counts at most 50,001 entries of the partial "unembedded" index, so its cost does not grow with the backlog.
- **What changes.** Once a window is fetched, it gets meaning search within minutes rather than after a backlog that kept growing. Caption fetching runs at the speed embedding can absorb.
- **Measured right after deployment:** the backlog stood at 2.29M windows and fell at 97 a second with fetching paused, about 6.5 hours until fetching resumes.

### Kept: cheaper vector-index inserts and dead-connection detection

**Where the time goes.** A per-relation I/O profile of the embedding updates showed about 1,136 HNSW index page reads and 1,770 buffer hits for each window. The table and all its other indexes together cost about 12 reads per window. Inserting into HNSW means searching the graph for `ef_construction` candidates, and with the 4.9 GB index mostly outside shared buffers, that search dominates.

**Changes and their measured effect:**

- **Embedding workers: 4 → 8** (`-embed-workers`, `VISION_EMBED_WORKERS`).

  | Workers | Windows/s | Postgres CPU |
  |---|---|---|
  | 4 | 57 | 170% |
  | 8 | 70 | 230% |
  | 16 | 75 | 640% |

  Sixteen workers gain little and would starve searches of CPU.
- **`ef_construction`: 64 → 32** (migration 000010; 32 is the minimum for m = 16). Throughput rose from 58 to 87 windows a second in a paired run. It applies to inserts from now on, without a rebuild.

  To check the cost, 150 windows were inserted under each setting and each was searched for using its own vector (ef_search 40):

  | Inserted at | Finds itself in top 10 | Itself or an identical vector |
  |---|---|---|
  | 64 | 99.3% | 100% |
  | 32 | 99.3% | 99.3% |

  The difference is one window in 150.
- **Dead client connections are now detected.** Recreating the `moments` container (during the worker tests) left 20 backends waiting in `ClientRead` mid-batch, apparently because Docker removed the container's network before a FIN reached Postgres. With no keepalives, they would have waited indefinitely.

  Those backends:
  - held `FOR UPDATE` locks on about 5,000 queued windows, which every worker skipped;
  - held back the vacuum horizon while 485,000 dead row versions accumulated.

  Postgres now sends TCP keepalives (idle 60 s, interval 10 s, 3 probes) and checks for vanished clients every 10 s while a query runs (`client_connection_check_interval`). After a forced container recreate, no stale backends remained.

**Combined:** about 78 windows a second straight after a Postgres restart and the end of the stale sessions, against 57–60 before, with the cache still cold and vacuum clearing the dead rows. The backlog stood at 1.46M, about 5 hours until caption fetching resumes.

### Not needed yet: partitioning and read replicas

At 4.3M windows and 9.6M cues, per-video lookups are B-tree index scans and nothing measured points at table size. Partitioning would add one HNSW graph per partition for every query to search. A replica on the same disk would not remove the contention measured above.

**Revisit when:**
- windows pass about 50M, or vacuum and index builds become operationally painful, or
- search is served from separate hardware.

## Consequences

- **Embedding throughput is still the ceiling, now higher.** HNSW inserts remain bound by graph reads and CPU. Throttling keeps the backlog bounded. Beyond the changes above, the remaining options are more memory for Docker (so the 4.9 GB index stays cached) or bulk embedding with periodic index rebuilds.
- **The frontier needs widening for the crawler to do anything.** Web Data Commons publishes no VideoObject subset. Its 2024 Movie subset (1.85M pages on 8,969 hosts, 1.8 GB) and TVEpisode subset (221k pages on 1,065 hosts, 250 MB) list hosts with Movie and TV markup. Many of those are catalogue sites or unauthorized streaming sites, so which hosts to crawl is a product decision, not a measurement.
- **The evaluation harness now drives these decisions.** Both rejected changes looked right in theory and lost on the test sets.
