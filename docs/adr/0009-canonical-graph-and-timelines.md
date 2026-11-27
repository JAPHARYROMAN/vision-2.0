# 0009. Canonical graph expansion, route switcher and topic timelines

- Status: accepted
- Date: 2026-11-27

## Context

Phase 6 grows the Canonical Media Graph beyond verified identifiers (spec Pillar 6), adds a route switcher across mirrors, editions and dubs, and turns active topics into event timelines that separate primary sources from commentary (Pillar 7). BUILD-PLAN A9 warned that clustering by title, year and runtime ±3% over-merges.

The live index confirmed it. Of 424,838 web videos, 38,773 share a normalised title with another video, in 16,507 groups. Most of those groups are different works: generic titles ("maybe maybe maybe", 437 videos; "Oops"; "Erinnerung"), or series episodes such as the 105 episodes of *The Adventures of Ozzie and Harriet*, whose runtimes sit within 3% of each other.

## Decisions

### Candidates, not merges

1. **Only verified identifiers merge automatically** (as since Phase 2). Everything else becomes a candidate edge in `work_candidates` with a score and an explanation, and waits for a reviewer.
2. **Blocking by title key.** Works are grouped by `vision_title_key(title)`: lower case, bracketed asides, quality and upload noise ("HD", "1080p", "full movie") and trailer words removed. Groups larger than 30 are generic titles and are skipped. Only pairs inside a group are scored.
3. **Scoring from explicit evidence**, each item shown to the reviewer with its weight:

   | Signal | Weight |
   |---|---|
   | Same title key | +1 |
   | Durations within 2 s or 0.5% | +2 |
   | Durations within 3% | +0.4 |
   | Durations differ by more than 3% (unless trailer or commentary) | −3 |
   | Identical description of 80+ characters | +2.5 |
   | Descriptions share under 20% of words | −1 |
   | Caption 3-word shingles shared ≥ 40% / ≥ 15% / < 3% | +3 / +1 / −3 |
   | Different sites / same site | +0.5 / −0.5 |
   | Same or different creator | ±0.5 |
   | Generic title shared by n works | −0.6·log₂ n |
   | Runtime within 5% of a catalogue film | +1 |

   The sum plus a bias of −2.5 goes through a logistic function. Pairs at or above 0.5 are kept; pending pairs at or above 0.8 are shown publicly as "possibly the same work", clearly labelled as unconfirmed. Trailer, commentary and language differences set the proposed relation (trailer or clip, commentary or review, edition or dub) instead of counting against the pair.
4. **Measured on the live index:** 51,913 pairs scored in 1.5 minutes, 12,059 kept. In a random sample, kept pairs were re-uploads or cross-site copies (same title, exactly the same length, usually identical descriptions). Same-titled episodes, generic titles and different lengths fell below the threshold, and unit tests pin down the A9 cases. A `graph` Compose service rescores once a day. Reviewed pairs keep their decision, and pending pairs that no longer qualify are dropped.

### Reviewed merges

5. **Reviewers** are listed by OIDC subject in `VISION_ADMIN_SUBJECTS`. The review page shows both sides with the evidence; a reviewer picks the relation and merges, or keeps the pair apart. A whole page can be merged at once, after a confirmation.
6. **A merge** keeps the catalogue film (if any), else the full work for trailers and commentary, else the work with more live routes. It moves the absorbed work's routes with the chosen relation and `linked_by = 'REVIEW'` (an edition also records its audio language). It re-points notes, queue items and older aliases, and leaves a `work_aliases` row with everything needed to undo it. Old links resolve to the survivor, and the resolver cache for both works is invalidated.
7. **Ingest respects merges.** A re-crawl of a merged page keeps its work and relation and no longer rewrites the work's title and metadata, the same rule that already protected verified-ID links.
8. **Undo** restores the work under its old id, its routes and relations, items, notes and aliases, and records the pair as rejected so it is not proposed again.

### Route switcher

9. Open-web routes now carry their id, audio and subtitle languages. Title pages label routes ("Mirror", "Edition · French audio", "Trailer or clip"). In the Viewing Shell, "Switch source" lists the work's other playable routes and continues from the current time where the player can seek.

### Topic timelines

10. **Gathering:** videos from the last 30 days (up to 365) whose title contains every query word, or whose captions match the query, with the user's rules applied first. Up to 300 videos, newest first.
11. **Clustering:** title plus description is embedded on the GPU at request time and cached per work. Items join, in date order, the most similar event within 10 days when cosine similarity is at least 0.90. Joining an event that already has items from the same site needs 0.94, because one channel's many videos share a title style the model reads as similarity. Without an embedder, title-word overlap is used. Thresholds were set by inspecting live topics: 0.88 merged unrelated videos of one channel, and 0.92 fragmented and regrouped greedily.
12. **Roles:** corrections ("correction", "fact check", "rectificatif") and commentary (review, reaction, analysis, interview, *Kommentar*, *débat*, *chronique*, *tribune*, titles that open with a quotation, routes merged as commentary) are recognised by visible rules, with the reason shown. Everything else is listed as a primary source. The page says this is a guide, not a verdict.
13. **Catch-up:** a saved topic's timeline marks videos first indexed since the last visit, puts events with new videos first, and then moves the checkpoint.

## Not done

- **Local-model summaries (optional in the plan).** The GPU could now run a small local language model, but summaries of other people's videos would need careful evaluation for accuracy before being shown. Deferred.
- Creator data is still filling in through re-crawls, so the creator signal rarely applies yet.

## Consequences

- 12,059 pending candidates need review. The strongest are near-certain (identical title, length and description, shared captions), and page-at-a-time merging makes the queue workable. Lowering the burden further, for example by auto-merging only when captions also match, would be a policy change against A9 and needs an explicit decision.
- Timelines on news topics are dominated by talk shows and opinion videos that the title rules cannot tell from primary reporting. The labels are honest about this, but the primary/commentary split is weak outside English titles.
- Timelines take 1–3 s, more while the database is busy with the embedding backlog.
