// Package geo wraps the two external services we depend on: Nominatim for
// geocoding and OSRM for routing.
//
// The Nominatim client enforces its usage policy (one request per second, a
// real User-Agent), backs off when told to, and caches results in Postgres so
// repeat lookups never leave the machine.
package geo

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

	"github.com/BigRedS/mso-planner/internal/db"
)

const (
	maxAttempts = 3

	// Longest we will sleep on a 429. The web UI calls this while a user waits,
	// so a very long Retry-After is better reported as an error than obeyed.
	maxRetryWait = 10 * time.Second
)

// ErrNoResults means Nominatim understood the request but found nothing.
var ErrNoResults = errors.New("no geocoding results")

// Geocoder looks up coordinates for free-text queries. It is safe for
// concurrent use; all callers share one rate limiter.
type Geocoder struct {
	baseURL     string
	userAgent   string
	minInterval time.Duration
	http        *http.Client
	// cache holds results in Postgres. When it's nil (the web UI in
	// read-only mode, with no write access to the database), Search keeps
	// its results in memory instead; Geocode doesn't cache at all.
	cache *db.Pool

	mu   sync.Mutex
	last time.Time // when the last upstream request was allowed to start

	memMu sync.Mutex // separate from mu, so cache lookups never wait on the rate limiter
	mem   map[string]memPlaces
}

// memPlaces is one in-memory cached place search.
type memPlaces struct {
	places    []Place
	fetchedAt time.Time
}

// maxMemPlaces caps the in-memory place cache, so a public search box can't
// grow it without bound. Plenty for a few people trying the planner out.
const maxMemPlaces = 2000

// memGet returns a fresh in-memory place search for key.
func (g *Geocoder) memGet(key string) ([]Place, bool) {
	g.memMu.Lock()
	defer g.memMu.Unlock()
	e, ok := g.mem[key]
	if !ok || !fresh(len(e.places), e.fetchedAt, time.Now()) {
		return nil, false
	}
	return e.places, true
}

// memPut stores a place search in memory. When the cache is full it drops
// one entry to make room: map iteration order is effectively random, so
// that's a random eviction, which is crude but needs no bookkeeping.
func (g *Geocoder) memPut(key string, places []Place) {
	g.memMu.Lock()
	defer g.memMu.Unlock()
	if g.mem == nil {
		g.mem = map[string]memPlaces{}
	}
	if _, exists := g.mem[key]; !exists && len(g.mem) >= maxMemPlaces {
		for k := range g.mem {
			delete(g.mem, k)
			break
		}
	}
	g.mem[key] = memPlaces{places: places, fetchedAt: time.Now()}
}

// NewGeocoder builds a Geocoder. cache may be nil to disable caching.
func NewGeocoder(cfg Config, cache *db.Pool) *Geocoder {
	return &Geocoder{
		baseURL:     cfg.NominatimURL,
		userAgent:   cfg.UserAgent(),
		minInterval: cfg.MinInterval,
		http:        &http.Client{Timeout: 12 * time.Second},
		cache:       cache,
	}
}

// nominatimResult is the part of a Nominatim jsonv2 result we use.
type nominatimResult struct {
	Lat         string            `json:"lat"`
	Lon         string            `json:"lon"`
	Name        string            `json:"name"`
	DisplayName string            `json:"display_name"`
	Address     map[string]string `json:"address"`
}

// Place is one candidate for a place search: a short label a person can
// recognise, and where it is.
type Place struct {
	Label string  `json:"label"`
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
}

// maxPlaces is how many candidates Search returns. Nominatim is asked for
// more, as it often returns the same place several times (a park and the
// roads through it, a city and its boundary).
// How long cached place searches are trusted. A search that found nothing
// is retried after a day, in case the place has since been mapped (or the
// geocoder replaced); one that found places is kept for a month.
const (
	placeSearchHitTTL  = 30 * 24 * time.Hour
	placeSearchMissTTL = 24 * time.Hour
)

const (
	maxPlaces        = 5
	placesToAskFor   = 10
	geocodeAskForOne = 1
)

// Geocode returns the latitude and longitude for query, from the cache if
// possible. Cache failures are not fatal: they only cost an upstream request.
func (g *Geocoder) Geocode(ctx context.Context, query string) (lat, lon float64, err error) {
	key := cacheKey(query)
	if key == "" {
		return 0, 0, ErrNoResults
	}

	if g.cache != nil {
		if lat, lon, ok, err := g.cache.GetGeocode(ctx, key); err == nil && ok {
			return lat, lon, nil
		}
	}

	results, err := g.fetch(ctx, query, geocodeAskForOne)
	if err != nil {
		return 0, 0, err
	}
	lat, lon, err = coords(results[0])
	if err != nil {
		return 0, 0, err
	}

	if g.cache != nil {
		// Best effort: the lookup succeeded, so don't fail the caller over the cache.
		_ = g.cache.PutGeocode(ctx, key, lat, lon)
	}
	return lat, lon, nil
}

// cacheKey normalises a query so "le3  3gb" and "LE3 3GB" share an entry.
func cacheKey(query string) string {
	return strings.ToLower(strings.Join(strings.Fields(query), " "))
}

// Search returns up to maxPlaces candidates for query, best first, each
// with a short label; candidates with the same label are dropped, keeping
// the first. It returns ErrNoResults when there are none. Results, including
// none, are cached like Geocode's.
func (g *Geocoder) Search(ctx context.Context, query string) ([]Place, error) {
	key := cacheKey(query)
	if key == "" {
		return nil, ErrNoResults
	}

	if g.cache != nil {
		if b, fetchedAt, ok, err := g.cache.GetPlaceSearch(ctx, key); err == nil && ok {
			var places []Place
			if err := json.Unmarshal(b, &places); err == nil && fresh(len(places), fetchedAt, time.Now()) {
				if len(places) == 0 {
					return nil, ErrNoResults
				}
				return places, nil
			}
		}
	} else if places, ok := g.memGet(key); ok {
		if len(places) == 0 {
			return nil, ErrNoResults
		}
		return places, nil
	}

	results, err := g.fetch(ctx, query, placesToAskFor)
	if err != nil && !errors.Is(err, ErrNoResults) {
		return nil, err
	}
	places, err := toPlaces(results)
	if err != nil {
		return nil, err
	}

	if g.cache != nil {
		// Best effort, as in Geocode. An empty list is cached too, so a
		// query that finds nothing doesn't go upstream every time it's
		// retried.
		if b, err := json.Marshal(places); err == nil {
			_ = g.cache.PutPlaceSearch(ctx, key, b)
		}
		_ = g.cache.PrunePlaceSearch(ctx, placeSearchHitTTL, placeSearchMissTTL)
	} else {
		g.memPut(key, places)
	}
	if len(places) == 0 {
		return nil, ErrNoResults
	}
	return places, nil
}

// fresh reports whether a cached search with n places, fetched at
// fetchedAt, can still be used at now.
func fresh(n int, fetchedAt, now time.Time) bool {
	ttl := placeSearchHitTTL
	if n == 0 {
		ttl = placeSearchMissTTL
	}
	return now.Sub(fetchedAt) < ttl
}

// toPlaces labels results and drops repeats, keeping at most maxPlaces.
func toPlaces(results []nominatimResult) ([]Place, error) {
	places := []Place{} // not nil: cached as [], meaning "searched, none found"
	seen := map[string]bool{}
	for _, r := range results {
		lat, lon, err := coords(r)
		if err != nil {
			return nil, err
		}
		label := placeLabel(r)
		if seen[label] {
			continue
		}
		seen[label] = true
		places = append(places, Place{Label: label, Lat: lat, Lon: lon})
		if len(places) == maxPlaces {
			break
		}
	}
	return places, nil
}

// placeLabel makes a short label from a result: its name, the town or city
// it's in, and its county, e.g. "Donington Park, Castle Donington,
// Leicestershire". Nominatim's display_name has all of that but buried in
// roads, districts and postcodes, too long to scan as a list.
func placeLabel(r nominatimResult) string {
	var parts []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		for _, p := range parts {
			if p == s {
				return
			}
		}
		if s != "" {
			parts = append(parts, s)
		}
	}

	name := r.Name
	if name == "" {
		// Addresses and some features have no name of their own.
		name, _, _ = strings.Cut(r.DisplayName, ",")
	}
	add(name)
	for _, k := range []string{"town", "city", "village", "suburb", "hamlet"} {
		if v := r.Address[k]; v != "" && v != name {
			add(v)
			break
		}
	}
	if v := r.Address["county"]; v != "" {
		add(v)
	} else {
		add(r.Address["state_district"])
	}
	return strings.Join(parts, ", ")
}

// coords parses a result's latitude and longitude, which Nominatim sends as
// strings.
func coords(r nominatimResult) (lat, lon float64, err error) {
	lat, err = strconv.ParseFloat(r.Lat, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("bad latitude %q: %w", r.Lat, err)
	}
	lon, err = strconv.ParseFloat(r.Lon, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("bad longitude %q: %w", r.Lon, err)
	}
	return lat, lon, nil
}

// fetch asks Nominatim for up to limit results, retrying rate-limited
// requests up to the configured limit. It returns ErrNoResults rather than
// an empty slice.
func (g *Geocoder) fetch(ctx context.Context, query string, limit int) ([]nominatimResult, error) {
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := g.waitTurn(ctx); err != nil {
			return nil, err
		}

		results, retryAfter, err := g.fetchOnce(ctx, query, limit)
		if err == nil {
			return results, nil
		}
		lastErr = err
		if retryAfter < 0 || attempt == maxAttempts {
			// Not a 429, or out of attempts.
			break
		}
		if retryAfter > maxRetryWait {
			return nil, fmt.Errorf("%w (asked us to wait %s, too long)", err, retryAfter)
		}
		if err := sleep(ctx, retryAfter); err != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// fetchOnce makes a single upstream request. retryAfter is negative unless the
// server answered 429, in which case it is how long to wait before retrying.
func (g *Geocoder) fetchOnce(ctx context.Context, query string, limit int) (results []nominatimResult, retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.baseURL+"/search", nil)
	if err != nil {
		return nil, -1, err
	}
	q := url.Values{}
	q.Set("q", query)
	q.Set("format", "jsonv2")
	q.Set("addressdetails", "1")
	q.Set("limit", strconv.Itoa(limit))
	q.Set("countrycodes", "gb,ie")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("User-Agent", g.userAgent)

	res, err := g.http.Do(req)
	if err != nil {
		return nil, -1, err
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusTooManyRequests {
		return nil, parseRetryAfter(res.Header.Get("Retry-After")), fmt.Errorf("geocoding failed: %s", res.Status)
	}
	if res.StatusCode != http.StatusOK {
		return nil, -1, fmt.Errorf("geocoding failed: %s", res.Status)
	}

	if err := json.NewDecoder(res.Body).Decode(&results); err != nil {
		return nil, -1, fmt.Errorf("decoding geocoding response: %w", err)
	}
	if len(results) == 0 {
		return nil, -1, ErrNoResults
	}
	return results, -1, nil
}

// waitTurn blocks until at least minInterval has passed since the previous
// upstream request, so concurrent callers queue rather than burst. The slot is
// reserved before sleeping, which keeps the spacing right under contention.
func (g *Geocoder) waitTurn(ctx context.Context) error {
	for {
		g.mu.Lock()
		now := time.Now()
		start := g.last.Add(g.minInterval)
		if start.Before(now) {
			start = now
		}
		g.mu.Unlock()

		if err := sleep(ctx, time.Until(start)); err != nil {
			return err
		}

		g.mu.Lock()
		now = time.Now()
		if g.last.Add(g.minInterval).After(now) {
			g.mu.Unlock()
			continue
		}
		g.last = now
		g.mu.Unlock()
		return nil
	}
}

// parseRetryAfter reads the delay-seconds form of Retry-After. Nominatim does
// not always send it, so a missing or unparseable header falls back to 2s.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(v); err == nil {
		if wait := time.Until(when); wait > 0 {
			return wait
		}
	}
	return 2 * time.Second
}

// sleep waits for a duration or returns early when the context is cancelled.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
