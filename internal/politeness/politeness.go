// Package politeness spaces requests to each domain (spec Section 6: per-domain
// token buckets, default 1 request/second unless Crawl-delay asks for slower).
// At most one request per domain is in flight at a time.
package politeness

import (
	"context"
	"sync"
	"time"
)

// Limiter tracks per-domain request slots.
type Limiter struct {
	mu      sync.Mutex
	domains map[string]*domain
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
}

type domain struct {
	busy chan struct{} // capacity 1: held while a request is in flight
	next time.Time     // earliest start of the next request
	last time.Time     // last use, for eviction
}

// New returns an empty Limiter.
func New() *Limiter {
	return &Limiter{
		domains: make(map[string]*domain),
		now:     time.Now,
		sleep: func(ctx context.Context, d time.Duration) error {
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
		},
	}
}

func (l *Limiter) get(name string) *domain {
	l.mu.Lock()
	defer l.mu.Unlock()
	d, ok := l.domains[name]
	if !ok {
		d = &domain{busy: make(chan struct{}, 1)}
		l.domains[name] = d
	}
	return d
}

// Acquire waits until a request to name may start, then reserves the domain
// until the returned release function is called. delay is the minimum gap
// between request starts.
func (l *Limiter) Acquire(ctx context.Context, name string, delay time.Duration) (release func(), err error) {
	d := l.get(name)
	select {
	case d.busy <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	l.mu.Lock()
	now := l.now()
	wait := d.next.Sub(now)
	start := now
	if wait > 0 {
		start = d.next
	}
	d.next = start.Add(delay)
	d.last = start
	l.mu.Unlock()

	if err := l.sleep(ctx, wait); err != nil {
		<-d.busy
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { <-d.busy }) }, nil
}

// Evict forgets idle domains not used for longer than idle, bounding memory
// during long crawls.
func (l *Limiter) Evict(idle time.Duration) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := l.now().Add(-idle)
	n := 0
	for name, d := range l.domains {
		if d.last.Before(cutoff) && len(d.busy) == 0 {
			delete(l.domains, name)
			n++
		}
	}
	return n
}
