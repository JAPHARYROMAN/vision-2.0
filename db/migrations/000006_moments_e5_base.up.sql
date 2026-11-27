-- Moment search moves from multilingual-e5-small (384 dimensions) to
-- multilingual-e5-base (768), measured in ADR 0007. Vectors from different
-- models are not comparable, so existing embeddings are discarded; the
-- moments worker re-embeds every window in the background.
DROP INDEX IF EXISTS moment_windows_embedding_idx;
ALTER TABLE moment_windows ALTER COLUMN embedding TYPE HALFVEC(768) USING NULL;
CREATE INDEX moment_windows_embedding_idx ON moment_windows USING hnsw (embedding halfvec_cosine_ops);
