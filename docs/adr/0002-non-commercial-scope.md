# 0002. VISION is non-commercial

- Status: accepted
- Date: 2026-11-26

## Context

Spec Section 11 and part of Pillar 10 describe a Pro subscription tier, affiliate referral routing and unit economics. The project owner is not building VISION for revenue.

## Decision

Monetization is out of scope. There is no paid tier, no affiliate routing and no feature gated behind payment.

## Consequences

- Every feature is available to every user.
- Data sources must be free for non-commercial use (for example TMDB Watch Providers, with JustWatch attribution).
- Features with recurring per-request compute cost, such as LLM briefings, are deferred or run on owned hardware with local models.
- Infrastructure is sized for a small budget: a single host with Docker Compose until measured load says otherwise.
