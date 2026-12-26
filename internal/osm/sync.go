package osm

import (
	"context"
	"fmt"
	"strings"

	"github.com/BigRedS/mso-planner/internal/db"
	"github.com/BigRedS/mso-planner/internal/models"
)

// Report says how a sync went, for the log.
type Report struct {
	Features  int      // service areas OSM returned
	Services  int      // MSO services considered
	ByName    int      // matched by name
	ByNearby  int      // matched as the only site close by
	Unmatched []string // services left on MSO's point (unmapped or ambiguous)
}

// String is the report as one log line, plus the unmatched names.
func (r Report) String() string {
	s := fmt.Sprintf("OSM sites: %d mapped service areas; of %d services, %d matched by name, %d as the only site close by, %d unmatched (staying on MSO's point)",
		r.Features, r.Services, r.ByName, r.ByNearby, len(r.Unmatched))
	if len(r.Unmatched) > 0 {
		s += "\nUnmatched: " + strings.Join(r.Unmatched, "; ")
	}
	return s
}

// Sync fetches every mapped service area, matches each MSO service to its
// site(s) and replaces the stored matches. Services with no match keep
// using MSO's point.
func Sync(ctx context.Context, pool *db.Pool, client *Client) (Report, error) {
	features, err := client.Fetch(ctx)
	if err != nil {
		return Report{}, err
	}
	// Guard against an empty or truncated answer wiping good matches.
	if len(features) < 100 {
		return Report{}, fmt.Errorf("Overpass returned only %d service areas; keeping the stored matches", len(features))
	}
	services, err := pool.ListServices(ctx, db.ListServicesOptions{Limit: db.MaxListLimit})
	if err != nil {
		return Report{}, fmt.Errorf("listing services to match: %w", err)
	}

	r := Report{Features: len(features), Services: len(services)}
	sites := map[string][]models.Site{}
	for _, sa := range services {
		matched := Match(sa, features)
		switch {
		case len(matched) == 0:
			r.Unmatched = append(r.Unmatched, sa.Name)
		case matched[0].Confidence == "name":
			r.ByName++
		default:
			r.ByNearby++
		}
		sites[sa.Slug] = matched
	}
	if err := pool.ReplaceServiceSites(ctx, sites); err != nil {
		return Report{}, fmt.Errorf("storing site matches: %w", err)
	}
	return r, nil
}
