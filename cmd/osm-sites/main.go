// cmd/osm-sites finds where each service actually is, from OpenStreetMap,
// and stores the matches (see internal/osm). The scraper runs the same step
// at the end of a scrape; run this on its own to refresh just the sites:
//
//	MSO_DB_DSN="postgres://mso:password@localhost:5432/mso?sslmode=disable" \
//	MSO_CONTACT=you@example.com go run ./cmd/osm-sites
//
// OVERPASS_URL overrides the Overpass server.
package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/BigRedS/mso-planner/internal/db"
	"github.com/BigRedS/mso-planner/internal/geo"
	"github.com/BigRedS/mso-planner/internal/osm"
)

func main() {
	log.SetFlags(log.Ltime | log.Lshortfile)

	dsn := os.Getenv("MSO_DB_DSN")
	if dsn == "" {
		log.Fatal("MSO_DB_DSN environment variable is required")
	}
	// For the User-Agent: Overpass, like Nominatim, wants a contact.
	geoCfg, err := geo.ConfigFromEnv()
	if err != nil {
		log.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		log.Fatalf("Database connection failed: %v", err)
	}
	defer pool.Close()
	if err := pool.Migrate(ctx); err != nil {
		log.Fatalf("Migration failed: %v", err)
	}

	log.Println("Fetching service areas from OpenStreetMap (one query; can take a minute)...")
	report, err := osm.Sync(ctx, pool, osm.NewClient(osm.URLFromEnv(), geoCfg.UserAgent()))
	if err != nil {
		log.Fatalf("OSM sites: %v", err)
	}
	log.Println(report)
}
