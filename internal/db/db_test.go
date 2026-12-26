package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/BigRedS/mso-planner/internal/models"
)

// testContext returns a context with a deadline, so a hung database fails the
// test instead of hanging the run. It is cancelled after the test's other
// cleanups, so they can use it too.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// testPool connects to the Postgres named by MSO_TEST_DSN and skips the test
// if it isn't set. Use a throwaway database, not your real one:
//
//	docker compose exec postgres createdb -U mso mso_test
//	export MSO_TEST_DSN="postgres://mso:msopassword@localhost:5432/mso_test?sslmode=disable"
func testPool(t *testing.T) *Pool {
	t.Helper()
	dsn := os.Getenv("MSO_TEST_DSN")
	if dsn == "" {
		t.Skip("MSO_TEST_DSN not set")
	}
	ctx := testContext(t)
	p, err := Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatalf("migrating: %v", err)
	}
	return p
}

// TestGeocodeCache verifies cache misses, writes, and subsequent reads.
func TestGeocodeCache(t *testing.T) {
	p := testPool(t)
	ctx := testContext(t)
	key := fmt.Sprintf("test query %d", time.Now().UnixNano())

	_, _, ok, err := p.GetGeocode(ctx, key)
	if err != nil || ok {
		t.Fatalf("miss: ok=%v err=%v, want ok=false err=nil", ok, err)
	}

	if err := p.PutGeocode(ctx, key, 52.5, -1.25); err != nil {
		t.Fatal(err)
	}
	lat, lon, ok, err := p.GetGeocode(ctx, key)
	if err != nil || !ok || lat != 52.5 || lon != -1.25 {
		t.Fatalf("hit: got (%v, %v, %v, %v), want (52.5, -1.25, true, nil)", lat, lon, ok, err)
	}

	if err := p.PutGeocode(ctx, key, 1, 2); err != nil {
		t.Fatal(err)
	}
	lat, lon, _, _ = p.GetGeocode(ctx, key)
	if lat != 1 || lon != 2 {
		t.Errorf("overwrite: got (%v, %v), want (1, 2)", lat, lon)
	}
}

// TestListServicesNullColumns is a regression test: rows with NULLs in the
// optional text columns (possible via hand-maintained data; the scraper
// writes "") must not break ListServices.
func TestListServicesNullColumns(t *testing.T) {
	p := testPool(t)
	ctx := testContext(t)
	slug := fmt.Sprintf("null-columns-%d", time.Now().UnixNano())

	var id int64
	err := p.pool.QueryRow(ctx, `
		INSERT INTO service_areas (slug, name, mso_url, road, direction, location_raw, postcode, address, operator, last_scraped_at)
		VALUES ($1, 'Null Test', 'https://example.com/'||$1, 'M1', 'both', NULL, NULL, NULL, NULL, NULL)
		RETURNING id
	`, slug).Scan(&id)
	if err != nil {
		t.Fatalf("inserting service: %v", err)
	}
	if _, err := p.pool.Exec(ctx, `
		INSERT INTO facilities (service_area_id, ev_charger_info, outdoor_space_info)
		VALUES ($1, NULL, NULL)
	`, id); err != nil {
		t.Fatalf("inserting facilities: %v", err)
	}
	if _, err := p.pool.Exec(ctx, `
		INSERT INTO service_roads (service_area_id, road) VALUES ($1, 'M1')
	`, id); err != nil {
		t.Fatalf("inserting service_roads: %v", err)
	}
	t.Cleanup(func() {
		if _, err := p.pool.Exec(ctx, `DELETE FROM service_areas WHERE id = $1`, id); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	services, err := p.ListServices(ctx, ListServicesOptions{Road: "M1"})
	if err != nil {
		t.Fatalf("ListServices with NULL columns: %v", err)
	}
	found := false
	for _, sa := range services {
		if sa.Slug == slug {
			found = true
		}
	}
	if !found {
		t.Error("inserted service not returned by ListServices")
	}
}

// TestListServicesMissingCoordinates checks that NULL and zero coordinates
// are both treated as missing, and real coordinates are not.
func TestListServicesMissingCoordinates(t *testing.T) {
	p := testPool(t)
	ctx := testContext(t)
	prefix := fmt.Sprintf("missing-coords-%d", time.Now().UnixNano())

	insert := func(slug string, lat, lon interface{}) {
		t.Helper()
		if _, err := p.pool.Exec(ctx, `
			INSERT INTO service_areas (slug, name, mso_url, road, direction, postcode, latitude, longitude)
			VALUES ($1, $1, 'https://example.com/'||$1, 'M1', 'both', 'LE1 1AA', $2, $3)
		`, slug, lat, lon); err != nil {
			t.Fatalf("inserting %s: %v", slug, err)
		}
	}
	insert(prefix+"-null", nil, nil)
	insert(prefix+"-zero", 0, 0)
	insert(prefix+"-null-lat", nil, -1.25)
	insert(prefix+"-null-lon", 52.5, nil)
	insert(prefix+"-zero-lon", 51.5, 0) // Greenwich meridian: genuinely geocoded
	insert(prefix+"-geocoded", 52.5, -1.25)
	t.Cleanup(func() {
		if _, err := p.pool.Exec(ctx, `DELETE FROM service_areas WHERE slug LIKE $1`, prefix+"%"); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	missing, err := p.ListServicesMissingCoordinates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, sa := range missing {
		got[sa.Slug] = true
		// The database may be reused, so only check rows this test inserted.
		if strings.HasPrefix(sa.Slug, prefix) && sa.Postcode != "LE1 1AA" {
			t.Errorf("%s: postcode = %q, want LE1 1AA", sa.Slug, sa.Postcode)
		}
	}
	if !got[prefix+"-null"] || !got[prefix+"-zero"] || !got[prefix+"-null-lat"] || !got[prefix+"-null-lon"] {
		t.Errorf("null and zero rows should be missing coordinates, got %v", got)
	}
	if got[prefix+"-geocoded"] || got[prefix+"-zero-lon"] {
		t.Error("geocoded row reported as missing coordinates")
	}
}

// TestListServicesHalfNullCoordinates is a regression test: a row with only
// one coordinate set must come back as (0, 0), not with the NULL half
// silently turned into a real-looking coordinate, while a genuine zero
// longitude is preserved.
func TestListServicesHalfNullCoordinates(t *testing.T) {
	p := testPool(t)
	ctx := testContext(t)
	prefix := fmt.Sprintf("half-null-%d", time.Now().UnixNano())

	for slug, c := range map[string][2]interface{}{
		prefix + "-null-lon": {52.5, nil},
		prefix + "-zero-lon": {51.5, 0},
	} {
		var id int64
		if err := p.pool.QueryRow(ctx, `
			INSERT INTO service_areas (slug, name, mso_url, road, direction, latitude, longitude)
			VALUES ($1, $1, 'https://example.com/'||$1, 'M1', 'both', $2, $3)
			RETURNING id
		`, slug, c[0], c[1]).Scan(&id); err != nil {
			t.Fatalf("inserting %s: %v", slug, err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO facilities (service_area_id) VALUES ($1)`, id); err != nil {
			t.Fatalf("inserting facilities: %v", err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO service_roads (service_area_id, road) VALUES ($1, 'M1')`, id); err != nil {
			t.Fatalf("inserting service_roads: %v", err)
		}
	}
	t.Cleanup(func() {
		if _, err := p.pool.Exec(ctx, `DELETE FROM service_areas WHERE slug LIKE $1`, prefix+"%"); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	services, err := p.ListServices(ctx, ListServicesOptions{Road: "M1", Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	// Without this the checks below would pass if nothing came back at all.
	seen := map[string]bool{}
	for _, sa := range services {
		seen[sa.Slug] = true
		switch sa.Slug {
		case prefix + "-null-lon":
			if sa.Latitude != 0 || sa.Longitude != 0 {
				t.Errorf("null-lon: got (%v, %v), want (0, 0)", sa.Latitude, sa.Longitude)
			}
		case prefix + "-zero-lon":
			if sa.Latitude != 51.5 || sa.Longitude != 0 {
				t.Errorf("zero-lon: got (%v, %v), want (51.5, 0)", sa.Latitude, sa.Longitude)
			}
		}
	}
	for _, slug := range []string{prefix + "-null-lon", prefix + "-zero-lon"} {
		if !seen[slug] {
			t.Errorf("%s not returned by ListServices", slug)
		}
	}
}

// TestMigrateCreatesGeocodeCache is a regression test for the backfill
// command, which geocodes through the cache and so needs Migrate to have run
// even against a database that predates the table.
func TestPlaceSearchCache(t *testing.T) {
	p := testPool(t)
	ctx := testContext(t)
	key := fmt.Sprintf("test place query %d", time.Now().UnixNano())

	if _, _, ok, err := p.GetPlaceSearch(ctx, key); err != nil || ok {
		t.Fatalf("miss: ok=%v err=%v, want ok=false err=nil", ok, err)
	}

	want := `[{"label": "Somewhere, Shire", "lat": 52.5, "lon": -1.25}]`
	if err := p.PutPlaceSearch(ctx, key, []byte(want)); err != nil {
		t.Fatal(err)
	}
	got, fetchedAt, ok, err := p.GetPlaceSearch(ctx, key)
	if err != nil || !ok {
		t.Fatalf("hit: ok=%v err=%v, want ok=true err=nil", ok, err)
	}
	if age := time.Since(fetchedAt); age < -time.Minute || age > time.Minute {
		t.Errorf("fetchedAt = %v, want about now", fetchedAt)
	}
	// JSONB reorders keys and respaces, so compare meaning, not text.
	var gotV, wantV any
	if err := json.Unmarshal(got, &gotV); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantV); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotV, wantV) {
		t.Fatalf("hit: got %s, want %s", got, want)
	}

	if err := p.PutPlaceSearch(ctx, key, []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if got, _, _, _ := p.GetPlaceSearch(ctx, key); string(got) != `[]` {
		t.Errorf("overwrite: got %s, want []", got)
	}
}

func TestMigrateCreatesGeocodeCache(t *testing.T) {
	ctx := testContext(t)
	// Own schema: dropping the table in the shared one would race other tests.
	p, err := Connect(ctx, freshSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	if _, err := p.pool.Exec(ctx, `DROP TABLE geocode_cache`); err != nil {
		t.Fatal(err)
	}
	if err := p.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, _, _, err := p.GetGeocode(ctx, "after migrate"); err != nil {
		t.Errorf("GetGeocode after Migrate: %v", err)
	}
}

// TestMigrateConcurrent is a regression test: several processes (web and
// scraper deploying together, or test packages run in parallel) migrating an
// empty database at once used to fail with "duplicate key value violates
// unique constraint pg_type_typname_nsp_index", because CREATE TABLE IF NOT
// EXISTS is not safe against a concurrent create of the same table.
//
// The race only happens when the tables don't exist yet, so each run migrates
// into a fresh, empty schema (via search_path) rather than the shared one.
func TestMigrateConcurrent(t *testing.T) {
	ctx := testContext(t)
	dsn := freshSchemaDSN(t)

	// One pool per goroutine, standing in for separate processes.
	const n = 8
	pools := make([]*Pool, n)
	for i := range pools {
		p, err := Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		pools[i] = p
	}

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for _, p := range pools {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- p.Migrate(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent Migrate: %v", err)
		}
	}
}

// TestMigrateWhileWriting is a regression test: Migrate against an existing
// schema while another session inserts into service_roads used to deadlock.
// ALTER TABLE ... ADD COLUMN IF NOT EXISTS takes an AccessExclusive lock on
// service_areas even when the column exists, and with the whole schema in one
// transaction Migrate then held it while waiting to lock service_roads; the
// insert holds service_roads and waits on service_areas for its foreign-key
// check. That's the web pod restarting mid-scrape, or test packages run in
// parallel.
func TestMigrateWhileWriting(t *testing.T) {
	ctx := testContext(t)
	dsn := freshSchemaDSN(t)
	migrator, err := Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(migrator.Close)
	writer, err := Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(writer.Close)
	if err := migrator.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	var id int64
	if err := writer.pool.QueryRow(ctx, `
		INSERT INTO service_areas (slug, name, mso_url, road) VALUES ('w', 'w', 'w', 'M1') RETURNING id
	`).Scan(&id); err != nil {
		t.Fatal(err)
	}

	// Race the two for a while; the deadlock needs an unlucky interleaving.
	deadline := time.Now().Add(3 * time.Second)
	writeErr := make(chan error, 1)
	go func() {
		for i := 0; time.Now().Before(deadline); i++ {
			if _, err := writer.pool.Exec(ctx,
				`INSERT INTO service_roads (service_area_id, road) VALUES ($1, $2)`,
				id, fmt.Sprintf("R%d", i)); err != nil {
				writeErr <- err
				return
			}
		}
		writeErr <- nil
	}()
	for time.Now().Before(deadline) {
		if err := migrator.Migrate(ctx); err != nil {
			t.Errorf("Migrate while writing: %v", err)
			break
		}
	}
	if err := <-writeErr; err != nil {
		t.Errorf("insert while migrating: %v", err)
	}
}

// freshSchemaDSN creates an empty schema, dropped when the test ends, and
// returns MSO_TEST_DSN pointed at it via search_path. For tests whose race
// needs tables that are missing, or that nothing else is using.
func freshSchemaDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("MSO_TEST_DSN")
	if dsn == "" {
		t.Skip("MSO_TEST_DSN not set")
	}
	ctx := testContext(t)
	admin := testPool(t)
	schemaName := fmt.Sprintf("migrate_test_%d", time.Now().UnixNano())
	if _, err := admin.pool.Exec(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.pool.Exec(ctx, "DROP SCHEMA "+schemaName+" CASCADE"); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schemaName)
	u.RawQuery = q.Encode()
	return u.String()
}

// TestOperators checks operator names are split on '&', trimmed, de-duplicated
// and sorted, and that filtering matches any name, case-insensitively.
func TestOperators(t *testing.T) {
	ctx := testContext(t)
	// Own schema, so the operator list holds only these rows.
	p, err := Connect(ctx, freshSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	for slug, operator := range map[string]any{
		"plain":      "Moto",
		"pair":       "Roadchef  & BP Express",
		"other-pair": "Moto  & Asda Express",
		"blank":      "",
		"null":       nil,
	} {
		var id int64
		if err := p.pool.QueryRow(ctx, `
			INSERT INTO service_areas (slug, name, mso_url, road, direction, operator)
			VALUES ($1, $1, 'https://example.com/'||$1, 'M1', 'both', $2) RETURNING id
		`, slug, operator).Scan(&id); err != nil {
			t.Fatal(err)
		}
		// ListServices only returns services with facilities, as scraped ones all have.
		if _, err := p.pool.Exec(ctx, `INSERT INTO facilities (service_area_id) VALUES ($1)`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO service_roads (service_area_id, road) VALUES ($1, 'M1')`, id); err != nil {
			t.Fatal(err)
		}
	}

	got, err := p.Operators(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Asda Express", "BP Express", "Moto", "Roadchef"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Operators = %q, want %q", got, want)
	}

	tests := []struct {
		operators []string
		want      []string
	}{
		{nil, []string{"blank", "null", "other-pair", "pair", "plain"}},
		{[]string{"Moto"}, []string{"other-pair", "plain"}},
		{[]string{"bp express"}, []string{"pair"}},
		{[]string{"Roadchef", "Asda Express"}, []string{"other-pair", "pair"}},
		{[]string{"BP"}, nil}, // whole names only: BP isn't BP Express
	}
	for _, tt := range tests {
		if got := listSlugs(t, p, ListServicesOptions{Operators: tt.operators}); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Operators %q: got %q, want %q", tt.operators, got, tt.want)
		}
	}

	// Chosen stops come back whatever the other options say.
	if got := listSlugs(t, p, ListServicesOptions{Operators: []string{"Moto"}, AvoidOperators: true, Include: []string{"plain"}}); !reflect.DeepEqual(got, []string{"plain", "blank", "null", "pair"}) { // included first
		t.Errorf("avoiding Moto but including plain: got %q", got)
	}
	// ...and the result limit can't cut them: "plain" sorts after "blank".
	if got := listSlugs(t, p, ListServicesOptions{Limit: 1, Include: []string{"plain"}}); !reflect.DeepEqual(got, []string{"plain"}) {
		t.Errorf("limit 1 including plain: got %q, want [plain]", got)
	}
	box := models.Bounds{MinLat: 10, MaxLat: 11, MinLon: 10, MaxLon: 11} // contains none of them
	if got := listSlugs(t, p, ListServicesOptions{Near: &box, Include: []string{"pair"}}); !reflect.DeepEqual(got, []string{"pair"}) {
		t.Errorf("box excluding everything but including pair: got %q", got)
	}

	avoid := []struct {
		operators []string
		want      []string
	}{
		{[]string{"Moto"}, []string{"blank", "null", "pair"}}, // no operator is never avoided
		{[]string{"BP Express", "Asda Express"}, []string{"blank", "null", "plain"}},
	}
	for _, tt := range avoid {
		if got := listSlugs(t, p, ListServicesOptions{Operators: tt.operators, AvoidOperators: true}); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("avoiding %q: got %q, want %q", tt.operators, got, tt.want)
		}
	}
}

func listSlugs(t *testing.T, p *Pool, opts ListServicesOptions) []string {
	t.Helper()
	services, err := p.ListServices(testContext(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, s := range services {
		slugs = append(slugs, s.Slug)
	}
	return slugs
}

func TestPrunePlaceSearch(t *testing.T) {
	ctx := testContext(t)
	// Own schema: pruning deletes by age across the whole table.
	p, err := Connect(ctx, freshSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	rows := []struct {
		query  string
		places string
		age    time.Duration
	}{
		{"new hit", `[{"label":"x"}]`, time.Hour},
		{"old hit", `[{"label":"x"}]`, 40 * 24 * time.Hour},
		{"new miss", `[]`, time.Hour},
		{"old miss", `[]`, 2 * 24 * time.Hour},
	}
	for _, r := range rows {
		if _, err := p.pool.Exec(ctx, `INSERT INTO place_search_cache (query, places, fetched_at) VALUES ($1, $2, NOW() - make_interval(secs => $3))`,
			r.query, r.places, r.age.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.PrunePlaceSearch(ctx, 30*24*time.Hour, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var left []string
	rs, err := p.pool.Query(ctx, `SELECT query FROM place_search_cache ORDER BY query`)
	if err != nil {
		t.Fatal(err)
	}
	left, err = pgx.CollectRows(rs, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"new hit", "new miss"}; !reflect.DeepEqual(left, want) {
		t.Errorf("left %q, want %q", left, want)
	}
}

// TestListServicesNear checks the route-surroundings filter keeps services
// inside the box whatever road they're filed under (MSO files some under a
// different road from the one a route reports), and drops those outside it
// or without coordinates.
func TestListServicesNear(t *testing.T) {
	ctx := testContext(t)
	p, err := Connect(ctx, freshSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		slug, road string
		lat, lon   any
	}{
		{"inside-m1", "M1", 52.5, -1.0},
		{"inside-filed-as-a42", "A42", 52.6, -1.02},
		{"outside", "M1", 54.0, -1.0},
		{"no-coords", "M1", nil, nil},
	} {
		var id int64
		if err := p.pool.QueryRow(ctx, `
			INSERT INTO service_areas (slug, name, mso_url, road, direction, latitude, longitude)
			VALUES ($1, $1, 'https://example.com/'||$1, $2, 'both', $3, $4) RETURNING id
		`, s.slug, s.road, s.lat, s.lon).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO facilities (service_area_id) VALUES ($1)`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO service_roads (service_area_id, road) VALUES ($1, $2)`, id, s.road); err != nil {
			t.Fatal(err)
		}
	}
	box := models.Bounds{MinLat: 52, MaxLat: 53, MinLon: -1.5, MaxLon: -0.5}
	got := listSlugs(t, p, ListServicesOptions{Near: &box})
	if want := []string{"inside-filed-as-a42", "inside-m1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := listSlugs(t, p, ListServicesOptions{}); len(got) != 4 {
		t.Errorf("without a box: %d services, want all 4", len(got))
	}
}

// TestUpsertKeepsAccessFields round-trips the infobox fields; an unknown
// online/offline must come back unknown, not false.
func TestUpsertKeepsAccessFields(t *testing.T) {
	ctx := testContext(t)
	p, err := Connect(ctx, freshSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	offline := false
	in := []models.ServiceArea{
		{Slug: "offline", Name: "Offline", MSOURL: "https://example.com/o", Road: "A23", Direction: "both",
			Online: &offline, AlsoAccessibleFrom: []string{"A273"}, SiteType: "Two sites located within a junction", MSOType: "primary"},
		{Slug: "unknown", Name: "Unknown", MSOURL: "https://example.com/u", Road: "M42", Direction: "both", MSOType: "planned"},
	}
	for _, sa := range in {
		if err := p.UpsertServiceArea(ctx, sa); err != nil {
			t.Fatal(err)
		}
	}
	out, err := p.ListServices(ctx, ListServicesOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]models.ServiceArea{}
	for _, sa := range out {
		got[sa.Slug] = sa
	}
	o := got["offline"]
	if o.Online == nil || *o.Online || !reflect.DeepEqual(o.AlsoAccessibleFrom, []string{"A273"}) || o.SiteType != "Two sites located within a junction" || o.MSOType != "primary" {
		t.Errorf("offline came back as online=%v also=%q stype=%q type=%q", o.Online, o.AlsoAccessibleFrom, o.SiteType, o.MSOType)
	}
	u := got["unknown"]
	if u.Online != nil || len(u.AlsoAccessibleFrom) != 0 || u.MSOType != "planned" {
		t.Errorf("unknown came back as online=%v also=%q type=%q", u.Online, u.AlsoAccessibleFrom, u.MSOType)
	}
}

// TestUpdateServiceCoordinatesOnlyFillsGaps is a regression test: the
// geocode backfill could overwrite the coordinates the scraper had stored
// from MSO's infobox since the backfill listed that service as missing.
func TestUpdateServiceCoordinatesOnlyFillsGaps(t *testing.T) {
	ctx := testContext(t)
	p, err := Connect(ctx, freshSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, sa := range []models.ServiceArea{
		{Slug: "located", Name: "Located", MSOURL: "https://example.com/l", Road: "M1", Direction: "both", Latitude: 52.5, Longitude: -1.2},
		{Slug: "missing", Name: "Missing", MSOURL: "https://example.com/m", Road: "M1", Direction: "both"},
	} {
		if err := p.UpsertServiceArea(ctx, sa); err != nil {
			t.Fatal(err)
		}
	}
	for _, slug := range []string{"located", "missing"} {
		applied, err := p.UpdateServiceCoordinates(ctx, slug, "", "", 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		if applied != (slug == "missing") {
			t.Errorf("%s: applied = %v", slug, applied)
		}
	}
	got := map[string][2]float64{}
	out, err := p.ListServices(ctx, ListServicesOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, sa := range out {
		got[sa.Slug] = [2]float64{sa.Latitude, sa.Longitude}
	}
	if got["located"] != [2]float64{52.5, -1.2} {
		t.Errorf("located: %v, want its own coordinates kept", got["located"])
	}
	if got["missing"] != [2]float64{1, 1} {
		t.Errorf("missing: %v, want the backfilled ones", got["missing"])
	}
}

// TestMigrateGivesUpOnLockedTable checks Migrate fails, rather than waiting
// indefinitely, when another transaction holds a table its schema
// statements need to lock.
func TestMigrateGivesUpOnLockedTable(t *testing.T) {
	ctx := testContext(t)
	dsn := freshSchemaDSN(t)
	p, err := Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	holder, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rollback(t, holder) })
	if _, err := holder.Exec(ctx, `LOCK TABLE service_areas IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	err = p.Migrate(ctx)
	if err == nil || !strings.Contains(err.Error(), "lock timeout") {
		t.Fatalf("Migrate err = %v, want a lock timeout", err)
	}
	want := migrateLockTimeout * migrateLockAttempts
	if took := time.Since(start); took < want || took > want+5*time.Second {
		t.Errorf("gave up after %v, want about %v (every attempt waited out)", took, want)
	}

	// Connections go back to the pool without the timeout set. pgxpool
	// doesn't say which one Migrate used, so check every idle one.
	conns := p.pool.AcquireAllIdle(ctx)
	if len(conns) == 0 {
		t.Fatal("no idle pool connection to check")
	}
	for _, c := range conns {
		var setting string
		err := c.QueryRow(ctx, `SHOW lock_timeout`).Scan(&setting)
		c.Release()
		if err != nil {
			t.Fatal(err)
		}
		if setting != "0" {
			t.Errorf("pool connection left with lock_timeout = %q", setting)
		}
	}
}

// TestMigrateRidesOutBriefLock checks a lock held for a few seconds (longer
// than one wait, shorter than all of them) only delays Migrate.
func TestMigrateRidesOutBriefLock(t *testing.T) {
	ctx := testContext(t)
	p, err := Connect(ctx, freshSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	holder, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Release the lock however the test ends, so p.Close doesn't wait on
	// the connection; the goroutine below normally does it first.
	t.Cleanup(func() { rollback(t, holder) })
	if _, err := holder.Exec(ctx, `LOCK TABLE service_areas IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(migrateLockTimeout + time.Second)
		rollback(t, holder)
	}()

	if err := p.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed behind a brief lock: %v", err)
	}
}

// TestUpdateServiceCoordinatesSkipsChangedInput checks a geocode made for a
// postcode that has since changed isn't stored against the new one.
func TestUpdateServiceCoordinatesSkipsChangedInput(t *testing.T) {
	ctx := testContext(t)
	p, err := Connect(ctx, freshSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	sa := models.ServiceArea{Slug: "moved", Name: "Moved", MSOURL: "https://example.com/m", Road: "M1", Direction: "both", Postcode: "AB1 2CD"}
	if err := p.UpsertServiceArea(ctx, sa); err != nil {
		t.Fatal(err)
	}
	listed, err := p.ListServicesMissingCoordinates(ctx)
	if err != nil || len(listed) != 1 {
		t.Fatalf("listed %v, %v", listed, err)
	}
	// A scrape changes the postcode before the backfill writes its result.
	sa.Postcode = "XY9 8ZW"
	if err := p.UpsertServiceArea(ctx, sa); err != nil {
		t.Fatal(err)
	}
	applied, err := p.UpdateServiceCoordinates(ctx, listed[0].Slug, listed[0].Postcode, listed[0].Address, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Error("reported the stale write as applied")
	}
	still, err := p.ListServicesMissingCoordinates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(still) != 1 {
		t.Error("coordinates for the old postcode were stored against the new one")
	}
}

// rollback ends a test's transaction with a deadline, so a database that
// stops replying can't hang cleanup; rolling back twice is fine.
func rollback(t *testing.T, tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		t.Errorf("rolling back: %v", err)
	}
}

// TestServiceSites stores OSM site matches, reads them back with the
// services, and checks a second sync replaces the first rather than adding
// to it.
func TestServiceSites(t *testing.T) {
	ctx := testContext(t)
	p, err := Connect(ctx, freshSchemaDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"two-sided", "unmapped"} {
		var id int64
		if err := p.pool.QueryRow(ctx, `
			INSERT INTO service_areas (slug, name, mso_url, road, direction, latitude, longitude)
			VALUES ($1, $1, 'https://example.com/'||$1, 'M4', 'both', 51.5, -2.1) RETURNING id
		`, slug).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO facilities (service_area_id) VALUES ($1)`, id); err != nil {
			t.Fatal(err)
		}
	}

	east := models.Site{OSMType: "way", OSMID: 2, Name: "East", Lat: 51.51, Lon: -2.15, Side: "eastbound", Confidence: "name",
		Outline: [][2]float64{{51.5, -2.1}, {51.6, -2.2}}}
	west := models.Site{OSMType: "way", OSMID: 1, Name: "West", Lat: 51.50, Lon: -2.16, Side: "westbound", Confidence: "name"}
	err = p.ReplaceServiceSites(ctx, map[string][]models.Site{
		"two-sided":     {east, west},
		"unmapped":      nil,
		"not-a-service": {west}, // skipped, not an error
	})
	if err != nil {
		t.Fatal(err)
	}

	sites := func() map[string][]models.Site {
		services, err := p.ListServices(ctx, ListServicesOptions{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]models.Site{}
		for _, sa := range services {
			out[sa.Slug] = sa.Sites
		}
		return out
	}
	got := sites()
	// Listed without outlines (nothing reads them yet).
	east.Outline = nil
	if want := []models.Site{west, east}; !reflect.DeepEqual(got["two-sided"], want) {
		t.Errorf("two-sided: got %+v\nwant %+v", got["two-sided"], want)
	}
	if got["unmapped"] != nil {
		t.Errorf("unmapped: got %+v, want no sites", got["unmapped"])
	}
	var outline string
	if err := p.pool.QueryRow(ctx, `SELECT outline::text FROM service_sites WHERE osm_id = 2`).Scan(&outline); err != nil || outline != "[[51.5, -2.1], [51.6, -2.2]]" {
		t.Errorf("stored outline = %q (%v)", outline, err)
	}

	if err := p.ReplaceServiceSites(ctx, map[string][]models.Site{"unmapped": {west}}); err != nil {
		t.Fatal(err)
	}
	got = sites()
	if len(got["two-sided"]) != 0 || len(got["unmapped"]) != 1 {
		t.Errorf("after a second sync: %+v, want only unmapped's one site", got)
	}
}
