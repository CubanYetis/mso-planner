package geo

import (
	"context"
	"sync"
	"time"
)

// pacer spaces out requests to one upstream service. Nominatim and the
// OSRM demo server both ask for at most one request a second from the whole
// application, not per user, so each client shares one pacer between all
// its callers.
type pacer struct {
	interval time.Duration

	mu   sync.Mutex
	last time.Time // when the last request was allowed to start
}

// wait blocks until at least interval has passed since the previous
// request, so concurrent callers queue rather than burst. It re-checks after
// sleeping, which keeps the spacing right when several callers wake at once.
func (p *pacer) wait(ctx context.Context) error {
	for {
		p.mu.Lock()
		now := time.Now()
		start := p.last.Add(p.interval)
		if start.Before(now) {
			start = now
		}
		p.mu.Unlock()

		if err := sleep(ctx, time.Until(start)); err != nil {
			return err
		}

		p.mu.Lock()
		now = time.Now()
		if p.last.Add(p.interval).After(now) {
			p.mu.Unlock()
			continue
		}
		p.last = now
		p.mu.Unlock()
		return nil
	}
}
