package robots

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultTTL is how long a fetched robots.txt is trusted. RFC 9309 2.4 says
// crawlers should not use a cached copy for more than 24 hours.
const DefaultTTL = 24 * time.Hour

// Entry is what a Store persists per host: the raw fetch result, so the policy
// can be re-derived if the parser improves. Status 0 means a network failure.
type Entry struct {
	Status    int
	Body      []byte
	FetchedAt time.Time
}

// Store persists robots.txt fetches. The production implementation writes to
// the domain_policies table; MemoryStore is used in tests and tools.
type Store interface {
	Load(ctx context.Context, host string) (Entry, bool, error)
	Save(ctx context.Context, host string, e Entry) error
}

// Checker answers "may VISIONBot fetch this URL?" with a cached robots.txt
// lookup per scheme+host+port.
type Checker struct {
	client *http.Client
	store  Store
	agent  string
	ttl    time.Duration
	now    func() time.Time

	mu       sync.Mutex
	inflight map[string]*call
}

type call struct {
	done chan struct{}
	e    Entry
	err  error
}

// NewChecker builds a Checker. client should be a netgate client, so the
// robots.txt fetch itself obeys the clearnet gate.
func NewChecker(client *http.Client, store Store) *Checker {
	return &Checker{
		client:   client,
		store:    store,
		agent:    ProductToken,
		ttl:      DefaultTTL,
		now:      time.Now,
		inflight: make(map[string]*call),
	}
}

// Policy returns the robots policy that applies to u's origin.
func (c *Checker) Policy(ctx context.Context, u *url.URL) (*Policy, error) {
	key := originKey(u)
	e, ok, err := c.store.Load(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("robots: load %s: %w", key, err)
	}
	if !ok || c.now().Sub(e.FetchedAt) >= c.ttl {
		e, err = c.fetchOnce(ctx, u, key)
		if err != nil {
			return nil, err
		}
	}
	return FromStatus(e.Status, e.Body, c.agent), nil
}

// Allowed is a convenience wrapper around Policy(...).Allowed(u).
func (c *Checker) Allowed(ctx context.Context, u *url.URL) (bool, error) {
	p, err := c.Policy(ctx, u)
	if err != nil {
		return false, err
	}
	return p.Allowed(u), nil
}

// fetchOnce collapses concurrent fetches for the same origin into one request.
func (c *Checker) fetchOnce(ctx context.Context, u *url.URL, key string) (Entry, error) {
	c.mu.Lock()
	if cl, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-cl.done:
			return cl.e, cl.err
		case <-ctx.Done():
			return Entry{}, ctx.Err()
		}
	}
	cl := &call{done: make(chan struct{})}
	c.inflight[key] = cl
	c.mu.Unlock()

	cl.e = c.fetch(ctx, u)
	cl.err = c.store.Save(ctx, key, cl.e)
	if cl.err != nil {
		cl.err = fmt.Errorf("robots: save %s: %w", key, cl.err)
	}

	c.mu.Lock()
	delete(c.inflight, key)
	c.mu.Unlock()
	close(cl.done)
	return cl.e, cl.err
}

// fetch never returns an error: every failure is recorded as an Entry whose
// Status drives the RFC 9309 2.3.1 policy (network failure = unreachable).
func (c *Checker) fetch(ctx context.Context, u *url.URL) Entry {
	now := c.now()
	robotsURL := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/robots.txt"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, robotsURL.String(), nil)
	if err != nil {
		return Entry{Status: 0, FetchedAt: now}
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return Entry{Status: 0, FetchedAt: now}
	}
	defer resp.Body.Close()

	e := Entry{Status: resp.StatusCode, FetchedAt: now}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// Read up to MaxBytes and silently drop the rest (RFC 9309 2.5).
		body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes))
		if err != nil && !errors.Is(err, io.EOF) {
			return Entry{Status: 0, FetchedAt: now}
		}
		e.Body = body
	}
	return e
}

// originKey identifies the robots.txt scope: scheme, host and port (RFC 9309 2.3).
func originKey(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return u.Scheme + "://" + host + ":" + port
}

// MemoryStore is an in-process Store.
type MemoryStore struct {
	mu sync.Mutex
	m  map[string]Entry
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore { return &MemoryStore{m: make(map[string]Entry)} }

func (s *MemoryStore) Load(_ context.Context, host string) (Entry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[host]
	return e, ok, nil
}

func (s *MemoryStore) Save(_ context.Context, host string, e Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[host] = e
	return nil
}
