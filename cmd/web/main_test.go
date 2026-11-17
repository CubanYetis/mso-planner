package main

import (
	"bytes"
	"io"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/BigRedS/mso-planner/internal/geo"
	"github.com/BigRedS/mso-planner/internal/models"
	"github.com/BigRedS/mso-planner/internal/planner"
)

// TestTemplateRenders guards the field references in index.html — a typo in
// the template fails at runtime, not at build time, without this.
func TestTemplateRenders(t *testing.T) {
	data := dashboardData{
		Services: []planner.RouteService{
			{ServiceArea: models.ServiceArea{Name: "Test Services"}, AlongMeters: 42000},
		},
		Route: routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}},
	}
	if err := templates.ExecuteTemplate(io.Discard, "index.html", data); err != nil {
		t.Fatalf("render with route: %v", err)
	}
	if err := templates.ExecuteTemplate(io.Discard, "index.html", dashboardData{}); err != nil {
		t.Fatalf("render without route: %v", err)
	}
}

func TestParsePreferences(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  planner.Preferences
	}{
		{"nothing set", "", planner.Preferences{}},
		{"form selects", "fuel=require&ev=prefer&dog=any", planner.Preferences{Fuel: planner.Require, EV: planner.Prefer}},
		{"dog walk", "dog=prefer", planner.Preferences{DogWalk: planner.Prefer}},
		{"old checkbox links mean require", "fuel=on&ev=1", planner.Preferences{Fuel: planner.Require, EV: planner.Require}},
		{"other values mean don't care", "fuel=yes&ev=0&dog=REQUIRE", planner.Preferences{}},
		{"detour ticked", "detour=on", planner.Preferences{Detour: true}},
		{"detour other values", "detour=off", planner.Preferences{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			if got := parsePreferences(q); got != tt.want {
				t.Errorf("parsePreferences(%q) = %+v, want %+v", tt.query, got, tt.want)
			}
		})
	}
}

// TestTemplateKeepsPreferences checks the form re-renders with the
// preferences that produced the results, so a second search keeps them.
func TestTemplateKeepsPreferences(t *testing.T) {
	var buf bytes.Buffer
	prefs := planner.Preferences{EV: planner.Require, DogWalk: planner.Prefer, Detour: true}
	if err := templates.ExecuteTemplate(&buf, "index.html", dashboardData{PrefControls: prefControls(prefs), Detour: prefs.Detour}); err != nil {
		t.Fatal(err)
	}

	// Round trip: read back which option each select has selected, and
	// parse that as if the form were submitted.
	selected := regexp.MustCompile(`(?s)<select id="pref-\w+" name="(\w+)">.*?(?:<option value="(\w+)" selected>|</select>)`)
	q := url.Values{}
	for _, m := range selected.FindAllStringSubmatch(buf.String(), -1) {
		if m[2] != "" {
			q.Set(m[1], m[2])
		}
	}
	// A ticked checkbox submits "on".
	if regexp.MustCompile(`<input id="detour" name="detour" type="checkbox" checked>`).MatchString(buf.String()) {
		q.Set("detour", "on")
	}
	if got := parsePreferences(q); got != prefs {
		t.Errorf("form re-submits as %+v, want %+v (selected: %v)", got, prefs, q)
	}
}

// TestTemplateShowsDetour checks on-route stops say so and off-route ones
// show the estimate.
func TestTemplateShowsDetour(t *testing.T) {
	var buf bytes.Buffer
	data := dashboardData{
		Services: []planner.RouteService{
			{ServiceArea: models.ServiceArea{Name: "On"}, OffRouteMeters: 300},
			{ServiceArea: models.ServiceArea{Name: "Off"}, OffRouteMeters: 2600},
		},
		Route: routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}},
	}
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<td>On route</td>", "<td>~5.2 km</td>"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
}

// TestTemplateShowsRankAndReasons checks the route table shows each
// stop's rank and its badges.
func TestTemplateShowsRankAndReasons(t *testing.T) {
	var buf bytes.Buffer
	data := dashboardData{
		Services: []planner.RouteService{{
			ServiceArea: models.ServiceArea{Name: "Test Services"},
			Rank:        3,
			Reasons:     []string{"EV charging", "Rated 4.0"},
		}},
		Route: routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}},
	}
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, want := range []string{"<td>#3</td>", `<span class="badge">EV charging</span>`, `<span class="badge">Rated 4.0</span>`} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %s", want)
		}
	}
}

// TestSelectServicesLimitKeepsBestRanked is a regression test: the limit used
// to keep the first stops along the route, not the best-ranked ones.
func TestSelectServicesLimitKeepsBestRanked(t *testing.T) {
	route := []geo.Point{{Lat: 52, Lon: -1}, {Lat: 52, Lon: 0}}
	listed := []models.ServiceArea{
		{Slug: "first", Latitude: 52.001, Longitude: -0.8, MSOrating: 2},
		{Slug: "middle", Latitude: 52.001, Longitude: -0.5, MSOrating: 5},
		{Slug: "last", Latitude: 52.001, Longitude: -0.2, MSOrating: 4},
	}
	got := selectServices(listed, route, planner.Preferences{}, 2)
	var slugs []string
	for _, s := range got {
		slugs = append(slugs, s.Slug)
	}
	if want := []string{"middle", "last"}; !reflect.DeepEqual(slugs, want) {
		t.Errorf("got %v, want %v (best two, in journey order)", slugs, want)
	}
}

// TestSelectServicesLimitAfterFilter is a regression test: without a route,
// the limit used to be applied (in SQL) before the dog-walk requirement, so
// a service without one could take the only slot and leave the table empty.
func TestSelectServicesLimitAfterFilter(t *testing.T) {
	listed := []models.ServiceArea{
		{Slug: "a-no-dog"},
		{Slug: "b-dog", Facilities: models.Facilities{DogFriendly: true}},
	}
	got := selectServices(listed, nil, planner.Preferences{DogWalk: planner.Require}, 1)
	if len(got) != 1 || got[0].Slug != "b-dog" {
		t.Errorf("got %+v, want just b-dog", got)
	}
}

// TestSelectServicesLimitAfterDetour checks an off-route stop can't take a
// limited slot when detours are off, however well it rates.
func TestSelectServicesLimitAfterDetour(t *testing.T) {
	route := []geo.Point{{Lat: 52, Lon: -1}, {Lat: 52, Lon: 0}}
	listed := []models.ServiceArea{
		{Slug: "off-route", Latitude: 52.03, Longitude: -0.5, MSOrating: 5}, // ~3 km off
		{Slug: "on-route", Latitude: 52.001, Longitude: -0.4, MSOrating: 1},
	}
	if got := selectServices(listed, route, planner.Preferences{}, 1); len(got) != 1 || got[0].Slug != "on-route" {
		t.Errorf("detour off: got %+v, want just on-route", got)
	}
	if got := selectServices(listed, route, planner.Preferences{Detour: true}, 1); len(got) != 1 || got[0].Slug != "off-route" {
		t.Errorf("detour on: got %+v, want just off-route (better rated)", got)
	}
}
