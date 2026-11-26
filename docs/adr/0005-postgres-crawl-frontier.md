# 0005. The crawl frontier lives in Postgres

- Status: accepted
- Date: 2026-11-26

## Context

Spec Section 8 puts crawl frontier queues in Redis. The frontier must survive restarts, record per-URL state (ETag, Last-Modified, content hash, adaptive re-crawl interval, failure count, API cursors), cap pages per domain, and let several workers claim URLs without crawling one twice. Redis can do the queueing, but the per-URL state would then live in two stores that must agree.

## Decision

The frontier is the `crawl_frontier` table. Workers claim due rows with a time-limited lease (`lease_until`), taking at most a few rows per domain per batch so one site cannot occupy every worker. A crashed worker's rows become due again when the lease expires. Re-crawl intervals halve when content changes and double when it does not, within per-kind bounds that keep everything fresh within a week.

Redis keeps the jobs it is good at: the resolver's L1 manifest cache.

## Consequences

- One source of truth for crawl state; backups and inspection are plain SQL.
- Claiming is two statements (pick candidates with a window function, then a guarded `UPDATE`), because Postgres cannot combine window functions with `FOR UPDATE`. A test runs concurrent claimers and checks that no URL is claimed twice.
- At millions of rows the claim query will need partitioning or a dedicated queue. That belongs to Phase 8 (scale-out), with measurements.

## Also decided in Phase 2

- **The Tier 2 Playwright render pool moves to Phase 3.** Phase 2's sources (video sitemaps, PeerTube and Internet Archive APIs, server-rendered pages) do not need a browser. Phase 3's embed verification is the first feature that does, and it will ship with the egress proxy ADR 0003 requires.
- **No HTML link following yet.** The frontier grows from sitemaps, APIs and submitted URLs (BUILD-PLAN A7). Following arbitrary links would widen the crawl faster than politeness and storage allow.
