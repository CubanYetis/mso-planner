package geo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BigRedS/mso-planner/internal/db"
)

// testConfig returns a fast configuration whose services use the test server.
func testConfig(url string) Config {
	return Config{NominatimURL: url, OSRMURL: url, Contact: "test@example.com"}
}

// stub starts a server that counts requests and answers with handler.
func stub(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// okHandler returns a single successful Nominatim result.
func okHandler(w http.ResponseWriter, _ *http.Request) {
	fmt.Fprint(w, `[{"lat":"52.5","lon":"-1.25"}]`)
}

// TestConfigFromEnv verifies required and optional environment configuration.
func TestConfigFromEnv(t *testing.T) {
	t.Setenv("MSO_CONTACT", "")
	if _, err := ConfigFromEnv(); err == nil {
		t.Error("want an error when MSO_CONTACT is unset")
	}

	t.Setenv("MSO_CONTACT", "me@example.com")
	t.Setenv("NOMINATIM_URL", "http://localhost:8088/")
	t.Setenv("OSRM_URL", "")
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NominatimURL != "http://localhost:8088" {
		t.Errorf("NominatimURL = %q, want trailing slash trimmed", cfg.NominatimURL)
	}
	if cfg.OSRMURL != DefaultOSRMURL {
		t.Errorf("OSRMURL = %q, want default", cfg.OSRMURL)
	}
	if !strings.Contains(cfg.UserAgent(), "me@example.com") {
		t.Errorf("UserAgent %q lacks the contact", cfg.UserAgent())
	}
}

// TestGeocodeSuccess verifies request construction and response parsing.
func TestGeocodeSuccess(t *testing.T) {
	var got *http.Request
	srv, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		okHandler(w, r)
	})
	g := NewGeocoder(testConfig(srv.URL), nil)

	lat, lon, err := g.Geocode(context.Background(), "LE3 3GB")
	if err != nil {
		t.Fatal(err)
	}
	if lat != 52.5 || lon != -1.25 {
		t.Errorf("got (%v, %v), want (52.5, -1.25)", lat, lon)
	}
	q := got.URL.Query()
	if q.Get("q") != "LE3 3GB" || q.Get("format") != "jsonv2" || q.Get("limit") != "1" || q.Get("countrycodes") != "gb,ie" {
		t.Errorf("unexpected query: %v", q)
	}
	if !strings.Contains(got.Header.Get("User-Agent"), "test@example.com") {
		t.Errorf("User-Agent = %q, want it to carry the contact", got.Header.Get("User-Agent"))
	}
}

// TestGeocodeErrors verifies malformed and unsuccessful upstream responses.
func TestGeocodeErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr error // nil means any error
	}{
		{"no results", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[]`) }, ErrNoResults},
		{"malformed json", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `not json`) }, nil},
		{"bad latitude", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[{"lat":"x","lon":"1"}]`) }, nil},
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, n := stub(t, tt.handler)
			g := NewGeocoder(testConfig(srv.URL), nil)

			_, _, err := g.Geocode(context.Background(), "somewhere")
			if err == nil {
				t.Fatal("want an error")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			if n.Load() != 1 {
				t.Errorf("%d requests, want 1 (only 429 is retried)", n.Load())
			}
		})
	}
}

// TestGeocodeEmptyQueryMakesNoRequest verifies blank queries fail locally.
func TestGeocodeEmptyQueryMakesNoRequest(t *testing.T) {
	srv, n := stub(t, okHandler)
	g := NewGeocoder(testConfig(srv.URL), nil)

	if _, _, err := g.Geocode(context.Background(), "   "); !errors.Is(err, ErrNoResults) {
		t.Errorf("err = %v, want ErrNoResults", err)
	}
	if n.Load() != 0 {
		t.Errorf("%d requests, want 0", n.Load())
	}
}

// TestGeocodeRetriesOn429 verifies rate-limit responses are retried.
func TestGeocodeRetriesOn429(t *testing.T) {
	var calls atomic.Int32
	srv, n := stub(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		okHandler(w, r)
	})
	g := NewGeocoder(testConfig(srv.URL), nil)

	if _, _, err := g.Geocode(context.Background(), "somewhere"); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 2 {
		t.Errorf("%d requests, want 2", n.Load())
	}
}

// TestGeocodeGivesUpAfterRepeated429 verifies retries have a fixed limit.
func TestGeocodeGivesUpAfterRepeated429(t *testing.T) {
	srv, n := stub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	g := NewGeocoder(testConfig(srv.URL), nil)

	_, _, err := g.Geocode(context.Background(), "somewhere")
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err = %v, want a 429 error", err)
	}
	if n.Load() != maxAttempts {
		t.Errorf("%d requests, want %d", n.Load(), maxAttempts)
	}
}

// TestGeocodeDoesNotObeyVeryLongRetryAfter verifies excessive waits fail fast.
func TestGeocodeDoesNotObeyVeryLongRetryAfter(t *testing.T) {
	srv, n := stub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	g := NewGeocoder(testConfig(srv.URL), nil)

	start := time.Now()
	if _, _, err := g.Geocode(context.Background(), "somewhere"); err == nil {
		t.Fatal("want an error")
	}
	if n.Load() != 1 || time.Since(start) > time.Second {
		t.Errorf("%d requests in %s, want 1 request and no sleeping", n.Load(), time.Since(start))
	}
}

// TestGeocodeSpacesRequests verifies the minimum upstream request interval.
func TestGeocodeSpacesRequests(t *testing.T) {
	srv, _ := stub(t, okHandler)
	cfg := testConfig(srv.URL)
	cfg.MinInterval = 60 * time.Millisecond
	g := NewGeocoder(cfg, nil)

	start := time.Now()
	for i := 0; i < 3; i++ {
		if _, _, err := g.Geocode(context.Background(), fmt.Sprintf("place %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	// The first request is immediate; the next two each wait a full interval.
	if elapsed := time.Since(start); elapsed < 110*time.Millisecond {
		t.Errorf("3 requests took %s, want >= 120ms of spacing", elapsed)
	}
}

// TestGeocodeStopsWhenContextCancelled verifies cancelled waits return promptly.
func TestGeocodeStopsWhenContextCancelled(t *testing.T) {
	srv, _ := stub(t, okHandler)
	cfg := testConfig(srv.URL)
	cfg.MinInterval = time.Hour
	g := NewGeocoder(cfg, nil)

	// The first call takes the free slot; the second would wait an hour.
	if _, _, err := g.Geocode(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := g.Geocode(ctx, "two"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
}

// TestGeocodeUsesCache verifies equivalent queries share a cached result.
func TestGeocodeUsesCache(t *testing.T) {
	dsn := os.Getenv("MSO_TEST_DSN")
	if dsn == "" {
		t.Skip("MSO_TEST_DSN not set")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	srv, n := stub(t, okHandler)
	g := NewGeocoder(testConfig(srv.URL), pool)
	place := fmt.Sprintf("Cache Test %d", time.Now().UnixNano())

	for _, q := range []string{place, place, "  " + strings.ToUpper(place) + "  "} {
		lat, lon, err := g.Geocode(ctx, q)
		if err != nil || lat != 52.5 || lon != -1.25 {
			t.Fatalf("Geocode(%q) = (%v, %v, %v)", q, lat, lon, err)
		}
	}
	if n.Load() != 1 {
		t.Errorf("%d upstream requests, want 1 (rest served from cache, case/space-insensitively)", n.Load())
	}
}

const osrmOK = `{"code":"Ok","routes":[{"distance":1500.5,"duration":90,
 "geometry":{"coordinates":[[-1.0,52.0],[-1.1,52.1],[5]]},
 "legs":[{"steps":[{"name":"Great North Way","ref":"A1"},{"name":"","ref":"M1"},{"name":"Side Street"}]},{"steps":[{"name":"","ref":"A1(M);A1"}]}]}]}`

// TestRouterRoute verifies OSRM request construction and response conversion.
func TestRouterRoute(t *testing.T) {
	var got *http.Request
	srv, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		fmt.Fprint(w, osrmOK)
	})

	r, err := NewRouter(testConfig(srv.URL)).Route(context.Background(), Point{Lat: 52, Lon: -1}, Point{Lat: 53, Lon: -2})
	if err != nil {
		t.Fatal(err)
	}

	if want := "/route/v1/driving/-1.000000,52.000000;-2.000000,53.000000"; got.URL.Path != want {
		t.Errorf("path = %q, want %q (OSRM wants lon,lat)", got.URL.Path, want)
	}
	if !strings.Contains(got.Header.Get("User-Agent"), "test@example.com") {
		t.Errorf("User-Agent = %q", got.Header.Get("User-Agent"))
	}
	if r.Distance != 1500.5 || r.Duration != 90 {
		t.Errorf("distance/duration = %v/%v", r.Distance, r.Duration)
	}
	wantPts := []Point{{Lat: 52, Lon: -1}, {Lat: 52.1, Lon: -1.1}}
	if len(r.Geometry) != 2 || r.Geometry[0] != wantPts[0] || r.Geometry[1] != wantPts[1] {
		t.Errorf("geometry = %+v, want %+v (malformed coordinate skipped, GeoJSON lon,lat flipped)", r.Geometry, wantPts)
	}
	wantSteps := []Step{
		{Name: "Great North Way", Ref: "A1"},
		{Name: "", Ref: "M1"},
		{Name: "Side Street"},
		{Name: "", Ref: "A1(M);A1"},
	}
	if !reflect.DeepEqual(r.Steps, wantSteps) {
		t.Errorf("steps = %+v, want %+v (ref must be kept: OSRM puts road numbers there)", r.Steps, wantSteps)
	}
}

// TestRouterErrors verifies invalid OSRM responses return errors.
func TestRouterErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"http error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }},
		{"osrm code not Ok", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"code":"NoRoute","routes":[]}`) }},
		{"no routes", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"code":"Ok","routes":[]}`) }},
		{"malformed json", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `<html>`) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := stub(t, tt.handler)
			if _, err := NewRouter(testConfig(srv.URL)).Route(context.Background(), Point{}, Point{}); err == nil {
				t.Error("want an error")
			}
		})
	}
}

// donningtonResults is shaped like Nominatim's real jsonv2 answer for
// "donnington park" (trimmed): one place repeated as several roads, which
// should collapse to one candidate.
const donningtonResults = `[
 {"lat":"50.82","lon":"-0.80","name":"Donnington Park","display_name":"Donnington Park, Donnington, Chichester, West Sussex, England",
  "address":{"park":"Donnington Park","village":"Donnington","city":"Chichester","county":"West Sussex"}},
 {"lat":"51.41","lon":"-1.33","name":"Donnington Park","display_name":"Donnington Park, Shaw cum Donnington, West Berkshire, England",
  "address":{"road":"Donnington Park","village":"Donnington","county":"West Berkshire"}},
 {"lat":"50.82","lon":"-0.81","name":"Donnington Park","display_name":"Donnington Park, Apuldram, Chichester, West Sussex, England",
  "address":{"road":"Donnington Park","village":"Apuldram","city":"Chichester","county":"West Sussex"}},
 {"lat":"53.80","lon":"-1.55","name":"","display_name":"12 Some Street, Leeds, West Yorkshire, England",
  "address":{"house_number":"12","road":"Some Street","city":"Leeds","state_district":"West Yorkshire"}}
]`

func TestSearch(t *testing.T) {
	var got *http.Request
	srv, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		fmt.Fprint(w, donningtonResults)
	})
	g := NewGeocoder(testConfig(srv.URL), nil)

	places, err := g.Search(context.Background(), "donnington park")
	if err != nil {
		t.Fatal(err)
	}
	want := []Place{
		{Label: "Donnington Park, Chichester, West Sussex", Lat: 50.82, Lon: -0.80},
		{Label: "Donnington Park, Donnington, West Berkshire", Lat: 51.41, Lon: -1.33},
		// The second Chichester entry is the same label, so it's dropped.
		{Label: "12 Some Street, Leeds, West Yorkshire", Lat: 53.80, Lon: -1.55}, // no name: first part of display_name
	}
	if !reflect.DeepEqual(places, want) {
		t.Errorf("got  %+v\nwant %+v", places, want)
	}
	q := got.URL.Query()
	if q.Get("format") != "jsonv2" || q.Get("addressdetails") != "1" || q.Get("limit") != "10" {
		t.Errorf("unexpected query: %v", q)
	}
}

func TestSearchKeepsAtMostFive(t *testing.T) {
	var results []string
	for i := 0; i < 10; i++ {
		results = append(results, fmt.Sprintf(`{"lat":"52","lon":"-1","name":"Place %d","address":{}}`, i))
	}
	srv, _ := stub(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "["+strings.Join(results, ",")+"]")
	})
	places, err := NewGeocoder(testConfig(srv.URL), nil).Search(context.Background(), "place")
	if err != nil {
		t.Fatal(err)
	}
	if len(places) != 5 || places[0].Label != "Place 0" || places[4].Label != "Place 4" {
		t.Errorf("got %+v, want Place 0..4", places)
	}
}

func TestPlaceLabel(t *testing.T) {
	tests := []struct {
		name string
		r    nominatimResult
		want string
	}{
		{"town beats city", nominatimResult{Name: "Donington Park", Address: map[string]string{"town": "Castle Donington", "city": "Derby", "county": "Leicestershire"}}, "Donington Park, Castle Donington, Leicestershire"},
		{"city that is the name is skipped", nominatimResult{Name: "Leeds", Address: map[string]string{"city": "Leeds", "state_district": "West Yorkshire"}}, "Leeds, West Yorkshire"},
		{"postcode", nominatimResult{Name: "LE11 3TU", Address: map[string]string{"city": "Charnwood", "county": "Leicestershire"}}, "LE11 3TU, Charnwood, Leicestershire"},
		{"county is not repeated", nominatimResult{Name: "Rutland Water", Address: map[string]string{"village": "Rutland", "county": "Rutland"}}, "Rutland Water, Rutland"},
		{"nothing but a name", nominatimResult{Name: "Somewhere"}, "Somewhere"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := placeLabel(tt.r); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSearchErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr error // nil means any error
	}{
		{"no results", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[]`) }, ErrNoResults},
		{"bad longitude", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[{"lat":"1","lon":"x"}]`) }, nil},
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := stub(t, tt.handler)
			_, err := NewGeocoder(testConfig(srv.URL), nil).Search(context.Background(), "somewhere")
			if err == nil {
				t.Fatal("want an error")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// TestSearchUsesCache checks repeat searches, including ones that found
// nothing, are answered from Postgres.
func TestSearchUsesCache(t *testing.T) {
	dsn := os.Getenv("MSO_TEST_DSN")
	if dsn == "" {
		t.Skip("MSO_TEST_DSN not set")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	found := fmt.Sprintf("Search Cache Test %d", time.Now().UnixNano())
	missing := found + " nowhere"
	srv, n := stub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") == missing {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, donningtonResults)
	})
	g := NewGeocoder(testConfig(srv.URL), pool)

	for _, q := range []string{found, "  " + strings.ToUpper(found) + " "} {
		places, err := g.Search(ctx, q)
		if err != nil || len(places) != 3 {
			t.Fatalf("Search(%q) = %d places, %v; want 3", q, len(places), err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := g.Search(ctx, missing); !errors.Is(err, ErrNoResults) {
			t.Fatalf("Search(missing) err = %v, want ErrNoResults", err)
		}
	}
	if n.Load() != 2 {
		t.Errorf("%d upstream requests, want 2 (one per distinct query; repeats from cache)", n.Load())
	}
}

func TestFresh(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name string
		n    int
		age  time.Duration
		want bool
	}{
		{"recent hit", 3, time.Hour, true},
		{"month-old hit", 3, 31 * 24 * time.Hour, false},
		{"recent miss", 0, time.Hour, true},
		{"day-old miss", 0, 25 * time.Hour, false},
		{"week-old hit", 1, 7 * 24 * time.Hour, true},
	}
	for _, tt := range tests {
		if got := fresh(tt.n, now.Add(-tt.age), now); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestSearchMemoryCache covers the in-memory cache used when there's no
// database cache (the web UI in read-only mode).
func TestSearchMemoryCache(t *testing.T) {
	srv, n := stub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") == "nowhere" {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, donningtonResults)
	})
	g := NewGeocoder(testConfig(srv.URL), nil)
	ctx := context.Background()

	for _, q := range []string{"donnington park", "  Donnington  PARK "} {
		if places, err := g.Search(ctx, q); err != nil || len(places) != 3 {
			t.Fatalf("Search(%q) = %d places, %v; want 3", q, len(places), err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := g.Search(ctx, "nowhere"); !errors.Is(err, ErrNoResults) {
			t.Fatalf("Search(nowhere) err = %v, want ErrNoResults", err)
		}
	}
	if n.Load() != 2 {
		t.Fatalf("%d upstream requests, want 2 (repeats from memory)", n.Load())
	}

	// An entry past its TTL is looked up again.
	g.memMu.Lock()
	e := g.mem["nowhere"]
	e.fetchedAt = time.Now().Add(-2 * placeSearchMissTTL)
	g.mem["nowhere"] = e
	g.memMu.Unlock()
	if _, err := g.Search(ctx, "nowhere"); !errors.Is(err, ErrNoResults) {
		t.Fatalf("Search(nowhere) err = %v, want ErrNoResults", err)
	}
	if n.Load() != 3 {
		t.Errorf("%d upstream requests, want 3 (stale entry refetched)", n.Load())
	}
}

func TestMemoryCacheIsCapped(t *testing.T) {
	g := NewGeocoder(testConfig("http://unused.invalid"), nil)
	for i := 0; i < maxMemPlaces+50; i++ {
		g.memPut(fmt.Sprintf("query %d", i), nil)
	}
	if len(g.mem) != maxMemPlaces {
		t.Errorf("%d entries, want the cap of %d", len(g.mem), maxMemPlaces)
	}
	// Replacing an entry already there doesn't evict anything.
	g.memPut(fmt.Sprintf("query %d", maxMemPlaces+49), []Place{{Label: "x"}})
	if len(g.mem) != maxMemPlaces {
		t.Errorf("after an update: %d entries, want %d", len(g.mem), maxMemPlaces)
	}
}

// TestRouterSpacesConcurrentRequests checks route requests made at the same
// moment (several people planning at once) are queued, not sent together:
// the OSRM demo server allows one a second for the whole site.
func TestRouterSpacesConcurrentRequests(t *testing.T) {
	var mu sync.Mutex
	var times []time.Time
	srv, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		fmt.Fprint(w, osrmOK)
	})
	cfg := testConfig(srv.URL)
	cfg.MinInterval = 60 * time.Millisecond
	rt := NewRouter(cfg)

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := rt.Route(context.Background(), Point{Lat: 52, Lon: -1}, Point{Lat: 53, Lon: -2}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	if len(times) != 3 {
		t.Fatalf("%d requests reached the server, want all 3 (queued, not dropped)", len(times))
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < 50*time.Millisecond {
			t.Errorf("requests %d and %d arrived %s apart, want >= 60ms", i-1, i, gap)
		}
	}
}

func TestRouterStopsWaitingWhenContextCancelled(t *testing.T) {
	srv, n := stub(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, osrmOK) })
	cfg := testConfig(srv.URL)
	cfg.MinInterval = time.Hour
	rt := NewRouter(cfg)
	if _, err := rt.Route(context.Background(), Point{Lat: 52, Lon: -1}, Point{Lat: 53, Lon: -2}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := rt.Route(ctx, Point{Lat: 52, Lon: -1}, Point{Lat: 53, Lon: -2}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline (the second request should be waiting its turn)", err)
	}
	if n.Load() != 1 {
		t.Errorf("%d requests sent, want 1", n.Load())
	}
}
