# 0001. Go is the only backend language

- Status: accepted
- Date: 2026-11-26

## Context

The spec names a "Go/Rust" stack. Two backend languages double the tooling, CI, hiring surface and shared-library work for a small non-commercial team.

## Decision

All backend services (crawler, resolver, indexer, embedder driver) are written in Go. The only non-Go service is the Playwright render worker, which runs on Node because Playwright's first-class API is there.

## Consequences

- One module, one test runner, one set of shared packages (`internal/netgate`, `internal/robots`).
- Rust stays an option for a measured hot spot later, behind a clear interface.
