DROP INDEX IF EXISTS moment_windows_embedding_idx;
ALTER TABLE moment_windows ALTER COLUMN embedding TYPE HALFVEC(384) USING NULL;
CREATE INDEX moment_windows_embedding_idx ON moment_windows USING hnsw (embedding halfvec_cosine_ops);
