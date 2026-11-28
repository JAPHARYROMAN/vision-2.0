-- Phase 8 (ADR 0011): cheaper inserts into the moment-window HNSW index.
--
-- Each embedded window costs a graph search of ef_construction candidates
-- before it is linked in; with the 4.9 GB index mostly outside shared
-- buffers that is about a thousand page reads per window. Halving it from
-- the default 64 to 32 (the minimum for m = 16) raised embedding throughput
-- by about half, and windows inserted either way were found by searching
-- for themselves equally often (99.3% in the top 10 at ef_search 40, 150
-- windows each). The setting applies to inserts from now on; no rebuild.
ALTER INDEX moment_windows_embedding_idx SET (ef_construction = 32);
