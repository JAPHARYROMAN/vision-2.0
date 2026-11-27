# 0007. Moment search: captions, windows, local embeddings, hybrid ranking

- Status: accepted (revised 27 November 2026: model, window size and cut-off; cross-encoder reranking; see the revision sections)
- Date: 2026-11-27

## Context

Phase 4 makes the inside of videos searchable (spec Pillar 5). The index then held about 358,000 routes, mostly PeerTube (which publishes captions, often machine-generated, through its API) and the Internet Archive (where some items carry `.asr.srt` transcriptions). The corpus is multilingual: English, German, French, Italian, Chinese and more. There is no budget for paid APIs (ADR 0002).

## Decisions

1. **Caption sources.** PeerTube's captions API, the Internet Archive's metadata API, tracks found in page markup at crawl time, and caption files the embed checker's headless browser sees a player request (BUILD-PLAN A4). Files are WebVTT, SRT or TTML; HLS and DASH manifests are read only to find subtitle tracks, and a subtitle playlist containing any non-text segment is refused, so no audio or video is ever fetched (Law 3).

2. **Two granularities.** Every cue is stored (`media_moments`) for exact timestamps and lexical matching. Cues are grouped into 30-second windows with 15 seconds of overlap (`moment_windows`), which carry both a full-text index and the embedding, so hybrid ranking works on one unit.

3. **Local multilingual embeddings.** Hugging Face Text Embeddings Inference on CPU, serving `intfloat/multilingual-e5-small` (384 dimensions, about 100 languages, 512-token context). It runs as a Compose service with no per-request cost. The model's `query:` and `passage:` prefixes are applied by the client. The service is an internal component reached at an operator-set URL, not through the clearnet gate.

4. **Hybrid ranking.** A lexical list (Postgres full text, language-neutral `simple` configuration, so it works in every language) and a semantic list (HNSW nearest neighbours, cosine distance at most 0.19) are merged with reciprocal rank fusion (k = 60). Overlapping windows of one video collapse to one moment, at most two moments per video. The timestamp is the best text-matching cue in the window, else its first cue. Snippets are highlighted only for text matches.

## Measured results

`crawler moments-eval` runs the hand-built set in `docs/eval/moments.json`: 28 queries written against real caption lines, chosen from windows that had embeddings. A query passes when the target video is returned with a start within 30 seconds of the target line. When measured, 12,032 of about 30,600 windows had embeddings.

| Category | n | Text only, top 10 | Hybrid, top 1 | Hybrid, top 10 | Hybrid MRR |
|---|---|---|---|---|---|
| Exact phrase | 10 | 100% | 100% | 100% | 1.00 |
| Paraphrase (same language) | 10 | 0% | 60% | 70% | 0.62 |
| Cross-language (English query, French/German speech) | 8 | 0% | 12% | 25% | 0.15 |
| All | 28 | 36% | 61% | 68% | 0.62 |

The Phase 4 exit criterion, a spoken-phrase query finding the right moment, is met for verbatim phrases. Paraphrase and cross-language retrieval are partial.

**Diagnosis of the misses.** The HNSW index matches an exact scan; the limit is the model. Distances are compressed: for one cross-language query the correct French window sits at cosine distance 0.157 while unrelated English windows sit at 0.153 to 0.157, so ranking among them is close to noise. Three cross-language targets are also beyond the 0.19 cut-off: a formal register ("Madam MP"), an acronym that differs by language (BIS / BRI), and German administrative vocabulary.

## Revision, 27 November 2026: e5-base and 15-second windows

**Method.** A second, held-out set (`docs/eval/moments-heldout.json`, 18 paraphrase and cross-language queries on videos not in the first set) was written before any tuning. Models and window sizes were compared on a fixed corpus (every target video plus 80 fixed distractor videos: 116 videos, 39,665 cues), with exact cosine ranking and the production rule of at most two moments per video. Semantic retrieval only, so the numbers isolate the model; exact-phrase queries are left out because text search already finds all of them.

| Model | Window / overlap | Windows | Top 5 | Top 10 | MRR | Held-out top 10 |
|---|---|---|---|---|---|---|
| e5-small | 30 s / 15 s | 9,346 | | 53% | 0.40 | 39% |
| e5-small | 15 s / 7.5 s | 17,848 | | 69% | 0.46 | 56% |
| e5-small | 10 s / 5 s | 25,858 | | 69% | 0.49 | 56% |
| e5-base | 10 s / 5 s | 25,858 | 83% | 86% | 0.68 | 89% |
| **e5-base** | **15 s / 7.5 s** | 17,848 | 78% | **89%** | 0.67 | **89%** |

(36 queries: 18 from each set.) Shorter windows help the small model a lot; the larger model helps more again, and with it 10- and 15-second windows tie. With e5-base, every paraphrase query ranks its moment in the top 5. Cross-language queries reach 75–80% in the top 10.

**Decisions.**

1. Serve `intfloat/multilingual-e5-base` (768 dimensions; migration 000006 changes the column, existing vectors are discarded and re-embedded).
2. 15-second windows with 7.5 seconds of overlap: as good as 10 seconds, with 30% fewer vectors to embed and store. `crawler moments-rewindow` rebuilds windows from stored cues after a geometry change, without fetching captions again.
3. The semantic cut-off becomes 0.21. With e5-base, the right window sits at cosine distance 0.12–0.22 (90% at or below 0.19), and the nearest window to an unrelated query is about 0.19, so no cut-off separates them cleanly; 0.21 keeps nearly all true matches, and fusion still ranks text matches first.
4. Caption lines and windows with no letter or digit (for example "." emitted for silence by automatic captioning) are not indexed: they sat close to every query by meaning.
5. `bge-m3` was not tested: it is about twice the size of e5-base (about 4 GB of memory on CPU, 1024 dimensions), and the Docker VM is shared with other projects. e5-base already meets the target on the held-out set.

**Costs.** The embeddings service now needs about 2.5 GB (limit 3 GB) and embeds about 26 windows a second on CPU; re-embedding the 242,518 windows takes about 2.5 hours in the background. Postgres needs `shm_size: 1g`, because parallel HNSW builds overflow Docker's default 64 MB `/dev/shm`. Result hydration is now three batched queries per search instead of three per hit: median latency fell from 109 ms to 87 ms, p90 from 417 ms to 183 ms, with identical results on all 46 test queries.

**GPU, 27 November 2026.** Caption fetching produces new windows at about 145 a second, faster than CPU embedding (26 a second) can keep up with. The embeddings service now runs the CUDA build of Text Embeddings Inference on the development machine's RTX 4060 (`deploy/docker-compose.yml`; `deploy/docker-compose.cpu.yml` restores the CPU build where there is no NVIDIA GPU). Its vectors match the CPU build's (cosine similarity 0.99999 or higher on a reference set), so existing vectors stay valid. With the GPU, the database's HNSW inserts became the bottleneck, so the worker now runs four embedding loops, each claiming its own batch with `FOR UPDATE SKIP LOCKED`. Measured: about 307 windows a second, with the GPU at about 17% and Postgres at about 370% CPU; the embeddings container dropped from about 1,800% CPU to under 1%.

**Live result, 27 November 2026.** `crawler moments-eval` on the live index once every eval video's windows were embedded (278,016 of 1,529,353 windows embedded at the time):

| Set | Category | n | Text only, top 10 | Hybrid top 1 | Hybrid top 10 | Hybrid MRR |
|---|---|---|---|---|---|---|
| Main | Exact phrase | 10 | 100% | 90% | 100% | 0.95 |
| Main | Paraphrase | 10 | 0% | 50% | 80% | 0.55 |
| Main | Cross-language | 8 | 0% | 12% | 12% | 0.12 |
| Main | All | 28 | 36% | 54% | 68% | 0.57 |
| Held-out | Paraphrase | 8 | 0% | 38% | 100% | 0.59 |
| Held-out | Cross-language | 10 | 0% | 10% | 10% | 0.10 |
| Held-out | All | 18 | 0% | 22% | 50% | 0.32 |

Paraphrase improved on Phase 4 (70% to 80% in the top 10; 100% on the held-out set), but cross-language fell (25% to 12%), so the experiment's gain did not carry over. Exact search over the live vectors explains why: most cross-language targets have 23 to 664 other videos with a closer window, while paraphrase targets mostly have 0 to 10. The model's same-language bias barely shows on a 116-video corpus and dominates on a large one. The HNSW index, the cut-off and the fusion are not the cause. The fix to try next is a multilingual cross-encoder reranker over the fused candidates, now affordable on the GPU, plus a larger candidate pool for queries whose best semantic matches are all in the query's own language.

## Revision, 27 November 2026: cross-encoder reranking

**Change.** An optional rerank stage (`VISION_RERANK_URL`). A multilingual cross-encoder, `BAAI/bge-reranker-v2-m3`, runs in Text Embeddings Inference (`/rerank`) as a second GPU container, `reranker`, next to `embeddings`. With it, both candidate lists widen from 60 to 150 windows, the best 100 fused candidates are scored by reading (query, window text) together, and the per-video deduplication and limit then apply to the reranked order. Candidates beyond the first 100 keep their fused order after them. A hit's score becomes the cross-encoder's relevance (a logistic of its logit). If the reranker fails, search returns the fused order. Without `VISION_RERANK_URL` nothing changes.

**Cost.** The reranker takes about 1.26 GB of GPU memory in fp16, so both models use about 2 GB of the RTX 4060's 8 GB. The container uses about 1.0–1.4 GB of host memory (limit 3 GB). Scoring 100 windows takes about 310 ms on the GPU while the embedding worker also runs. On CPU it would cost seconds per search, so `docker-compose.cpu.yml` does not start it. Search latency on all 46 eval queries, measured interleaved while the crawler and embedding worker loaded Postgres: median 384 ms → 842 ms, p90 1.17 s → 1.38 s. A first version also raised `hnsw.ef_search` from 200 to 450 for the wider pool. That doubled the overhead (median 1.45 s) and did not improve the main set, so `ef_search` stays at 200.

**Results.** `crawler moments-eval` on the live index (about 1.5 million windows, the embedding backlog still draining), hybrid without and with reranking, run back to back. The pool size and `ef_search` were chosen on the main set only. The held-out set was scored once before the change and once with the final configuration.

| Set | Category | n | Hybrid top 1 | Hybrid top 10 | Hybrid MRR | Reranked top 1 | Reranked top 10 | Reranked MRR |
|---|---|---|---|---|---|---|---|---|
| Main | Exact phrase | 10 | 60% | 100% | 0.80 | 100% | 100% | 1.00 |
| Main | Paraphrase | 10 | 40% | 40% | 0.40 | 50% | 80% | 0.61 |
| Main | Cross-language | 8 | 12% | 12% | 0.12 | 12% | 12% | 0.12 |
| Main | All | 28 | 39% | 54% | 0.46 | 57% | 68% | 0.61 |
| Held-out | Paraphrase | 8 | 25% | 88% | 0.38 | 62% | 100% | 0.73 |
| Held-out | Cross-language | 10 | 0% | 0% | 0.00 | 0% | 0% | 0.00 |
| Held-out | All | 18 | 11% | 39% | 0.17 | 28% | 44% | 0.33 |

The hybrid baseline is lower than in the earlier live table (main-set paraphrase 80% to 40% in the top 10) because many more windows are now embedded, so each target has more competition. With a 100-per-list pool, main-set paraphrase reached 70% in the top 10, against 80% with 150.

**Cross-language is unchanged, and the reason is retrieval.** A diagnostic on the main set (not the held-out set) located each missed cross-language target in the semantic ranking, with an exact-enough HNSW scan (`ef_search` 1000, iterative scan, top 1,000 windows). Five of the seven missed targets are not in the top 1,000, even when the scan is limited to the target's own language. The other two rank 126th and 811th. The cross-encoder scores several of them highly when shown them directly (logits 4.5, 5.0, 1.6 and 1.7, where the target windows of found paraphrases score 0.8 to 3.7). So reranking would help if the targets reached it, but e5-base's same-language bias keeps them out of any affordable candidate pool. Reranking 1,000 windows would cost about 3 seconds per search.

**Decision.** Keep reranking, optional and on by default where the GPU service runs: it makes exact phrases rank first again and roughly doubles MRR for paraphrases on both sets, for about half a second per search. Cross-language recall needs better first-stage retrieval, not a better reranker. Candidates: a first-stage model with stronger cross-lingual alignment (for example `bge-m3` dense vectors, which the GPU now makes affordable to embed, at 1024 dimensions and a full re-embed), or per-language query debiasing (subtracting the query language's mean vector).

## Consequences and next steps

- Cross-language retrieval is the open problem (see the reranking revision): the reranker cannot rescue targets that the first stage ranks beyond the top 1,000.
- Machine-generated captions are labelled as such in results; uploader-set language labels are sometimes wrong (for example English speech labelled Yoruba) and are taken as given.
