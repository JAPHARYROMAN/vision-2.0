# 0007. Moment search: captions, windows, local embeddings, hybrid ranking

- Status: accepted (revised 27 November 2026: model, window size and cut-off; see the revision section)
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

## Consequences and next steps

- A multilingual cross-encoder reranker over the top 50 candidates would likely help cross-language queries most, but costs seconds per query on CPU; worth measuring once there is a GPU or a smaller reranker.
- Machine-generated captions are labelled as such in results; uploader-set language labels are sometimes wrong (for example English speech labelled Yoruba) and are taken as given.
