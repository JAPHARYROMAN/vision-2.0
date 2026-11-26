// Package tmdb is a small client for The Movie Database API v3: popular-title
// listings, title details with external ids, and watch providers.
//
// Watch-provider data is supplied to TMDB by JustWatch. TMDB's terms require
// attributing JustWatch wherever it is shown, and require the notice "This
// product uses the TMDB API but is not endorsed or certified by TMDB".
package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the TMDB v3 API root.
const DefaultBaseURL = "https://api.themoviedb.org/3"

// ImageBaseURL serves posters and provider logos.
const ImageBaseURL = "https://image.tmdb.org/t/p/"

// ErrNotFound is returned for unknown ids.
var ErrNotFound = errors.New("tmdb: not found")

// Kind is a TMDB media namespace.
type Kind string

const (
	Movie Kind = "movie"
	TV    Kind = "tv"
)

// Config configures a Client. Set exactly one of Token or APIKey.
type Config struct {
	BaseURL string       // defaults to DefaultBaseURL
	Token   string       // v4 "API Read Access Token", sent as a Bearer token
	APIKey  string       // v3 API key, sent as the api_key query parameter
	HTTP    *http.Client // should be a netgate client in production
	// RequestsPerSecond caps the request rate. TMDB allows roughly 40-50/s;
	// the default of 20 leaves headroom. Zero means the default.
	RequestsPerSecond int
	// MaxRetries applies to 429 and 5xx responses. Zero means 3.
	MaxRetries int
}

// Client calls the TMDB API.
type Client struct {
	base       *url.URL
	token      string
	apiKey     string
	http       *http.Client
	maxRetries int

	mu       sync.Mutex
	interval time.Duration
	next     time.Time
	sleep    func(context.Context, time.Duration) error
	now      func() time.Time
}

// New validates cfg and returns a Client.
func New(cfg Config) (*Client, error) {
	if (cfg.Token == "") == (cfg.APIKey == "") {
		return nil, errors.New("tmdb: set exactly one of Token or APIKey")
	}
	if cfg.HTTP == nil {
		return nil, errors.New("tmdb: an HTTP client is required")
	}
	raw := cfg.BaseURL
	if raw == "" {
		raw = DefaultBaseURL
	}
	base, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil {
		return nil, fmt.Errorf("tmdb: base url: %w", err)
	}
	rps := cfg.RequestsPerSecond
	if rps <= 0 {
		rps = 20
	}
	retries := cfg.MaxRetries
	if retries <= 0 {
		retries = 3
	}
	return &Client{
		base:       base,
		token:      cfg.Token,
		apiKey:     cfg.APIKey,
		http:       cfg.HTTP,
		maxRetries: retries,
		interval:   time.Second / time.Duration(rps),
		sleep:      sleepCtx,
		now:        time.Now,
	}, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// wait spaces requests evenly at the configured rate.
func (c *Client) wait(ctx context.Context) error {
	c.mu.Lock()
	now := c.now()
	slot := c.next
	if slot.Before(now) {
		slot = now
	}
	c.next = slot.Add(c.interval)
	c.mu.Unlock()
	return c.sleep(ctx, slot.Sub(now))
}

// get fetches path with query params and decodes JSON into out.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	u := *c.base
	u.Path += path
	if q == nil {
		q = url.Values{}
	}
	if c.apiKey != "" {
		q.Set("api_key", c.apiKey)
	}
	u.RawQuery = q.Encode()

	for attempt := 0; ; attempt++ {
		if err := c.wait(ctx); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("tmdb: %s: %w", path, err)
		}

		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if retryable && attempt < c.maxRetries {
			delay := retryAfter(resp.Header.Get("Retry-After"), attempt)
			resp.Body.Close()
			if err := c.sleep(ctx, delay); err != nil {
				return err
			}
			continue
		}

		err = decode(resp, out)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("tmdb: %s: %w", path, err)
		}
		return nil
	}
}

// retryAfter honours a Retry-After header in seconds, else backs off
// exponentially from 1 s, capped at 10 s.
func retryAfter(h string, attempt int) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && s >= 0 {
		if s > 10 {
			s = 10
		}
		return time.Duration(s) * time.Second
	}
	d := time.Second << attempt
	if d > 10*time.Second {
		d = 10 * time.Second
	}
	return d
}

const maxResponse = 4 << 20

func decode(resp *http.Response, out any) error {
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode == http.StatusUnauthorized:
		return errors.New("unauthorized: check TMDB_API_TOKEN / TMDB_API_KEY")
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	dec := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, maxResponse))
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// Summary is one entry in a listing such as /movie/popular.
type Summary struct {
	ID          int
	Kind        Kind
	Title       string
	ReleaseDate string // YYYY-MM-DD, may be empty
	Popularity  float64
}

type rawListItem struct {
	ID           int     `json:"id"`
	Title        string  `json:"title"`          // movies
	Name         string  `json:"name"`           // tv
	ReleaseDate  string  `json:"release_date"`   // movies
	FirstAirDate string  `json:"first_air_date"` // tv
	Popularity   float64 `json:"popularity"`
}

func (r rawListItem) summary(k Kind) Summary {
	s := Summary{ID: r.ID, Kind: k, Title: r.Title, ReleaseDate: r.ReleaseDate, Popularity: r.Popularity}
	if k == TV {
		s.Title, s.ReleaseDate = r.Name, r.FirstAirDate
	}
	return s
}

// Popular returns one page (1-based, max 500) of currently popular titles.
func (c *Client) Popular(ctx context.Context, k Kind, page int) ([]Summary, int, error) {
	var raw struct {
		Results    []rawListItem `json:"results"`
		TotalPages int           `json:"total_pages"`
	}
	q := url.Values{"page": {strconv.Itoa(page)}}
	if err := c.get(ctx, "/"+string(k)+"/popular", q, &raw); err != nil {
		return nil, 0, err
	}
	out := make([]Summary, 0, len(raw.Results))
	for _, r := range raw.Results {
		out = append(out, r.summary(k))
	}
	return out, raw.TotalPages, nil
}

// Details is the subset of a title's details VISION stores.
type Details struct {
	ID               int
	Kind             Kind
	Title            string
	OriginalTitle    string
	OriginalLanguage string
	Overview         string
	ReleaseDate      string
	RuntimeMinutes   int
	PosterPath       string
	Popularity       float64
	IMDbID           string
	WikidataID       string
	Providers        Providers
}

// Year returns the release year, or 0 if unknown.
func (d Details) Year() int {
	if len(d.ReleaseDate) < 4 {
		return 0
	}
	y, _ := strconv.Atoi(d.ReleaseDate[:4])
	return y
}

type rawDetails struct {
	ID               int     `json:"id"`
	Title            string  `json:"title"`
	Name             string  `json:"name"`
	OriginalTitle    string  `json:"original_title"`
	OriginalName     string  `json:"original_name"`
	OriginalLanguage string  `json:"original_language"`
	Overview         string  `json:"overview"`
	ReleaseDate      string  `json:"release_date"`
	FirstAirDate     string  `json:"first_air_date"`
	Runtime          int     `json:"runtime"`
	EpisodeRunTime   []int   `json:"episode_run_time"`
	PosterPath       string  `json:"poster_path"`
	Popularity       float64 `json:"popularity"`
	ExternalIDs      struct {
		IMDbID     string `json:"imdb_id"`
		WikidataID string `json:"wikidata_id"`
	} `json:"external_ids"`
	WatchProviders rawProviders `json:"watch/providers"`
}

// Details fetches a title with its external ids and watch providers in one call.
func (c *Client) Details(ctx context.Context, k Kind, id int) (Details, error) {
	var raw rawDetails
	q := url.Values{"append_to_response": {"external_ids,watch/providers"}}
	if err := c.get(ctx, "/"+string(k)+"/"+strconv.Itoa(id), q, &raw); err != nil {
		return Details{}, err
	}
	d := Details{
		ID:               raw.ID,
		Kind:             k,
		Title:            raw.Title,
		OriginalTitle:    raw.OriginalTitle,
		OriginalLanguage: raw.OriginalLanguage,
		Overview:         raw.Overview,
		ReleaseDate:      raw.ReleaseDate,
		RuntimeMinutes:   raw.Runtime,
		PosterPath:       raw.PosterPath,
		Popularity:       raw.Popularity,
		IMDbID:           raw.ExternalIDs.IMDbID,
		WikidataID:       raw.ExternalIDs.WikidataID,
		Providers:        raw.WatchProviders.convert(),
	}
	if k == TV {
		d.Title, d.OriginalTitle, d.ReleaseDate = raw.Name, raw.OriginalName, raw.FirstAirDate
		if len(raw.EpisodeRunTime) > 0 {
			d.RuntimeMinutes = raw.EpisodeRunTime[0]
		}
	}
	return d, nil
}

// WatchProviders fetches only the provider data for a title (all regions).
func (c *Client) WatchProviders(ctx context.Context, k Kind, id int) (Providers, error) {
	var raw rawProviders
	if err := c.get(ctx, "/"+string(k)+"/"+strconv.Itoa(id)+"/watch/providers", nil, &raw); err != nil {
		return nil, err
	}
	return raw.convert(), nil
}

// Offer is one provider offering a title in one region with one access type.
type Offer struct {
	ProviderID      int
	ProviderName    string
	LogoPath        string
	AccessType      string // SUBSCRIPTION, AD_SUPPORTED, FREE_OPEN, RENT or BUY
	DisplayPriority int
}

// RegionProviders is the availability of a title in one region.
type RegionProviders struct {
	Link   string // TMDB watch page for the region
	Offers []Offer
}

// Providers maps an ISO 3166-1 alpha-2 region code to its availability.
type Providers map[string]RegionProviders

type rawProvider struct {
	ProviderID      int    `json:"provider_id"`
	ProviderName    string `json:"provider_name"`
	LogoPath        string `json:"logo_path"`
	DisplayPriority int    `json:"display_priority"`
}

type rawProviders struct {
	Results map[string]struct {
		Link     string        `json:"link"`
		Flatrate []rawProvider `json:"flatrate"`
		Free     []rawProvider `json:"free"`
		Ads      []rawProvider `json:"ads"`
		Rent     []rawProvider `json:"rent"`
		Buy      []rawProvider `json:"buy"`
	} `json:"results"`
}

func (r rawProviders) convert() Providers {
	out := make(Providers, len(r.Results))
	for region, v := range r.Results {
		if len(region) != 2 {
			continue
		}
		rp := RegionProviders{Link: v.Link}
		add := func(list []rawProvider, access string) {
			for _, p := range list {
				rp.Offers = append(rp.Offers, Offer{
					ProviderID: p.ProviderID, ProviderName: p.ProviderName, LogoPath: p.LogoPath,
					AccessType: access, DisplayPriority: p.DisplayPriority,
				})
			}
		}
		add(v.Flatrate, "SUBSCRIPTION")
		add(v.Free, "FREE_OPEN")
		add(v.Ads, "AD_SUPPORTED")
		add(v.Rent, "RENT")
		add(v.Buy, "BUY")
		out[strings.ToUpper(region)] = rp
	}
	return out
}
