# 0007. Moment search: captions, windows, local embeddings, hybrid ranking

- Status: accepted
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

## Consequences and next steps

- Most likely improvements, to be measured with the same test set before adopting: a larger multilingual model (`multilingual-e5-base`, 768 dimensions, or `bge-m3`, 1024), and shorter windows (about 15 seconds) to reduce dilution. Either needs a dimension migration and a full re-embedding; at the measured CPU rate (about 7 windows a second) that is hours of background work, not a blocker.
- A multilingual cross-encoder reranker over the top 50 candidates would likely help most, but costs seconds per query on CPU; worth measuring once there is a GPU or a smaller reranker.
- Query latency is 0.7 to 2.5 seconds, mostly three small queries per hit while hydrating results. Batching them is a straightforward follow-up.
- Machine-generated captions are labelled as such in results; uploader-set language labels are sometimes wrong (for example English speech labelled Yoruba) and are taken as given.
