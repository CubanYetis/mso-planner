package planner

import (
	"math"
	"reflect"
	"testing"

	"github.com/BigRedS/mso-planner/internal/geo"
	"github.com/BigRedS/mso-planner/internal/models"
)

// TestServicesNearRoute uses a due-west-to-east route along latitude 52 and
// expects services in that journey order regardless of input order.
func TestServicesNearRoute(t *testing.T) {
	route := []geo.Point{{Lat: 52, Lon: -1}, {Lat: 52, Lon: 0}}
	services := []models.ServiceArea{
		{Slug: "last", Latitude: 52.01, Longitude: -0.2},
		{Slug: "too-far", Latitude: 53, Longitude: -0.5},
		{Slug: "no-coords", Longitude: -0.4},
		{Slug: "first", Latitude: 52.01, Longitude: -0.8},
		{Slug: "middle", Latitude: 52.01, Longitude: -0.5},
	}
	got := ServicesNearRoute(services, route)
	var order []string
	for _, s := range got {
		order = append(order, s.Slug)
	}
	want := []string{"first", "middle", "last"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

func TestDirectionMatchesBearing(t *testing.T) {
	tests := []struct {
		name      string
		direction string
		bearing   float64
		want      bool
	}{
		{"northbound heading north", "northbound", 0, true},
		{"northbound on a bend", "northbound", 44, true},
		{"northbound heading east", "northbound", 90, false},
		{"northbound heading south", "northbound", 180, false},
		{"northbound just past midnight", "northbound", 316, true},
		{"southbound heading south", "southbound", 180, true},
		{"southbound heading north", "southbound", 0, false},
		{"eastbound heading east", "eastbound", 95, true},
		{"westbound heading east", "westbound", 90, false},
		{"both always matches", "both", 123, true},
		{"clockwise unfiltered for now", "clockwise", 123, true},
		{"anticlockwise unfiltered for now", "anticlockwise", 123, true},
		{"unrecognised direction is kept", "", 123, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := directionMatchesBearing(tt.direction, tt.bearing); got != tt.want {
				t.Errorf("directionMatchesBearing(%q, %.0f) = %v, want %v", tt.direction, tt.bearing, got, tt.want)
			}
		})
	}
}

// TestServicesNearRouteFiltersDirection drives a due-north route past a
// pair of services and expects only the northbound-facing one to survive.
func TestServicesNearRouteFiltersDirection(t *testing.T) {
	route := []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}
	services := []models.ServiceArea{
		{Slug: "northbound-side", Direction: "northbound", Latitude: 52.5, Longitude: -1.001},
		{Slug: "southbound-side", Direction: "southbound", Latitude: 52.5, Longitude: -1.002},
		{Slug: "online-both", Direction: "both", Latitude: 52.6, Longitude: -1.001},
	}
	got := ServicesNearRoute(services, route)
	var order []string
	for _, s := range got {
		order = append(order, s.Slug)
	}
	want := []string{"northbound-side", "online-both"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

// TestServicesNearRouteOffRoute checks how far off the route each service
// is recorded as, on a due-north route along longitude -1. At latitude 52.5
// a degree of longitude is about 67.7 km.
func TestServicesNearRouteOffRoute(t *testing.T) {
	route := []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}
	services := []models.ServiceArea{
		{Slug: "on-line", Latitude: 52.2, Longitude: -1},
		{Slug: "half-km", Latitude: 52.4, Longitude: -1.0074},
		{Slug: "three-km", Latitude: 52.6, Longitude: -1.0443},
	}
	want := map[string]float64{"on-line": 0, "half-km": 500, "three-km": 3000}
	got := ServicesNearRoute(services, route)
	if len(got) != len(services) {
		t.Fatalf("matched %d services, want %d", len(got), len(services))
	}
	for _, s := range got {
		if diff := math.Abs(s.OffRouteMeters - want[s.Slug]); diff > 20 {
			t.Errorf("%s: OffRouteMeters = %.0f, want %.0f", s.Slug, s.OffRouteMeters, want[s.Slug])
		}
	}
}

func TestDetourKM(t *testing.T) {
	s := RouteService{OffRouteMeters: 3000}
	if got := s.DetourKM(); got != 6 {
		t.Errorf("DetourKM = %v, want 6 (there and back)", got)
	}
}

// TestRouteBounds checks the box contains everything ServicesNearRoute
// could match: points up to the match distance from the route, in every
// direction, including at its most northerly point (where degrees of
// longitude are narrowest).
func TestRouteBounds(t *testing.T) {
	route := []geo.Point{{Lat: 52, Lon: -1}, {Lat: 52.5, Lon: -1.4}, {Lat: 53, Lon: -1}}
	b := RouteBounds(route)
	if b.MinLat >= 52 || b.MaxLat <= 53 || b.MinLon >= -1.4 || b.MaxLon <= -1 {
		t.Fatalf("box %+v doesn't contain the route", b)
	}
	near := routeMatchDistanceMeters - 100.0 // just inside the match distance
	for _, p := range route {
		for _, bearing := range []float64{0, 45, 90, 135, 180, 225, 270, 315} {
			lat, lon := offsetMeters(p.Lat, p.Lon, near, bearing)
			if lat < b.MinLat || lat > b.MaxLat || lon < b.MinLon || lon > b.MaxLon {
				t.Errorf("point %.0fm from %v at %v° (%.4f, %.4f) is outside %+v", near, p, bearing, lat, lon, b)
			}
		}
	}
	if (RouteBounds(nil) != models.Bounds{}) {
		t.Error("no route should give an empty box")
	}
}

// offsetMeters moves a point the given distance along a compass bearing
// (flat-earth approximation, fine over a few km).
func offsetMeters(lat, lon, meters, bearing float64) (float64, float64) {
	rad := degreesToRadians(bearing)
	dLat := meters * math.Cos(rad) / 111_320
	dLon := meters * math.Sin(rad) / (111_320 * math.Cos(degreesToRadians(lat)))
	return lat + dLat, lon + dLon
}
