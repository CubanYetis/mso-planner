// Package planner decides which services are useful on a planned route, and
// in what order.
//
// It is pure: callers fetch the services (from the database) and the route
// (from OSRM) and pass them in. Nothing here does I/O, so everything can be
// tested with plain values. Keep it that way: the web UI is one caller, and
// a CLI or saved profiles would be others.
package planner

import (
	"math"
	"sort"

	"github.com/BigRedS/mso-planner/internal/geo"
	"github.com/BigRedS/mso-planner/internal/models"
)

// RouteService is a ServiceArea plus where it falls on the planned route,
// so callers can show stops in journey order, and how it ranks for the
// traveller. AlongMeters and OffRouteMeters are 0 when no route was
// planned; Rank and Reasons are unset until Rank is called.
type RouteService struct {
	models.ServiceArea
	AlongMeters    float64
	OffRouteMeters float64 // straight-line distance from the route line
	// Lat and Lon are where the stop is for this route: the OSM site that
	// matched it (the traveller's side of a two-sided one), else MSO's point.
	Lat, Lon float64
	Rank     int      // 1 is the best stop on the route
	Reasons  []string // why it ranks where it does, for badges
}

// AlongKM is AlongMeters in kilometres, for display.
func (s RouteService) AlongKM() float64 {
	return s.AlongMeters / 1000
}

// OnRoute reports whether the service is close enough to the route line to
// count as on it: no meaningful detour to reach it.
func (s RouteService) OnRoute() bool {
	return s.OffRouteMeters <= onRouteMeters
}

// DetourKM is a crude guess at the extra distance to visit the service:
// straight there and straight back. Real roads are longer, so this is an
// underestimate; a real figure needs a route per stop, which waits for a
// self-hosted OSRM.
func (s RouteService) DetourKM() float64 {
	return 2 * s.OffRouteMeters / 1000
}

// routeMatchDistanceMeters is the widest a service can be from the route and
// still be considered at all, when the traveller accepts detours.
const routeMatchDistanceMeters = 5000

// onRouteMeters is how far from the route line a service can be and still
// count as on the route. It has to absorb both the service's own size (a
// big site's coordinates can sit hundreds of metres off the carriageway)
// and geocoding error, so it's generous; tune it against real routes.
const onRouteMeters = 1000

// location is one place a service might be met from the route.
type location struct {
	lat, lon  float64
	direction string // which way the traveller must be going to use it
}

// siteLocations lists a service's OSM sites as places to meet it.
//
// Which way each serves: MSO's direction, except that for a two-way
// service a site named for a side ("Westbound") serves only that way, so
// the traveller's own side is the one that matches the route. A one-way
// service keeps MSO's direction even if its site's name says otherwise:
// the two can disagree (OSM's "Northbound M2" is MSO's westbound
// Templepatrick, the road runs north-west), and a nearby match can be the
// site across the road.
func siteLocations(sa models.ServiceArea) []location {
	var out []location
	for _, s := range sa.Sites {
		dir := sa.Direction
		if s.Side != "" && !oneWay(sa.Direction) {
			dir = s.Side
		}
		out = append(out, location{s.Lat, s.Lon, dir})
	}
	return out
}

// oneWay reports whether MSO lists a service as serving one direction only.
func oneWay(direction string) bool {
	switch direction {
	case "northbound", "southbound", "eastbound", "westbound", "clockwise", "anticlockwise":
		return true
	}
	return false
}

// bestMatch is the location nearest the route among those usable in the
// direction of travel.
func bestMatch(locs []location, geometry []geo.Point) (best routeMatch, at location, found bool) {
	for _, l := range locs {
		m, ok := nearestOnRoute(l.lat, l.lon, l.direction, geometry)
		if ok && (!found || m.distMeters < best.distMeters) {
			best, at, found = m, l, true
		}
	}
	return best, at, found
}

// ServicesNearRoute returns the services within the matching distance of the
// route that serve the direction of travel, ordered by how far along the
// route their closest point falls. Each is matched at whichever of its locations
// fits best (its OSM sites, else MSO's point); services with neither can't
// be placed and are dropped.
func ServicesNearRoute(services []models.ServiceArea, geometry []geo.Point) []RouteService {
	var out []RouteService
	for _, sa := range services {
		best, at, found := bestMatch(siteLocations(sa), geometry)
		// MSO's point when no site fits: none matched, OSM maps only one
		// side of a two-way service and this is the other way, or the
		// only usable site is out of range (that side's carriageway is
		// met somewhere else on the route).
		if (!found || best.distMeters > routeMatchDistanceMeters) && (sa.Latitude != 0 || sa.Longitude != 0) {
			if m, l, ok := bestMatch([]location{{sa.Latitude, sa.Longitude, sa.Direction}}, geometry); ok && (!found || m.distMeters < best.distMeters) {
				best, at, found = m, l, true
			}
		}
		if !found || best.distMeters > routeMatchDistanceMeters {
			continue
		}
		out = append(out, RouteService{ServiceArea: sa, AlongMeters: best.alongMeters, OffRouteMeters: best.distMeters, Lat: at.lat, Lon: at.lon})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].AlongMeters < out[j].AlongMeters })
	return out
}

// RouteBounds is the box around the route that any service the route could
// match must lie in: the route's own extent, widened by the widest match
// distance. It lets the database hand over only nearby candidates, leaving
// ServicesNearRoute to decide properly.
//
// It's deliberately generous, not exact: degrees of longitude shrink away
// from the equator, so the padding uses the narrowest point (the most
// northerly or southerly latitude on the route).
func RouteBounds(geometry []geo.Point) models.Bounds {
	if len(geometry) == 0 {
		return models.Bounds{}
	}
	b := models.Bounds{MinLat: geometry[0].Lat, MaxLat: geometry[0].Lat, MinLon: geometry[0].Lon, MaxLon: geometry[0].Lon}
	for _, p := range geometry[1:] {
		b.MinLat = math.Min(b.MinLat, p.Lat)
		b.MaxLat = math.Max(b.MaxLat, p.Lat)
		b.MinLon = math.Min(b.MinLon, p.Lon)
		b.MaxLon = math.Max(b.MaxLon, p.Lon)
	}
	const metersPerDegreeLat = 111_320.0
	padLat := routeMatchDistanceMeters / metersPerDegreeLat
	widest := math.Max(math.Abs(b.MinLat), math.Abs(b.MaxLat))
	padLon := routeMatchDistanceMeters / (metersPerDegreeLat * math.Cos(degreesToRadians(widest)))
	b.MinLat -= padLat
	b.MaxLat += padLat
	b.MinLon -= padLon
	b.MaxLon += padLon
	return b
}

// directionConeHalfAngleDegrees is how far the route's heading may drift from
// a service's signed direction before we decide it serves the other
// carriageway. Motorways bend, so the cones are wide.
const directionConeHalfAngleDegrees = 45.0

// directionMatchesBearing reports whether a service signed for direction is
// useful when travelling on the given bearing. "both" (online and junction
// services) always matches, as do clockwise/anticlockwise: deciding those
// needs the ring road's centre and there are few of them, so they stay
// unfiltered for now.
func directionMatchesBearing(direction string, bearing float64) bool {
	var want float64
	switch direction {
	case "northbound":
		want = 0
	case "eastbound":
		want = 90
	case "southbound":
		want = 180
	case "westbound":
		want = 270
	default:
		return true
	}
	diff := math.Abs(math.Mod(bearing-want+540, 360) - 180)
	return diff <= directionConeHalfAngleDegrees
}
