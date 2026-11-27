// Package embed calls the local Text Embeddings Inference service (ADR 0007).
//
// The model, intfloat/multilingual-e5-small, expects "query: " before search
// queries and "passage: " before indexed text; the prefixes are part of how it
// was trained, and leaving them out measurably hurts retrieval.
//
// The service is VISION's own internal component, addressed by an operator-set
// URL, so it is reached with a plain HTTP client rather than the clearnet
// gate, which exists to keep crawling off private networks.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Dims is the vector size of multilingual-e5-small, matching the halfvec(384)
// column in moment_windows.
const Dims = 384

// BatchSize is how many texts go in one request.
const BatchSize = 32

// Client talks to a TEI server.
type Client struct {
	URL  string // for example http://127.0.0.1:58080
	HTTP *http.Client
}

// New returns a client for baseURL.
func New(baseURL string) *Client {
	return &Client{URL: strings.TrimSuffix(baseURL, "/"), HTTP: &http.Client{Timeout: 60 * time.Second}}
}

// Query embeds a search query.
func (c *Client) Query(ctx context.Context, q string) ([]float32, error) {
	v, err := c.embed(ctx, []string{"query: " + q})
	if err != nil {
		return nil, err
	}
	return v[0], nil
}

// Passages embeds indexed text, in batches.
func (c *Client) Passages(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for i := 0; i < len(texts); i += BatchSize {
		end := min(i+BatchSize, len(texts))
		in := make([]string, 0, end-i)
		for _, t := range texts[i:end] {
			in = append(in, "passage: "+t)
		}
		v, err := c.embed(ctx, in)
		if err != nil {
			return nil, err
		}
		out = append(out, v...)
	}
	return out, nil
}

func (c *Client) embed(ctx context.Context, inputs []string) ([][]float32, error) {
	body, _ := json.Marshal(map[string]any{"inputs": inputs, "truncate": true, "normalize": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/embed", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embed: status %d: %.200s", resp.StatusCode, raw)
	}
	var vecs [][]float32
	if err := json.Unmarshal(raw, &vecs); err != nil {
		return nil, fmt.Errorf("embed: decode: %w", err)
	}
	if len(vecs) != len(inputs) {
		return nil, fmt.Errorf("embed: %d vectors for %d inputs", len(vecs), len(inputs))
	}
	for _, v := range vecs {
		if len(v) != Dims {
			return nil, ErrDims
		}
	}
	return vecs, nil
}

// ErrDims means the server runs a model with the wrong vector size.
var ErrDims = errors.New("embed: unexpected vector size; the model must produce 384 dimensions")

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
