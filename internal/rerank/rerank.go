// Package rerank calls a Text Embeddings Inference server running a
// cross-encoder (BAAI/bge-reranker-v2-m3) through its /rerank endpoint
// (ADR 0007).
//
// A cross-encoder reads the query and a candidate together, so it judges
// relevance across languages far better than comparing two separately
// computed embeddings. It is too slow to run over the whole index; moment
// search uses it to reorder the fused candidate list.
//
// Like the embeddings service, it is VISION's own internal component at an
// operator-set URL, reached with a plain HTTP client.
package rerank

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// MaxTexts is the most texts sent in one request; the server's
// --max-client-batch-size must be at least this.
const MaxTexts = 128

// Client talks to a TEI reranker.
type Client struct {
	URL  string // for example http://127.0.0.1:58081
	HTTP *http.Client
}

// New returns a client for baseURL. Search waits on it, so the timeout is short.
func New(baseURL string) *Client {
	return &Client{URL: strings.TrimSuffix(baseURL, "/"), HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// Scores returns one relevance score per text, in the order given; higher is
// more relevant. Scores are the model's raw logits.
func (c *Client) Scores(ctx context.Context, query string, texts []string) ([]float64, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if len(texts) > MaxTexts {
		return nil, fmt.Errorf("rerank: %d texts, at most %d per request", len(texts), MaxTexts)
	}
	body, _ := json.Marshal(map[string]any{"query": query, "texts": texts, "truncate": true, "raw_scores": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/rerank", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("rerank: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rerank: status %d: %.200s", resp.StatusCode, raw)
	}
	var ranked []struct {
		Index int     `json:"index"`
		Score float64 `json:"score"`
	}
	if err := json.Unmarshal(raw, &ranked); err != nil {
		return nil, fmt.Errorf("rerank: decode: %w", err)
	}
	if len(ranked) != len(texts) {
		return nil, fmt.Errorf("rerank: %d scores for %d texts", len(ranked), len(texts))
	}
	scores := make([]float64, len(texts))
	seen := make([]bool, len(texts))
	for _, r := range ranked {
		if r.Index < 0 || r.Index >= len(texts) || seen[r.Index] {
			return nil, fmt.Errorf("rerank: bad index %d", r.Index)
		}
		seen[r.Index] = true
		scores[r.Index] = r.Score
	}
	return scores, nil
}

// Healthy reports whether the server answers its health check.
func (c *Client) Healthy(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
