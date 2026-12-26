package main

import (
	"bytes"
	"fmt"
	"html"
	"io"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/BigRedS/mso-planner/internal/geo"
	"github.com/BigRedS/mso-planner/internal/models"
	"github.com/BigRedS/mso-planner/internal/planner"
)

// TestTemplateRenders guards the field references in index.html — a typo in
// the template fails at runtime, not at build time, without this.
func TestTemplateRenders(t *testing.T) {
	data := pageData{
		Services: []planner.RouteService{
			{ServiceArea: models.ServiceArea{Name: "Test Services"}, AlongMeters: 42000},
		},
		Route: routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}},
	}
	if err := templates.ExecuteTemplate(io.Discard, "index.html", data); err != nil {
		t.Fatalf("render with route: %v", err)
	}
	if err := templates.ExecuteTemplate(io.Discard, "index.html", pageData{}); err != nil {
		t.Fatalf("render without route: %v", err)
	}
}

func TestParsePreferences(t *testing.T) {
	const d = defaultStopEvery // what a missing or unrecognised "every" means
	tests := []struct {
		name  string
		query string
		want  planner.Preferences
	}{
		{"nothing set", "", planner.Preferences{StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"form selects", "fuel=require&ev=prefer&dog=any", planner.Preferences{Fuel: planner.Require, EV: planner.Prefer, StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"dog walk", "dog=prefer", planner.Preferences{DogWalk: planner.Prefer, StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"old checkbox links mean require", "fuel=on&ev=1", planner.Preferences{Fuel: planner.Require, EV: planner.Require, StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"other values mean don't care", "fuel=yes&ev=0&dog=REQUIRE", planner.Preferences{StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"detour ticked", "detour=on", planner.Preferences{Detour: true, StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"detour other values", "detour=off", planner.Preferences{StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"stop every 90 minutes", "every=90", planner.Preferences{StopEvery: 90 * time.Minute, CateringOnly: true, MainRoadOnly: true}},
		{"stop every 3 hours", "every=180", planner.Preferences{StopEvery: 3 * time.Hour, CateringOnly: true, MainRoadOnly: true}},
		{"no schedule", "every=off", planner.Preferences{CateringOnly: true, MainRoadOnly: true}},
		{"interval not offered gets the default", "every=7", planner.Preferences{StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"junk interval gets the default", "every=soon", planner.Preferences{StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"petrol stations asked for", "petrol=on", planner.Preferences{StopEvery: d, MainRoadOnly: true}},
		{"petrol other values", "petrol=1", planner.Preferences{StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
		{"junction services asked for", "junction=on", planner.Preferences{StopEvery: d, CateringOnly: true}},
		{"junction other values", "junction=yes", planner.Preferences{StopEvery: d, CateringOnly: true, MainRoadOnly: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			if got := parsePreferences(q, testBrands); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parsePreferences(%q) = %+v, want %+v", tt.query, got, tt.want)
			}
		})
	}
}

// TestTemplateKeepsPreferences checks the form re-renders with the
// preferences that produced the results, so a second search keeps them.
func TestTemplateKeepsPreferences(t *testing.T) {
	for _, prefs := range []planner.Preferences{
		{EV: planner.Require, DogWalk: planner.Prefer, Detour: true, StopEvery: 90 * time.Minute, CateringOnly: true, MainRoadOnly: true},
		{Fuel: planner.Prefer, StopEvery: 0}, // schedule off, petrol stations and junction services included
	} {
		var buf bytes.Buffer
		data := pageData{
			PrefControls:  prefControls(prefs),
			Detour:        prefs.Detour,
			Petrol:        !prefs.CateringOnly,
			Junction:      !prefs.MainRoadOnly,
			StopEveryOpts: stopEveryOptions(prefs.StopEvery),
		}
		if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
			t.Fatal(err)
		}

		// Round trip: read back which option each select has selected, and
		// parse that as if the form were submitted.
		selected := regexp.MustCompile(`(?s)<select id="[\w-]+" name="(\w+)">.*?(?:<option value="(\w+)" selected>|</select>)`)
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
		if regexp.MustCompile(`<input id="petrol" name="petrol" type="checkbox" checked>`).MatchString(buf.String()) {
			q.Set("petrol", "on")
		}
		if regexp.MustCompile(`<input id="junction" name="junction" type="checkbox" checked>`).MatchString(buf.String()) {
			q.Set("junction", "on")
		}
		if got := parsePreferences(q, testBrands); !reflect.DeepEqual(got, prefs) {
			t.Errorf("form re-submits as %+v, want %+v (selected: %v)", got, prefs, q)
		}
	}
}

func TestFormatHM(t *testing.T) {
	tests := map[time.Duration]string{
		45 * time.Minute:             "45m",
		2 * time.Hour:                "2h",
		90 * time.Minute:             "1h30",
		2*time.Hour + 5*time.Minute:  "2h05",
		2*time.Hour + 59*time.Second: "2h01", // rounds to the minute
		0:                            "0m",
	}
	for d, want := range tests {
		if got := formatHM(d); got != want {
			t.Errorf("formatHM(%v) = %q, want %q", d, got, want)
		}
	}
}

// TestSelectServicesSchedule checks the itinerary is planned from every
// ranked stop, not just those the limit keeps, and that the stops it picks
// stay in the table even when they rank below the limit.
func TestSelectServicesSchedule(t *testing.T) {
	// 600 km due east in 6 h: 100 km/h. Every service is on the route.
	route := routeData{
		Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 52, Lon: 7.78}},
		Distance: 600_000,
		Duration: 6 * 3600,
	}
	lon := func(km float64) float64 { return -1 + km/600*8.78 }
	listed := []models.ServiceArea{
		{Slug: "best-early", Latitude: 52.001, Longitude: lon(50), MSOrating: 5},
		{Slug: "good-early", Latitude: 52.001, Longitude: lon(60), MSOrating: 4},
		{Slug: "only-at-2h", Latitude: 52.001, Longitude: lon(200), MSOrating: 1},
	}
	rows, itinerary, _ := selectServices(listed, route, planner.Preferences{StopEvery: 2 * time.Hour}, 1, nil)

	var stops []string
	for _, st := range itinerary {
		if st.Gap {
			stops = append(stops, "gap")
			continue
		}
		stops = append(stops, st.Service.Slug)
	}
	if want := []string{"only-at-2h", "gap"}; !reflect.DeepEqual(stops, want) {
		t.Errorf("itinerary = %v, want %v", stops, want)
	}

	var slugs []string
	for _, s := range rows {
		slugs = append(slugs, s.Slug)
	}
	if want := []string{"best-early", "only-at-2h"}; !reflect.DeepEqual(slugs, want) {
		t.Errorf("rows = %v, want %v (best-ranked, plus the scheduled stop)", slugs, want)
	}
}

// TestTemplateShowsItinerary checks the itinerary card shows numbered
// stops, gaps, and the short-trip message, and that table rows are marked.
func TestTemplateShowsItinerary(t *testing.T) {
	route := routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}, Duration: 5 * 3600}
	// 500 km in 5 h: 100 km/h, so the stop at 175 km is reached at 1h45.
	route.Distance, route.DistanceKM = 500_000, 500
	route.End = "Journey's End, Shire"
	chosen := planner.RouteService{ServiceArea: models.ServiceArea{Slug: "chosen", Name: "Chosen Services"}, AlongMeters: 175_000, Rank: 4, Reasons: []string{"Dog walk"}}
	itinerary := []planner.Stop{
		{Target: 2 * time.Hour, At: 105 * time.Minute, Service: chosen},
		{Target: 225 * time.Minute, At: 225 * time.Minute, Gap: true},
	}
	legs := planner.Legs(itinerary, route.Distance, route.Time())
	rows, numbers := numberStops(itinerary, legs)
	data := pageData{
		Route:       route,
		StopEvery:   2 * time.Hour,
		StopSlack:   30 * time.Minute,
		Itinerary:   rows,
		StopNumbers: numbers,
		Services:    []planner.RouteService{chosen},
		Arrival:     legs[len(legs)-1],
	}
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		// Every line is its own leg, plus how far along the route it is.
		`data-stop="1">Stop 1: 1h45</button>, 175 km · 35%`,
		"No suitable stop around 2h</strong>, 200 km · 75%",
		"Chosen Services</a>",
		"within 30m either side",
		`<td>#4 <span class="badge">Stop 1</span></td>`,
		"<strong>Destination: 3h15</strong>, 325 km · 100%<br>Journey&#39;s End, Shire</li>",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %s", want)
		}
	}

	// A route too short to need a stop says so rather than showing nothing.
	buf.Reset()
	data.Itinerary, data.StopNumbers = nil, nil
	data.Route.Duration = 90 * 60
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "No stops needed: the whole drive is about 1h30.") {
		t.Error("missing short-trip message")
	}
	if strings.Contains(buf.String(), "Destination:") {
		t.Error("destination entry shown with no stops to follow")
	}

	// No schedule wanted: the card still shows the route, and says so.
	buf.Reset()
	data.StopEvery = 0
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "No stop schedule") || strings.Contains(buf.String(), `<ul class="itinerary">`) {
		t.Error("with no schedule wanted, want the no-schedule note and no stop list")
	}
}

// TestTemplateShowsDetour checks on-route stops say so and off-route ones
// show the estimate.
func TestTemplateShowsDetour(t *testing.T) {
	var buf bytes.Buffer
	data := pageData{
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
	data := pageData{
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
	got, _, _ := selectServices(listed, routeData{Geometry: route}, planner.Preferences{}, 2, nil)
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
	got, _, _ := selectServices(listed, routeData{}, planner.Preferences{DogWalk: planner.Require}, 1, nil)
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
	if got, _, _ := selectServices(listed, routeData{Geometry: route}, planner.Preferences{}, 1, nil); len(got) != 1 || got[0].Slug != "on-route" {
		t.Errorf("detour off: got %+v, want just on-route", got)
	}
	if got, _, _ := selectServices(listed, routeData{Geometry: route}, planner.Preferences{Detour: true}, 1, nil); len(got) != 1 || got[0].Slug != "off-route" {
		t.Errorf("detour on: got %+v, want just off-route (better rated)", got)
	}
}

func TestOptionsSet(t *testing.T) {
	defaults := searchFilters{Limit: defaultLimit}
	if got := optionsSet(planner.Preferences{StopEvery: 2 * time.Hour, CateringOnly: true, MainRoadOnly: true}, defaults); got != nil {
		t.Errorf("defaults: got %q, want nothing", got)
	}
	prefs := planner.Preferences{EV: planner.Require, DogWalk: planner.Prefer, Detour: true, Brands: parseBrands([]string{"Starbucks", "LEON"}, testBrands)}
	// petrol stations included, so listed
	filters := searchFilters{Road: "M1", Operators: []string{"Moto", "Roadchef"}, Limit: 50}
	want := []string{"EV charging must have", "Dog walk nice to have", "detours", "petrol stations", "junction services", "road M1", "Starbucks or LEON", "only Moto or Roadchef", "limit 50"}
	if got := optionsSet(prefs, filters); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	filters.AvoidOperators = true
	if got := optionsSet(planner.Preferences{CateringOnly: true, MainRoadOnly: true}, filters); !reflect.DeepEqual(got, []string{"road M1", "avoid Moto or Roadchef", "limit 50"}) {
		t.Errorf("avoiding: got %q", got)
	}
}

func TestMapPoints(t *testing.T) {
	stop := planner.RouteService{
		ServiceArea:    models.ServiceArea{Slug: "stop", Name: "Stop Services", Latitude: 52.5, Longitude: -1},
		AlongMeters:    89000,
		Rank:           2,
		OffRouteMeters: 100,
		// Where the route met it (its OSM site), not MSO's point: the
		// marker goes here.
		Lat: 52.501, Lon: -1.002,
	}
	other := planner.RouteService{
		ServiceArea:    models.ServiceArea{Slug: "other", Name: "Other Services", Latitude: 52.6, Longitude: -1.04},
		AlongMeters:    100000,
		Rank:           1,
		OffRouteMeters: 2700,
		Lat:            52.6, Lon: -1.04,
	}
	itinerary := []planner.Stop{{At: 67 * time.Minute, Service: stop}}
	got := mapPoints([]planner.RouteService{stop, other}, map[string]int{"stop": 1}, itinerary)
	want := []mapPoint{
		{Lat: 52.501, Lon: -1.002, Name: "Stop Services", Stop: 1, Label: "Stop 1 · 1h07 · 89 km · on route"},
		{Lat: 52.6, Lon: -1.04, Name: "Other Services", Label: "Rank #1 · 100 km · ~5.4 km detour"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// TestMapScriptEscapesNames checks scraped text reaches the map's script
// as a JSON string, not as markup or code: a name containing </script>
// must not end the script element.
func TestMapScriptEscapesNames(t *testing.T) {
	hostile := `Evil</script><script>alert(1)</script>`
	data := pageData{
		Route:     routeData{Start: hostile, Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}},
		MapPoints: []mapPoint{{Lat: 52.5, Lon: -1, Name: hostile}},
	}
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	if strings.Contains(page, "<script>alert(1)") {
		t.Fatal("hostile name was written into the page unescaped")
	}
	for _, want := range []string{
		`const routeGeometry = [{"lat":52,"lon":-1},{"lat":53,"lon":-1}];`,
		`"name":"Evil\u003c/script\u003e`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestPickRoundTrip(t *testing.T) {
	p := geo.Place{Label: "Donington Park, Castle Donington, Leicestershire", Lat: 52.8306, Lon: -1.3756}
	v := formatPick(p)
	got, ok := parsePick(v, p.Label)
	if !ok || got != p {
		t.Fatalf("parsePick(%q) = %+v, %v; want %+v, true", v, got, ok, p)
	}
	if _, ok := parsePick(v, "Donington"); ok {
		t.Error("pick used after the box was edited")
	}
}

func TestParsePickRejectsJunk(t *testing.T) {
	for _, v := range []string{"", "52,-1", "x,-1,Here", "52,y,Here", "91,-1,Here", "52,181,Here", "NaN,-1,Here", "52,NaN,Here", "Inf,-1,Here"} {
		if _, ok := parsePick(v, "Here"); ok {
			t.Errorf("parsePick(%q) accepted", v)
		}
	}
}

func TestAltLinks(t *testing.T) {
	query := url.Values{"start": {"donnington park"}, "end": {"leeds"}, "every": {"90"}, "dog": {"require"}}
	from := endpoint{
		Place:        geo.Place{Label: "Donnington Park, Chichester, West Sussex", Lat: 50.82, Lon: -0.8},
		Alternatives: []geo.Place{{Label: "Donnington Park, Donnington, West Berkshire", Lat: 51.41, Lon: -1.33}},
	}
	to := endpoint{Place: geo.Place{Label: "Leeds, West Yorkshire", Lat: 53.8, Lon: -1.55}}
	filters := searchFilters{
		Start: from.Place.Label, StartPick: formatPick(from.Place),
		End: to.Place.Label, EndPick: formatPick(to.Place),
	}
	fromAlts, toAlts := altLinks(query, filters, from, to)
	if len(fromAlts) != 1 || toAlts != nil {
		t.Fatalf("got %d from and %d to links, want 1 and 0", len(fromAlts), len(toAlts))
	}

	u, err := url.Parse(fromAlts[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	// Following the link must plan with the alternative and the same
	// destination, without searching either again, and keep other options.
	if p, ok := parsePick(q.Get("start_pick"), q.Get("start")); !ok || p != from.Alternatives[0] {
		t.Errorf("start: got %q / %q, want the alternative pinned", q.Get("start"), q.Get("start_pick"))
	}
	if p, ok := parsePick(q.Get("end_pick"), q.Get("end")); !ok || p != to.Place {
		t.Errorf("end: got %q / %q, want the resolved destination pinned", q.Get("end"), q.Get("end_pick"))
	}
	if q.Get("every") != "90" || q.Get("dog") != "require" {
		t.Errorf("other options lost: %v", q)
	}
	if got := parsePreferences(q, testBrands); got.StopEvery != 90*time.Minute || got.DogWalk != planner.Require {
		t.Errorf("preferences from link = %+v", got)
	}
}

// TestTemplateShowsPlacesAndAlternatives checks the matched places and the
// alternatives are shown, and that the form carries the picks forward.
func TestTemplateShowsPlacesAndAlternatives(t *testing.T) {
	data := pageData{
		Filters: searchFilters{Start: "Here, Shire", StartPick: "52.000000,-1.000000,Here, Shire"},
		From:    endpoint{Place: geo.Place{Label: "Here, Shire"}},
		To:      endpoint{Place: geo.Place{Label: "There, Shire"}},
		Route:   routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}},
		ToAlts:  []altLink{{Label: "There, Elsewhere", URL: "/?end=There%2C+Elsewhere"}, {Label: "Thereabouts", URL: "/?end=Thereabouts"}},
	}
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	alts := page
	if i := strings.Index(page, "Not this?"); i >= 0 {
		alts = page[i:min(i+300, len(page))]
	}
	for _, want := range []string{
		"From <strong>Here, Shire</strong>",
		"To <strong>There, Shire</strong>",
		`<a href="/?end=There%2C&#43;Elsewhere">There, Elsewhere</a> · <a href="/?end=Thereabouts">Thereabouts</a>`,
		`<input type="hidden" name="start_pick" value="52.000000,-1.000000,Here, Shire">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %s\nalternatives rendered as: %s", want, alts)
		}
	}
	if strings.Contains(page, `name="end_pick"`) {
		t.Error("end_pick written with no pick")
	}
	if strings.Count(page, "Not this?") != 1 {
		t.Errorf("want exactly one 'Not this?' (only To has alternatives)")
	}
}

func TestParseFiltersOperators(t *testing.T) {
	r := httptest.NewRequest("GET", "/?operator=Moto&operator=+Roadchef+&operator=", nil)
	if got, want := parseFilters(r).Operators, []string{"Moto", "Roadchef"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := parseFilters(httptest.NewRequest("GET", "/", nil)).Operators; got != nil {
		t.Errorf("no operator: got %q, want nil", got)
	}
}

func TestOperatorOptions(t *testing.T) {
	got := operatorOptions([]string{"Moto", "Roadchef", "Welcome Break"}, []string{"roadchef", "Old Name"})
	want := []option{
		{Value: "Moto", Label: "Moto"},
		{Value: "Roadchef", Label: "Roadchef", Selected: true}, // case-insensitive
		{Value: "Welcome Break", Label: "Welcome Break"},
		{Value: "Old Name", Label: "Old Name", Selected: true}, // unknown, kept
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// TestTemplateKeepsOperators checks the ticked operators re-submit as the
// same filter, and that the Road box is gone.
func TestTemplateKeepsOperators(t *testing.T) {
	selected := []string{"Moto", "Welcome Break"}
	data := pageData{
		Filters:      searchFilters{Operators: selected},
		OperatorOpts: operatorOptions([]string{"Moto", "Roadchef", "Welcome Break"}, selected),
	}
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	page := buf.String()

	ticked := regexp.MustCompile(`<input type="checkbox" name="operator" value="([^"]+)" checked>`)
	q := url.Values{}
	for _, m := range ticked.FindAllStringSubmatch(page, -1) {
		q.Add("operator", html.UnescapeString(m[1]))
	}
	r := httptest.NewRequest("GET", "/?"+q.Encode(), nil)
	if got := parseFilters(r).Operators; !reflect.DeepEqual(got, selected) {
		t.Errorf("form re-submits operators %q, want %q", got, selected)
	}
	if !strings.Contains(page, "<summary>Moto, Welcome Break</summary>") {
		t.Error("dropdown heading doesn't list the chosen operators")
	}
	if strings.Contains(page, `name="road"`) {
		t.Error("the Road box should be gone")
	}
}

func TestParseBrands(t *testing.T) {
	got := brandNames(parseBrands([]string{"starbucks", "LEON", "Starbucks", "Not A Brand", " greggs "}, testBrands))
	if want := []string{"Starbucks", "LEON", "Greggs"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q (canonical names, once each, unknown dropped)", got, want)
	}
}

func TestParseFiltersOperatorMode(t *testing.T) {
	for query, wantAvoid := range map[string]bool{
		"/":                                  true, // avoiding is the default
		"/?operator=Roadchef":                true,
		"/?operator=Moto&operator_mode=only": false,
		"/?operator_mode=avoid":              true,
		"/?operator_mode=junk":               true,
	} {
		if got := parseFilters(httptest.NewRequest("GET", query, nil)).AvoidOperators; got != wantAvoid {
			t.Errorf("%s: AvoidOperators = %v, want %v", query, got, wantAvoid)
		}
	}
}

func TestBrandGroups(t *testing.T) {
	groups := brandGroups(testBrands, parseBrands([]string{"LEON"}, testBrands))
	if len(groups) != 2 || groups[0].Name != "Coffee" || groups[1].Name != "Food" {
		t.Fatalf("groups = %+v, want Coffee then Food", groups)
	}
	n, ticked := 0, []string{}
	for _, g := range groups {
		for _, o := range g.Options {
			n++
			if o.Selected {
				ticked = append(ticked, o.Value)
			}
		}
	}
	if n != len(testBrands) || !reflect.DeepEqual(ticked, []string{"LEON"}) {
		t.Errorf("%d options (want %d), ticked %q (want LEON)", n, len(testBrands), ticked)
	}
}

// TestTemplateKeepsBrandsAndOperatorMode checks ticked brands and the
// Avoid/Only switch re-submit as they were, and the limit box is gone.
func TestTemplateKeepsBrandsAndOperatorMode(t *testing.T) {
	for _, avoid := range []bool{true, false} {
		brands := []string{"Starbucks", "LEON"}
		filters := searchFilters{Operators: []string{"Roadchef"}, AvoidOperators: avoid}
		data := pageData{
			Filters:      filters,
			OperatorOpts: operatorOptions([]string{"Moto", "Roadchef"}, filters.Operators),
			BrandGroups:  brandGroups(testBrands, parseBrands(brands, testBrands)),
			Brands:       brands,
		}
		var buf bytes.Buffer
		if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
			t.Fatal(err)
		}
		page := buf.String()

		q := url.Values{}
		for _, m := range regexp.MustCompile(`<input type="checkbox" name="(brand|operator)" value="([^"]+)" checked>`).FindAllStringSubmatch(page, -1) {
			q.Add(m[1], html.UnescapeString(m[2]))
		}
		if m := regexp.MustCompile(`(?s)<select name="operator_mode"[^>]*>.*?<option value="(\w+)" selected>`).FindStringSubmatch(page); m != nil {
			q.Set("operator_mode", m[1])
		}
		r := httptest.NewRequest("GET", "/?"+q.Encode(), nil)
		if got := brandNames(parsePreferences(r.URL.Query(), testBrands).Brands); !reflect.DeepEqual(got, brands) {
			t.Errorf("brands re-submit as %q, want %q", got, brands)
		}
		if got := parseFilters(r); got.AvoidOperators != avoid || !reflect.DeepEqual(got.Operators, filters.Operators) {
			t.Errorf("avoid=%v: re-submits as avoid=%v operators %q", avoid, got.AvoidOperators, got.Operators)
		}
		if !strings.Contains(page, "<summary>Starbucks or LEON</summary>") {
			t.Error("brand dropdown heading doesn't list the chosen brands")
		}
		if strings.Contains(page, `name="limit"`) {
			t.Error("the Services listed box should be gone")
		}
	}
}

// TestOptionsOrder pins the Options layout: facility selects, then Food &
// coffee (with its any-not-all note), then Operator on its own row with its
// Avoid/Only switch, then the detour checkbox last.
func TestOptionsOrder(t *testing.T) {
	var buf bytes.Buffer
	data := pageData{PrefControls: prefControls(planner.Preferences{}), BrandGroups: brandGroups(testBrands, nil)}
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	order := []string{
		`name="dog"`,
		`<label>Food &amp; coffee</label>`,
		"any of the ticked brands, not all of them",
		`<label>Operator</label>`,
		`name="operator_mode"`,
		`name="detour"`,
	}
	last := -1
	for _, s := range order {
		i := strings.Index(page, s)
		if i < 0 {
			t.Fatalf("missing %s", s)
		}
		if i < last {
			t.Errorf("%s is out of order", s)
		}
		last = i
	}
}

// TestTemplateCarriesHiddenFilters checks road= and limit=, which have no
// visible controls any more, survive the next search when a link set them,
// and aren't added when it didn't.
func TestTemplateCarriesHiddenFilters(t *testing.T) {
	render := func(f searchFilters) string {
		var buf bytes.Buffer
		if err := templates.ExecuteTemplate(&buf, "index.html", pageData{Filters: f, DefaultLimit: defaultLimit}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}

	page := render(searchFilters{Road: "M1", Limit: 10})
	q := url.Values{}
	for _, m := range regexp.MustCompile(`<input type="hidden" name="(road|limit)" value="([^"]*)">`).FindAllStringSubmatch(page, -1) {
		q.Set(m[1], m[2])
	}
	got := parseFilters(httptest.NewRequest("GET", "/?"+q.Encode(), nil))
	if got.Road != "M1" || got.Limit != 10 {
		t.Errorf("re-submits as road=%q limit=%d, want M1 and 10", got.Road, got.Limit)
	}

	page = render(searchFilters{Limit: defaultLimit})
	if strings.Contains(page, `name="road"`) || strings.Contains(page, `name="limit"`) {
		t.Error("hidden road/limit written when neither was set")
	}
}

// TestTemplateOffersAlternativesWhenRoutingFails is a regression test: if
// the best match for an end can't be routed to, its alternatives used to
// vanish along with the itinerary, leaving no way to pick a better one.
func TestTemplateOffersAlternativesWhenRoutingFails(t *testing.T) {
	data := pageData{
		From:       endpoint{Place: geo.Place{Label: "Island Place, Scilly"}},
		To:         endpoint{Place: geo.Place{Label: "Leeds, West Yorkshire"}},
		FromAlts:   []altLink{{Label: "Island Place, Mainland", URL: "/?start=Island+Place%2C+Mainland"}},
		RouteError: "route error: no route found",
	}
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	for _, want := range []string{"route error: no route found", "From <strong>Island Place, Scilly</strong>", ">Island Place, Mainland</a>"} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %s", want)
		}
	}

	// With nothing else to offer, the error stands alone.
	buf.Reset()
	data.FromAlts = nil
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), `class="ends-retry"`) {
		t.Error("ends shown under a routing error with no alternatives to offer")
	}
}

// testBrands is the brand list the tests read forms with, built once as the
// server builds it at startup.
var testBrands = planner.DefaultBrands()

func TestReadOnly(t *testing.T) {
	for v, want := range map[string]bool{
		"": false, "0": false, "false": false, "no": false, "ture": false,
		"1": true, "true": true, "TRUE": true, " yes ": true,
	} {
		if got := readOnly(v); got != want {
			t.Errorf("readOnly(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestRobotsTxt(t *testing.T) {
	rec := httptest.NewRecorder()
	robotsTxt(rec, httptest.NewRequest("GET", "/robots.txt", nil))
	if got := rec.Body.String(); got != "User-agent: *\nDisallow: /\n" {
		t.Errorf("robots.txt = %q", got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
}

// TestPageCreditsSourcesAndTurnsAwayCrawlers checks every page, with or
// without a route, carries the attribution the data sources ask for and
// the robots tag.
func TestPageCreditsSourcesAndTurnsAwayCrawlers(t *testing.T) {
	for name, data := range map[string]pageData{
		"no route":   {},
		"with route": {Route: routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}}},
	} {
		var buf bytes.Buffer
		if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			`<meta name="robots" content="noindex, nofollow">`,
			`href="https://motorwayservices.uk">Motorway Services Online</a>`,
			`href="https://nominatim.org">Nominatim</a>`,
			`href="https://project-osrm.org">OSRM</a>`,
			`OpenStreetMap contributors</a>`,
		} {
			if !strings.Contains(buf.String(), want) {
				t.Errorf("%s: missing %s", name, want)
			}
		}
	}
}

func TestPinsFromQuery(t *testing.T) {
	journey := pinsFor(geo.Place{Label: "A", Lat: 52, Lon: -1}, geo.Place{Label: "B", Lat: 53, Lon: -1})
	q := url.Values{"pins_for": {journey}, "pin": {"", "Woodall", " ", "Tibshelf", "Woodall"}}
	if got, want := pinsFromQuery(q, journey), []string{"Woodall", "Tibshelf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("same journey: got %q, want %q (blanks and repeats dropped)", got, want)
	}
	other := pinsFor(geo.Place{Label: "A", Lat: 52, Lon: -1}, geo.Place{Label: "C", Lat: 51, Lon: 0})
	if got := pinsFromQuery(q, other); got != nil {
		t.Errorf("different journey: got %q, want none", got)
	}
	if got := pinsFromQuery(url.Values{"pin": {"Woodall"}}, journey); got != nil {
		t.Errorf("no pins_for: got %q, want none", got)
	}
}

// TestSelectServicesPins checks chosen stops are planned around even when
// the filters drop them, are listed in the table, and that one not on the
// route comes back as dropped, by name.
func TestSelectServicesPins(t *testing.T) {
	// 600 km due east in 6 h: 100 km/h, all services on the route.
	route := routeData{
		Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 52, Lon: 7.78}},
		Distance: 600_000,
		Duration: 6 * 3600,
	}
	lon := func(km float64) float64 { return -1 + km/600*8.78 }
	cafe := models.Facilities{CateringBrands: []string{"Costa Coffee"}}
	listed := []models.ServiceArea{
		{Slug: "petrol-only", Name: "Petrol Only", Latitude: 52.001, Longitude: lon(100)}, // no catering
		{Slug: "two-hours", Name: "Two Hours", Latitude: 52.001, Longitude: lon(200), Facilities: cafe},
		{Slug: "three-hours", Name: "Three Hours", Latitude: 52.001, Longitude: lon(300), Facilities: cafe},
		{Slug: "far-away", Name: "Far Away", Latitude: 55, Longitude: -3},
	}
	prefs := planner.Preferences{StopEvery: 2 * time.Hour, CateringOnly: true}
	rows, itinerary, dropped := selectServices(listed, route, prefs, 200, []string{"petrol-only", "far-away"})

	var plan []string
	for _, st := range itinerary {
		if st.Gap {
			plan = append(plan, "gap")
			continue
		}
		plan = append(plan, fmt.Sprintf("%s pinned=%v", st.Service.Slug, st.Pinned))
	}
	// Pinned 1h in, so the next target is 3h; then 5h has nothing (and 6h,
	// the destination, is outside its window), so a gap.
	if want := []string{"petrol-only pinned=true", "three-hours pinned=false", "gap"}; !reflect.DeepEqual(plan, want) {
		t.Errorf("itinerary = %q, want %q", plan, want)
	}
	var slugs []string
	for _, r := range rows {
		slugs = append(slugs, r.Slug)
	}
	if want := []string{"petrol-only", "two-hours", "three-hours"}; !reflect.DeepEqual(slugs, want) {
		t.Errorf("rows = %q, want %q (the pin listed despite the filter)", slugs, want)
	}
	if !reflect.DeepEqual(dropped, []string{"Far Away"}) {
		t.Errorf("dropped = %q, want [Far Away]", dropped)
	}
}

// TestTemplateStopPicks checks each stop's dropdown, and that submitting
// the form sends back just the stops the traveller chose: automatic stops
// send "".
func TestTemplateStopPicks(t *testing.T) {
	route := routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}, Distance: 600_000, Duration: 6 * 3600}
	svc := func(slug string, km float64, rank int) planner.RouteService {
		return planner.RouteService{ServiceArea: models.ServiceArea{Slug: slug, Name: strings.ToUpper(slug)}, AlongMeters: km * 1000, Rank: rank}
	}
	pinned, auto, other := svc("chosen", 100, 0), svc("auto", 300, 1), svc("other", 250, 2)
	itinerary := planner.Plan([]planner.RouteService{auto, other}, []planner.RouteService{pinned}, route.Distance, route.Time(), 2*time.Hour)
	legs := planner.Legs(itinerary, route.Distance, route.Time())
	rows, numbers := numberStops(itinerary, legs)
	journey := pinsFor(geo.Place{Label: "A"}, geo.Place{Label: "B"})
	data := pageData{
		Filters:     searchFilters{PinsFor: journey},
		Route:       route,
		StopEvery:   2 * time.Hour,
		Itinerary:   rows,
		Arrival:     legs[len(legs)-1],
		StopNumbers: numbers,
		Services:    []planner.RouteService{pinned, other, auto},
	}
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	for _, want := range []string{
		`<option value="">Automatic (let the planner choose)</option>`, // on the pinned stop
		`<option value="chosen" selected>1h · CHOSEN</option>`,         // pinned, unranked: no "#"
		`<option value="auto:auto" selected>AUTO (automatic)</option>`, // the automatic stop
		`<option value="other">2h30 · OTHER · #2</option>`,
		`<span class="badge">your pick</span>`,
		`<input type="hidden" name="pins_for" value="` + html.EscapeString(journey) + `">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %s", want)
		}
	}

	// Round trip: what each dropdown would submit, plus pins_for.
	q := url.Values{"pins_for": {journey}}
	selects := regexp.MustCompile(`(?s)<select name="pin"[^>]*>(.*?)</select>`).FindAllStringSubmatch(page, -1)
	// The pin and the automatic stop. The gap at 5h has nothing to offer
	// (everything is before the automatic stop above it), so no dropdown.
	if len(selects) != 2 {
		t.Fatalf("%d stop dropdowns, want 2", len(selects))
	}
	for _, sel := range selects {
		chosen := regexp.MustCompile(`<option value="([^"]*)" selected>`).FindStringSubmatch(sel[1])
		if chosen == nil {
			t.Fatalf("dropdown with nothing selected: %s", sel[1])
		}
		q.Add("pin", chosen[1])
	}
	if got := pinsFromQuery(q, journey); !reflect.DeepEqual(got, []string{"chosen"}) {
		t.Errorf("form re-submits pins %q, want just [chosen]", got)
	}
}

// TestTemplateKeepsPinsWithoutRoute is a regression test: when routing
// failed there were no stop dropdowns, so trying the same journey again
// silently dropped every chosen stop. But once a route is known, pins it
// rejected must not be carried on (they were shown as no longer chosen).
func TestTemplateKeepsPinsWithoutRoute(t *testing.T) {
	render := func(data pageData) string {
		var buf bytes.Buffer
		if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	line := []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}

	page := render(pageData{Pins: []string{"woodall", "tibshelf"}, RouteError: "route error: no route"})
	for _, slug := range []string{"woodall", "tibshelf"} {
		if !strings.Contains(page, `<input type="hidden" name="pin" value="`+slug+`">`) {
			t.Errorf("routing failed: no hidden pin for %s", slug)
		}
	}
	// With an itinerary, the dropdowns carry the pins; no hidden copies, or
	// "Automatic" could never unpin one.
	page = render(pageData{Pins: []string{"woodall"}, Route: routeData{Geometry: line}, Itinerary: []itineraryRow{{Stop: planner.Stop{Service: planner.RouteService{ServiceArea: models.ServiceArea{Slug: "woodall"}}, Pinned: true}}}})
	if strings.Contains(page, `<input type="hidden" name="pin"`) {
		t.Error("hidden pins written alongside the itinerary")
	}
	// A route but no itinerary (schedule off, every pin off the route): the
	// pins were rejected, so they go.
	page = render(pageData{Pins: []string{"far-away"}, Route: routeData{Geometry: line}, DroppedPins: []string{"Far Away"}})
	if strings.Contains(page, `<input type="hidden" name="pin"`) {
		t.Error("rejected pins carried on as hidden fields")
	}
}

func TestPinsFromQueryIsCapped(t *testing.T) {
	q := url.Values{"pins_for": {"j"}}
	for i := 0; i < maxPins+10; i++ {
		q.Add("pin", fmt.Sprintf("s%d", i))
	}
	if got := pinsFromQuery(q, "j"); len(got) != maxPins || got[0] != "s0" {
		t.Errorf("got %d pins starting %q, want the first %d", len(got), got[0], maxPins)
	}
}

// TestTemplateUnrankedPin checks a chosen stop the options would drop (so
// it has no rank) doesn't show as "#0".
func TestTemplateUnrankedPin(t *testing.T) {
	var buf bytes.Buffer
	data := pageData{
		Route:    routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}},
		Services: []planner.RouteService{{ServiceArea: models.ServiceArea{Slug: "x", Name: "X"}, Rank: 0}},
	}
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "<td>#0") || !strings.Contains(buf.String(), ">unranked</span>") {
		t.Error("an unranked pin should say so, not show #0")
	}
}

// TestPinsFromQueryLocksStopsAbove checks the rule that makes a pick in
// stop N's dropdown mean "this is stop N": automatic stops above a chosen
// one are pinned as they were, those below it are replanned.
func TestPinsFromQueryLocksStopsAbove(t *testing.T) {
	tests := []struct {
		name string
		pins []string // as the dropdowns send them, in itinerary order
		want []string
	}{
		{"nothing chosen", []string{"auto:a", "auto:b", ""}, nil},
		{"stop 1 chosen: the rest replanned", []string{"x", "auto:b", "auto:c"}, []string{"x"}},
		{"stop 2 chosen: stop 1 kept, stop 3 replanned", []string{"auto:a", "x", "auto:c"}, []string{"a", "x"}},
		{"gaps send nothing", []string{"auto:a", "", "x"}, []string{"a", "x"}},
		{"several chosen", []string{"auto:a", "x", "auto:c", "y", "auto:e"}, []string{"a", "x", "c", "y"}},
		{"hidden fields (plain slugs) still work", []string{"x", "y"}, []string{"x", "y"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := url.Values{"pins_for": {"j"}, "pin": tt.pins}
			if got := pinsFromQuery(q, "j"); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// TestTemplateGapPick checks a gap with services to offer gets a dropdown
// whose default sends nothing.
func TestTemplateGapPick(t *testing.T) {
	gap := planner.Stop{Target: time.Hour, At: time.Hour, Gap: true, Options: []planner.Option{
		{Service: planner.RouteService{ServiceArea: models.ServiceArea{Slug: "near", Name: "Near"}, Rank: 2}, At: 40 * time.Minute},
	}}
	rows, numbers := numberStops([]planner.Stop{gap}, []planner.Leg{{}, {}})
	data := pageData{Route: routeData{Geometry: []geo.Point{{Lat: 52, Lon: -1}, {Lat: 53, Lon: -1}}}, StopEvery: time.Hour, Itinerary: rows, StopNumbers: numbers}
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "index.html", data); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<option value="" selected>Choose a stop here…</option>`, `<option value="near">40m · Near · #2</option>`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
}
