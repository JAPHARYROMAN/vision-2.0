# 0003. The clearnet gate pins the resolved IP

- Status: accepted
- Date: 2026-11-26

## Context

Spec Section 5.3 resolves hostnames and blocks private ranges before connecting. If the HTTP client then resolves the name again to connect, a hostile DNS server can answer with a public address for the check and a private one for the connection (DNS rebinding). The spec's range list also missed several special-purpose ranges.

## Decision

`internal/netgate` is the dialer for every outbound HTTP client. It resolves once, rejects the name if *any* answer is in a blocked range, and connects directly to a checked address, keeping the original Host header and TLS server name. Environment proxies are disabled, because a proxy would make the gate validate the proxy rather than the destination. The blocked list covers all IANA special-purpose IPv4 ranges relevant to SSRF, IPv4-mapped IPv6, and IPv6 transition prefixes that can embed an IPv4 address (NAT64, 6to4, Teredo).

## Consequences

- No code path may build its own `http.Client` for external fetches; use `netgate.NewHTTPClient`.
- The Playwright render worker cannot use this dialer, so it must route all traffic through an egress proxy that applies the same rules (Phase 2).
