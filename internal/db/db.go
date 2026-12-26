// Package db handles all Postgres interaction for the MSO scraper.
// We use pgx directly (no ORM) — straightforward for this kind of pipeline.
package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/BigRedS/mso-planner/internal/models"
)

// Pool wraps a pgxpool connection pool with our application methods.
type Pool struct {
	pool *pgxpool.Pool
}

// Connect opens a connection pool to Postgres.
// dsn example: "postgres://mso:password@localhost:5432/mso?sslmode=disable"
func Connect(ctx context.Context, dsn string) (*Pool, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("opening pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		return nil, fmt.Errorf("pinging database: %w", err)
	}
	return &Pool{pool: pool}, nil
}

// Close releases the connection pool.
func (p *Pool) Close() {
	p.pool.Close()
}

// Ping checks that the database is reachable, for use by a health check.
func (p *Pool) Ping(ctx context.Context) error {
	return p.pool.Ping(ctx)
}

// migrateLockKey is an arbitrary constant identifying our schema migration
// to pg_advisory_lock. Any int64 works so long as nothing else in the
// database uses the same key for a different purpose.
const migrateLockKey = 7346_1001

// unlockTimeout bounds releasing the migration lock after Migrate finishes.
const unlockTimeout = 5 * time.Second

// Migrate creates the schema if it doesn't exist.
// We keep migrations inline here for simplicity; for a real project
// you'd use golang-migrate or similar.
//
// It runs on every start of every process, alongside whatever else is using
// the database, so it has to be safe against two things:
//
//   - Another Migrate. CREATE TABLE IF NOT EXISTS is not safe against another
//     session creating the same table at the same moment: one fails with a
//     duplicate-key error on Postgres's catalog (web and scraper starting
//     together on an empty database). So callers queue on an advisory lock,
//     and by the time each gets it the tables exist.
//
//   - Ordinary writes. Some statements lock a table even when they turn out
//     to be no-ops (ALTER TABLE ... ADD COLUMN IF NOT EXISTS takes an
//     AccessExclusive lock). Inside one transaction those locks pile up, and
//     Migrate holding one table while waiting for another deadlocks against
//     an insert whose foreign-key check needs them in the opposite order. So
//     each statement commits on its own, and Migrate never holds a table lock
//     while waiting for another.
//
// That's why the lock is session-level (pg_advisory_lock on one connection)
// rather than tied to a transaction.
func (p *Pool) Migrate(ctx context.Context) error {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection for migration: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrateLockKey); err != nil {
		return fmt.Errorf("taking migration lock: %w", err)
	}
	defer func() {
		// A session lock outlives errors and cancelled contexts, so unlock
		// with a fresh context (with a deadline, so a dead connection can't
		// hang us). If even that fails, close the connection rather than
		// return it to the pool still holding the lock: closing is what
		// releases it, and pgxpool discards closed connections.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
		defer cancel()
		if _, err := conn.Exec(cleanupCtx, "SELECT pg_advisory_unlock($1)", migrateLockKey); err != nil {
			conn.Conn().Close(cleanupCtx)
		}
	}()

	// Don't queue indefinitely behind other transactions for the table
	// locks schema changes take (even a no-op ADD COLUMN IF NOT EXISTS takes
	// one): give up on each wait after a short while and try again, a few
	// times, so a brief lock (a data load, say) is ridden out but a stuck
	// one fails. Set after taking the advisory lock, so waiting for another
	// migrator isn't cut short, and reset before the connection goes back
	// to the pool.
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET lock_timeout = '%dms'", migrateLockTimeout.Milliseconds())); err != nil {
		return fmt.Errorf("setting lock timeout: %w", err)
	}
	defer func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
		defer cancel()
		// Ignoring the error: if the connection is broken, the unlock
		// (deferred earlier, so run after this) closes it anyway.
		_, _ = conn.Exec(resetCtx, "RESET lock_timeout")
	}()

	for _, stmt := range schema {
		var err error
		for attempt := 1; attempt <= migrateLockAttempts; attempt++ {
			if _, err = conn.Exec(ctx, stmt); !isLockTimeout(err) {
				break
			}
		}
		if err != nil {
			return fmt.Errorf("applying schema: %w\n%s", err, stmt)
		}
	}
	return nil
}

// A schema statement waits up to migrateLockTimeout for its table lock, and
// is tried migrateLockAttempts times; see Migrate.
const (
	migrateLockTimeout  = 2 * time.Second
	migrateLockAttempts = 5
)

// isLockTimeout reports whether err is Postgres giving up on a lock wait
// (lock_timeout), rather than any other failure.
func isLockTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03" // lock_not_available
}

// schema is applied one statement at a time; see Migrate for why.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS service_areas (
    id              BIGSERIAL PRIMARY KEY,
    slug            TEXT        NOT NULL UNIQUE,
    name            TEXT        NOT NULL,
    mso_url         TEXT        NOT NULL,      -- attribution: always link back here
    road            TEXT        NOT NULL,
    direction       TEXT        NOT NULL DEFAULT 'both',
    location_raw    TEXT,                      -- original MSO location string
    postcode        TEXT,
    address         TEXT,
    latitude        DOUBLE PRECISION,
    longitude       DOUBLE PRECISION,
    operator        TEXT,
    mso_rating      REAL        DEFAULT 0,
    last_scraped_at TIMESTAMPTZ
);`,
	`-- Facilities are in a separate table for clean querying.
-- One row per service_area (1:1 relationship but kept separate for clarity).
CREATE TABLE IF NOT EXISTS facilities (
    service_area_id BIGINT PRIMARY KEY REFERENCES service_areas(id) ON DELETE CASCADE,

    -- Stored as text arrays for easy querying: WHERE 'Costa Coffee' = ANY(catering_brands)
    catering_brands     TEXT[]  DEFAULT '{}',
    fuel_brands         TEXT[]  DEFAULT '{}',
    forecourt_shops     TEXT[]  DEFAULT '{}',
    hotels              TEXT[]  DEFAULT '{}',

    has_showers         BOOLEAN DEFAULT FALSE,
    has_atm             BOOLEAN DEFAULT FALSE,
    has_play_area       BOOLEAN DEFAULT FALSE,
    has_lpg             BOOLEAN DEFAULT FALSE,
    hgv_access          BOOLEAN DEFAULT FALSE,
    ev_charging         BOOLEAN DEFAULT FALSE,
    ev_charger_info     TEXT,
    outdoor_space       BOOLEAN DEFAULT FALSE,
    outdoor_space_info  TEXT,
    dog_friendly        BOOLEAN DEFAULT FALSE,
    parking_info        TEXT
);`,
	`-- Road memberships: a service at a junction belongs to multiple roads.
-- The scraper primary-keys on the first road seen; this table captures all.
CREATE TABLE IF NOT EXISTS service_roads (
    service_area_id BIGINT  REFERENCES service_areas(id) ON DELETE CASCADE,
    road            TEXT    NOT NULL,
    PRIMARY KEY (service_area_id, road)
);`,
	`-- Sources table: ready for future enrichment (TripAdvisor, Google etc.)
CREATE TABLE IF NOT EXISTS service_sources (
    id              BIGSERIAL PRIMARY KEY,
    service_area_id BIGINT      REFERENCES service_areas(id) ON DELETE CASCADE,
    source          TEXT        NOT NULL,  -- 'mso', 'tripadvisor', 'google'
    external_id     TEXT,
    external_url    TEXT,
    rating          REAL,
    review_count    INTEGER,
    fetched_at      TIMESTAMPTZ
);`,
	`-- Geocoding results, so we hit Nominatim at most once per distinct query.
-- query is normalised (lower-cased, whitespace collapsed) by the geo package.
CREATE TABLE IF NOT EXISTS geocode_cache (
    query       TEXT             PRIMARY KEY,
    latitude    DOUBLE PRECISION NOT NULL,
    longitude   DOUBLE PRECISION NOT NULL,
    fetched_at  TIMESTAMPTZ      NOT NULL DEFAULT NOW()
);`,
	`-- Place searches from the web UI: every candidate Nominatim offered for a
-- query, as JSON, so the user can be shown the alternatives. Separate from
-- geocode_cache, which holds one answer per query for the scraper. query is
-- normalised the same way.
CREATE TABLE IF NOT EXISTS place_search_cache (
    query       TEXT        PRIMARY KEY,
    places      JSONB       NOT NULL,
    fetched_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);`,
	`CREATE INDEX IF NOT EXISTS idx_service_areas_road     ON service_areas(road);`,
	`CREATE INDEX IF NOT EXISTS idx_service_areas_operator ON service_areas(operator);`,
	`CREATE INDEX IF NOT EXISTS idx_service_areas_rating   ON service_areas(mso_rating);`,
	`ALTER TABLE service_areas ADD COLUMN IF NOT EXISTS latitude DOUBLE PRECISION;`,
	`ALTER TABLE service_areas ADD COLUMN IF NOT EXISTS longitude DOUBLE PRECISION;`,
	// How each site is reached, from MSO's infobox (see models.ServiceArea).
	`ALTER TABLE service_areas ADD COLUMN IF NOT EXISTS online BOOLEAN;`,
	`ALTER TABLE service_areas ADD COLUMN IF NOT EXISTS also_accessible_from TEXT[];`,
	`ALTER TABLE service_areas ADD COLUMN IF NOT EXISTS site_type TEXT;`,
	`ALTER TABLE service_areas ADD COLUMN IF NOT EXISTS mso_type TEXT;`,
	// Where each service actually is, from OpenStreetMap (internal/osm):
	// one row per mapped site, so two for a two-sided service.
	`CREATE TABLE IF NOT EXISTS service_sites (
    service_area_id INTEGER NOT NULL REFERENCES service_areas(id) ON DELETE CASCADE,
    osm_type        TEXT NOT NULL,
    osm_id          BIGINT NOT NULL,
    name            TEXT NOT NULL,
    latitude        DOUBLE PRECISION NOT NULL,
    longitude       DOUBLE PRECISION NOT NULL,
    side            TEXT NOT NULL DEFAULT '',
    confidence      TEXT NOT NULL,
    outline         JSONB,
    fetched_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (service_area_id, osm_type, osm_id)
);`,
	`CREATE INDEX IF NOT EXISTS idx_service_areas_latlon   ON service_areas(latitude, longitude);`,
	`CREATE INDEX IF NOT EXISTS idx_service_roads_road     ON service_roads(road);`,
}

// UpsertServiceArea inserts or updates a service area and its facilities.
// We upsert on slug so re-running the scraper updates existing records cleanly.
func (p *Pool) UpsertServiceArea(ctx context.Context, sa models.ServiceArea) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Upsert core service_areas row
	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO service_areas
			(slug, name, mso_url, road, direction, location_raw, postcode, address, latitude, longitude, operator, mso_rating,
			 online, also_accessible_from, site_type, mso_type, last_scraped_at)
		VALUES
			($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, NOW())
		ON CONFLICT (slug) DO UPDATE SET
			name            = EXCLUDED.name,
			mso_url         = EXCLUDED.mso_url,
			road            = EXCLUDED.road,
			direction       = EXCLUDED.direction,
			location_raw    = EXCLUDED.location_raw,
			postcode        = EXCLUDED.postcode,
			address         = EXCLUDED.address,
			latitude        = EXCLUDED.latitude,
			longitude       = EXCLUDED.longitude,
			operator        = EXCLUDED.operator,
			mso_rating      = EXCLUDED.mso_rating,
			online          = EXCLUDED.online,
			also_accessible_from = EXCLUDED.also_accessible_from,
			site_type       = EXCLUDED.site_type,
			mso_type        = EXCLUDED.mso_type,
			last_scraped_at = NOW()
		RETURNING id
	`,
		sa.Slug, sa.Name, sa.MSOURL, sa.Road, sa.Direction,
		sa.Location, sa.Postcode, sa.Address, sa.Latitude, sa.Longitude, sa.Operator, sa.MSOrating,
		sa.Online, sa.AlsoAccessibleFrom, sa.SiteType, sa.MSOType,
	).Scan(&id)
	if err != nil {
		return fmt.Errorf("upserting service area %s: %w", sa.Slug, err)
	}

	// Upsert facilities
	f := sa.Facilities
	_, err = tx.Exec(ctx, `
		INSERT INTO facilities
			(service_area_id, catering_brands, fuel_brands, forecourt_shops, hotels,
			 has_showers, has_atm, has_play_area, has_lpg, hgv_access,
			 ev_charging, ev_charger_info, outdoor_space, outdoor_space_info, dog_friendly)
		VALUES
			($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (service_area_id) DO UPDATE SET
			catering_brands    = EXCLUDED.catering_brands,
			fuel_brands        = EXCLUDED.fuel_brands,
			forecourt_shops    = EXCLUDED.forecourt_shops,
			hotels             = EXCLUDED.hotels,
			has_showers        = EXCLUDED.has_showers,
			has_atm            = EXCLUDED.has_atm,
			has_play_area      = EXCLUDED.has_play_area,
			has_lpg            = EXCLUDED.has_lpg,
			hgv_access         = EXCLUDED.hgv_access,
			ev_charging        = EXCLUDED.ev_charging,
			ev_charger_info    = EXCLUDED.ev_charger_info,
			outdoor_space      = EXCLUDED.outdoor_space,
			outdoor_space_info = EXCLUDED.outdoor_space_info,
			dog_friendly       = EXCLUDED.dog_friendly
	`,
		id,
		stringsToArray(f.CateringBrands),
		stringsToArray(f.FuelBrands),
		stringsToArray(f.ForecourtShops),
		stringsToArray(f.Hotels),
		f.HasShowers, f.HasATM, f.HasPlayArea, f.HasLPG, f.HGVAccess,
		f.EVCharging, f.EVChargerInfo,
		f.OutdoorSpace, f.OutdoorSpaceInfo, f.DogFriendly,
	)
	if err != nil {
		return fmt.Errorf("upserting facilities for %s: %w", sa.Slug, err)
	}

	// Record this road in service_roads (ignore conflict — may already exist)
	_, err = tx.Exec(ctx, `
		INSERT INTO service_roads (service_area_id, road)
		VALUES ($1, $2)
		ON CONFLICT DO NOTHING
	`, id, sa.Road)
	if err != nil {
		return fmt.Errorf("inserting service_road for %s: %w", sa.Slug, err)
	}

	return tx.Commit(ctx)
}

// UpdateServiceCoordinates stores geocoded coordinates for a service, but
// only if it still has none and its postcode and address are still the
// ones they were geocoded from. Either can have changed since the caller
// listed it (a scrape in the meantime may have stored MSO's own
// coordinates, or a new postcode), and then this result is stale. applied
// says whether the coordinates were stored.
func (p *Pool) UpdateServiceCoordinates(ctx context.Context, slug, postcode, address string, lat, lon float64) (applied bool, err error) {
	tag, err := p.pool.Exec(ctx, `
		UPDATE service_areas
		SET latitude = $1, longitude = $2
		WHERE slug = $3
		  AND (latitude IS NULL OR longitude IS NULL OR (latitude = 0 AND longitude = 0))
		  AND COALESCE(postcode, '') = $4
		  AND COALESCE(address, '') = $5
	`, lat, lon, slug, postcode, address)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ListServicesMissingCoordinates returns services with no usable coordinates
// (never geocoded, or geocoding failed at scrape time), for the backfill
// command. Only the fields geocoding needs are populated.
func (p *Pool) ListServicesMissingCoordinates(ctx context.Context) ([]models.ServiceArea, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT slug, COALESCE(postcode, ''), COALESCE(address, '')
		FROM service_areas
		WHERE latitude IS NULL OR longitude IS NULL OR (latitude = 0 AND longitude = 0)
		ORDER BY slug
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.ServiceArea
	for rows.Next() {
		var sa models.ServiceArea
		if err := rows.Scan(&sa.Slug, &sa.Postcode, &sa.Address); err != nil {
			return nil, err
		}
		out = append(out, sa)
	}
	return out, rows.Err()
}

// GetGeocode returns a cached geocoding result. ok is false on a cache miss.
func (p *Pool) GetGeocode(ctx context.Context, query string) (lat, lon float64, ok bool, err error) {
	err = p.pool.QueryRow(ctx,
		`SELECT latitude, longitude FROM geocode_cache WHERE query = $1`, query,
	).Scan(&lat, &lon)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	return lat, lon, true, nil
}

// PutGeocode stores a geocoding result, replacing any existing entry.
// GetPlaceSearch returns the cached places (as the JSON PutPlaceSearch was
// given) for a normalised query, and when they were fetched, so the caller
// can decide whether they're still fresh. ok is false on a miss.
func (p *Pool) GetPlaceSearch(ctx context.Context, query string) (places []byte, fetchedAt time.Time, ok bool, err error) {
	err = p.pool.QueryRow(ctx,
		`SELECT places, fetched_at FROM place_search_cache WHERE query = $1`, query,
	).Scan(&places, &fetchedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, err
	}
	return places, fetchedAt, true, nil
}

// PrunePlaceSearch deletes searches that found nothing and are older than
// missTTL, and all others older than hitTTL. Anyone can search, so without
// this the table would grow with every distinct query forever.
func (p *Pool) PrunePlaceSearch(ctx context.Context, hitTTL, missTTL time.Duration) error {
	_, err := p.pool.Exec(ctx, `
		DELETE FROM place_search_cache
		WHERE fetched_at < NOW() - make_interval(secs => $1)
		   OR (places = '[]'::jsonb AND fetched_at < NOW() - make_interval(secs => $2))
	`, hitTTL.Seconds(), missTTL.Seconds())
	return err
}

// PutPlaceSearch caches places, a JSON array, for a normalised query. The
// geo package owns the JSON's shape; this package only stores it.
func (p *Pool) PutPlaceSearch(ctx context.Context, query string, places []byte) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO place_search_cache (query, places, fetched_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (query) DO UPDATE SET
			places     = EXCLUDED.places,
			fetched_at = NOW()
	`, query, places)
	return err
}

func (p *Pool) PutGeocode(ctx context.Context, query string, lat, lon float64) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO geocode_cache (query, latitude, longitude, fetched_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (query) DO UPDATE SET
			latitude   = EXCLUDED.latitude,
			longitude  = EXCLUDED.longitude,
			fetched_at = NOW()
	`, query, lat, lon)
	return err
}

// Stats returns a quick summary of what's in the database — useful after a scrape run.
func (p *Pool) Stats(ctx context.Context) (total int, withFuel int, withEV int, err error) {
	err = p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM service_areas`).Scan(&total)
	if err != nil {
		return
	}
	err = p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM facilities WHERE array_length(fuel_brands, 1) > 0`).Scan(&withFuel)
	if err != nil {
		return
	}
	err = p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM facilities WHERE ev_charging = TRUE`).Scan(&withEV)
	return
}

// stringsToArray converts a Go string slice to a pgx-compatible array string.
// pgx handles []string directly when the column is TEXT[].
func stringsToArray(ss []string) interface{} {
	if len(ss) == 0 {
		return []string{}
	}
	// pgx v5 accepts []string directly for TEXT[] columns
	return ss
}

// QueryByRoad returns all service areas for a given road, ordered north/east first.
// This is a helper for testing/debugging; the main API will have richer queries.
func (p *Pool) QueryByRoad(ctx context.Context, road string) ([]models.ServiceArea, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT sa.slug, sa.name, sa.mso_url, sa.road, sa.direction,
		       sa.location_raw, sa.postcode, sa.operator, sa.mso_rating
		FROM service_areas sa
		WHERE sa.road = $1
		ORDER BY sa.name
	`, strings.ToUpper(road))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.ServiceArea
	for rows.Next() {
		var sa models.ServiceArea
		if err := rows.Scan(
			&sa.Slug, &sa.Name, &sa.MSOURL, &sa.Road, &sa.Direction,
			&sa.Location, &sa.Postcode, &sa.Operator, &sa.MSOrating,
		); err != nil {
			return nil, err
		}
		out = append(out, sa)
	}
	return out, rows.Err()
}

// ListServicesOptions are the optional filters for ListServices. Zero values
// mean "no filter"; Limit defaults to 200 and is capped at 1000.
// MaxListLimit caps ListServices. It's several times the number of service
// areas MSO lists across the UK, so a long route's surroundings never
// silently lose candidates to it.
const MaxListLimit = 5000

type ListServicesOptions struct {
	Road string
	// Near, if set, keeps only services with coordinates inside this box
	// (a route's surroundings; see planner.RouteBounds).
	Near *models.Bounds
	// Include lists services (by slug) to return whatever the other options
	// say: stops the traveller chose, which win over their filters.
	Include   []string
	Operators []string // matched as operatorNames does
	// AvoidOperators drops services run by any of Operators, instead of
	// keeping only those. Services with no operator are never dropped.
	AvoidOperators bool
	WithFuel       bool
	WithEV         bool
	Limit          int
}

// operatorNames is SQL that splits a service's operator field into its
// separate names. MSO often lists two, the site operator then a forecourt
// or partner, as "Roadchef  & BP Express"; each name is trimmed. Listing
// operators and filtering by them both use this, so they always agree.
const operatorNames = `SELECT btrim(name) AS name FROM unnest(string_to_array(sa.operator, '&')) AS name`

// Operators lists every operator name across all services (see
// operatorNames), sorted, for the operator filter.
func (p *Pool) Operators(ctx context.Context) ([]string, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT DISTINCT n.name
		FROM service_areas sa, LATERAL (`+operatorNames+`) n
		WHERE n.name <> ''
		ORDER BY n.name`)
	if err != nil {
		return nil, fmt.Errorf("listing operators: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ReplaceServiceSites replaces every stored OSM site match with sites (keyed
// by service slug), in one transaction so readers never see a half-done
// set. Slugs not in the database are skipped.
func (p *Pool) ReplaceServiceSites(ctx context.Context, sites map[string][]models.Site) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("starting site replacement: %w", err)
	}
	defer tx.Rollback(ctx) // no-op after Commit

	// One replacement at a time (the scraper and cmd/osm-sites could
	// overlap): otherwise both could delete, then both insert, leaving a
	// mix of two match sets. EXCLUSIVE still lets the web read meanwhile.
	if _, err := tx.Exec(ctx, `LOCK TABLE service_sites IN EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("locking service_sites: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM service_sites`); err != nil {
		return fmt.Errorf("clearing service_sites: %w", err)
	}
	for slug, list := range sites {
		for _, s := range list {
			outline, err := json.Marshal(s.Outline)
			if err != nil {
				return fmt.Errorf("encoding outline of %s/%d for %s: %w", s.OSMType, s.OSMID, slug, err)
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO service_sites (service_area_id, osm_type, osm_id, name, latitude, longitude, side, confidence, outline)
				SELECT id, $2, $3, $4, $5, $6, $7, $8, $9 FROM service_areas WHERE slug = $1
				ON CONFLICT DO NOTHING`,
				slug, s.OSMType, s.OSMID, s.Name, s.Lat, s.Lon, s.Side, s.Confidence, outline)
			if err != nil {
				return fmt.Errorf("storing site %s/%d for %s: %w", s.OSMType, s.OSMID, slug, err)
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing site replacement: %w", err)
	}
	return nil
}

// attachSites fills in each service's OSM sites, without outlines (nothing
// reads them yet; the planned faff measure will).
func (p *Pool) attachSites(ctx context.Context, services []models.ServiceArea) error {
	if len(services) == 0 {
		return nil
	}
	index := map[string]int{}
	var slugs []string
	for i, sa := range services {
		index[sa.Slug] = i
		slugs = append(slugs, sa.Slug)
	}
	rows, err := p.pool.Query(ctx, `
		SELECT sa.slug, ss.osm_type, ss.osm_id, ss.name, ss.latitude, ss.longitude, ss.side, ss.confidence
		FROM service_sites ss JOIN service_areas sa ON sa.id = ss.service_area_id
		WHERE sa.slug = ANY($1)
		ORDER BY sa.slug, ss.osm_type, ss.osm_id`, slugs)
	if err != nil {
		return fmt.Errorf("querying service_sites: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var slug string
		var s models.Site
		if err := rows.Scan(&slug, &s.OSMType, &s.OSMID, &s.Name, &s.Lat, &s.Lon, &s.Side, &s.Confidence); err != nil {
			return fmt.Errorf("reading a service_sites row: %w", err)
		}
		i := index[slug]
		services[i].Sites = append(services[i].Sites, s)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading service_sites: %w", err)
	}
	return nil
}

// ListServices returns services matching opts, ordered by name. A service
// with only one of latitude/longitude set is returned with both as 0, the same
// "no coordinates" marker as a service with neither.
func (p *Pool) ListServices(ctx context.Context, opts ListServicesOptions) ([]models.ServiceArea, error) {
	// Nullable text columns are COALESCEd to "" because the scan targets are
	// plain strings; the scraper never writes NULLs, but hand-maintained rows
	// can have them.
	query := `
		SELECT sa.slug, sa.name, sa.mso_url, sa.road, sa.direction,
		       COALESCE(sa.location_raw, ''), COALESCE(sa.postcode, ''), COALESCE(sa.address, ''),
		       CASE WHEN sa.latitude IS NULL OR sa.longitude IS NULL THEN 0 ELSE sa.latitude END,
		       CASE WHEN sa.latitude IS NULL OR sa.longitude IS NULL THEN 0 ELSE sa.longitude END, COALESCE(sa.operator, ''), sa.mso_rating,
		       COALESCE(sa.last_scraped_at::text, ''),
		       sa.online, COALESCE(sa.also_accessible_from, '{}'), COALESCE(sa.site_type, ''), COALESCE(sa.mso_type, ''),
		       f.catering_brands, f.fuel_brands, f.forecourt_shops, f.hotels,
		       f.has_showers, f.has_atm, f.has_play_area, f.has_lpg, f.hgv_access,
		       f.ev_charging, COALESCE(f.ev_charger_info, ''), f.outdoor_space,
		       COALESCE(f.outdoor_space_info, ''),
		       f.dog_friendly
		FROM service_areas sa
		JOIN facilities f ON f.service_area_id = sa.id
	`
	clauses := []string{"1=1"}
	args := []interface{}{}

	if opts.WithFuel {
		clauses = append(clauses, `array_length(f.fuel_brands, 1) > 0`)
	}
	if opts.WithEV {
		clauses = append(clauses, `f.ev_charging = TRUE`)
	}
	if opts.Near != nil {
		args = append(args, opts.Near.MinLat, opts.Near.MaxLat, opts.Near.MinLon, opts.Near.MaxLon)
		n := len(args)
		clauses = append(clauses, fmt.Sprintf("sa.latitude BETWEEN $%d AND $%d AND sa.longitude BETWEEN $%d AND $%d", n-3, n-2, n-1, n))
	}
	if opts.Road != "" {
		args = append(args, strings.ToUpper(opts.Road))
		// EXISTS rather than a join: a service on several roads would
		// otherwise come back once per road.
		clauses = append(clauses, fmt.Sprintf("EXISTS (SELECT 1 FROM service_roads sr WHERE sr.service_area_id = sa.id AND sr.road = $%d)", len(args)))
	}
	if len(opts.Operators) > 0 {
		var lower []string
		for _, o := range opts.Operators {
			lower = append(lower, strings.ToLower(strings.TrimSpace(o)))
		}
		args = append(args, lower)
		match := fmt.Sprintf("EXISTS (SELECT 1 FROM (%s) n WHERE lower(n.name) = ANY($%d))", operatorNames, len(args))
		if opts.AvoidOperators {
			match = "NOT " + match
		}
		clauses = append(clauses, match)
	}

	if opts.Limit <= 0 {
		opts.Limit = 200
	} else if opts.Limit > MaxListLimit {
		opts.Limit = MaxListLimit
	}
	where := strings.Join(clauses, " AND ")
	order := "sa.name"
	if len(opts.Include) > 0 {
		args = append(args, opts.Include)
		where = fmt.Sprintf("(%s) OR sa.slug = ANY($%d)", where, len(args))
		// Included services first, so the limit can never cut one.
		order = fmt.Sprintf("(sa.slug = ANY($%d)) DESC, sa.name", len(args))
	}
	args = append(args, opts.Limit)
	query += " WHERE " + where + fmt.Sprintf(" ORDER BY %s LIMIT $%d", order, len(args))

	rows, err := p.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.ServiceArea
	for rows.Next() {
		var sa models.ServiceArea
		if err := rows.Scan(
			&sa.Slug, &sa.Name, &sa.MSOURL, &sa.Road, &sa.Direction,
			&sa.Location, &sa.Postcode, &sa.Address, &sa.Latitude, &sa.Longitude, &sa.Operator, &sa.MSOrating,
			&sa.LastScrapedAt,
			&sa.Online, &sa.AlsoAccessibleFrom, &sa.SiteType, &sa.MSOType,
			&sa.Facilities.CateringBrands,
			&sa.Facilities.FuelBrands,
			&sa.Facilities.ForecourtShops,
			&sa.Facilities.Hotels,
			&sa.Facilities.HasShowers,
			&sa.Facilities.HasATM,
			&sa.Facilities.HasPlayArea,
			&sa.Facilities.HasLPG,
			&sa.Facilities.HGVAccess,
			&sa.Facilities.EVCharging,
			&sa.Facilities.EVChargerInfo,
			&sa.Facilities.OutdoorSpace,
			&sa.Facilities.OutdoorSpaceInfo,
			&sa.Facilities.DogFriendly,
		); err != nil {
			return nil, err
		}
		out = append(out, sa)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := p.attachSites(ctx, out); err != nil {
		return nil, fmt.Errorf("loading OSM sites: %w", err)
	}
	return out, nil
}

// Ensure pgx is used (suppress unused import if QueryByRoad isn't called yet)
var _ = pgx.Identifier{}
