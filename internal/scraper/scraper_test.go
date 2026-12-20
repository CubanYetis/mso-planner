package scraper

import (
	"github.com/PuerkitoBio/goquery"
	"reflect"
	"strings"
	"testing"

	"github.com/BigRedS/mso-planner/internal/geo"
	"github.com/BigRedS/mso-planner/internal/models"
)

func TestParseRating(t *testing.T) {
	tests := []struct {
		in   string
		want float32
	}{
		{"4 stars", 4},
		{"3½ stars", 3.5},
		{"1 star", 1},
		{"5 Stars", 5},
		{"", 0},
		{"unrated", 0},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := parseRating(tt.in); got != tt.want {
				t.Errorf("parseRating(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestInferDirection(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"M1 northbound at J15", "northbound"},
		{"M1 Southbound at J15", "southbound"},
		{"A14 westbound at J18", "westbound"},
		{"A14 eastbound at J18", "eastbound"},
		{"M25 clockwise at J10", "clockwise"},
		{"M25 anticlockwise at J10", "anticlockwise"},
		{"M1 between J21 and J21A", "both"},
		{"", "both"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := inferDirection(tt.in); got != tt.want {
				t.Errorf("inferDirection(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSplitBrands(t *testing.T) {
	got := splitBrands(" Costa Coffee, Burger King ,, Greggs ")
	want := []string{"Costa Coffee", "Burger King", "Greggs"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := splitBrands(""); len(got) != 0 {
		t.Errorf("empty input gave %q, want none", got)
	}
}

func TestParseFacilities(t *testing.T) {
	lines := []string{
		"Catering: Costa Coffee, Burger King, Greggs",
		"Forecourt: Shell, M&S Food, BP",
		"Amenities: Travelodge, Showers, Cash machine, Play area, LPG, HGV parking",
		"Charging Points: Shell Recharge 175kW CCS",
		"Outdoor Space: Grass verges; dog walk area",
		"not a facility line",
	}
	got := parseFacilities(lines)

	want := models.Facilities{
		CateringBrands:   []string{"Costa Coffee", "Burger King", "Greggs"},
		FuelBrands:       []string{"Shell", "BP"},
		ForecourtShops:   []string{"M&S Food"},
		Hotels:           []string{"Travelodge"},
		HasShowers:       true,
		HasATM:           true,
		HasPlayArea:      true,
		HasLPG:           true,
		HGVAccess:        true,
		EVCharging:       true,
		EVChargerInfo:    "Shell Recharge 175kW CCS",
		OutdoorSpace:     true,
		OutdoorSpaceInfo: "Grass verges; dog walk area",
		DogFriendly:      true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseFacilities mismatch\n got: %+v\nwant: %+v", got, want)
	}
}

func TestParseFacilitiesEmpty(t *testing.T) {
	got := parseFacilities(nil)
	if !reflect.DeepEqual(got, models.Facilities{}) {
		t.Errorf("got %+v, want zero value", got)
	}
}

func TestSlugFromURL(t *testing.T) {
	got := slugFromURL("https://motorwayservices.uk/Leicester_Forest_East")
	if got != "Leicester_Forest_East" {
		t.Errorf("got %q", got)
	}
}

func TestExtractPostcode(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Leicester Forest East, Leicester, LE3 3GB", "LE3 3GB"},
		{"Fen Road, Peterborough PE28 0TD", "PE28 0TD"},
		{"No postcode here", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := extractPostcode(tt.in); got != tt.want {
				t.Errorf("extractPostcode(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestIsRoadLink(t *testing.T) {
	tests := []struct {
		href string
		want bool
	}{
		{"/M1", true},
		{"/A14", true},
		{"/A1(M)", true},
		{"/M6_Toll", true},
		{"/Map:Something", false},
		{"/Special:Search", false},
		{"/Leicester_Forest_East", false},
		{"https://motorwayservices.uk/A31", true},
		{"https://motorwayservices.uk/Special:Search", false},
		{"https://example.com/M1", false},
	}
	for _, tt := range tests {
		t.Run(tt.href, func(t *testing.T) {
			if got := isRoadLink(tt.href); got != tt.want {
				t.Errorf("isRoadLink(%q) = %v, want %v", tt.href, got, tt.want)
			}
		})
	}
}

func TestDeduplicateListings(t *testing.T) {
	in := []models.RoadListing{
		{URL: "https://motorwayservices.uk/Donington", Road: "M1"},
		{URL: "https://motorwayservices.uk/Other", Road: "M1"},
		{URL: "https://motorwayservices.uk/Donington", Road: "A42"},
	}
	got := deduplicateListings(in)
	want := []models.RoadListing{in[0], in[1]}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v (first Donington kept, order preserved)", got, want)
	}
}

// newCollector must stay genuinely synchronous. colly v2.1.0's Async(...)
// option ignores the bool passed to it and always sets Async=true, so the
// fix is to not call it at all; asserting the zero value here catches that
// option being added back by mistake.
func TestNewCollectorIsSynchronous(t *testing.T) {
	cfg := geo.Config{Contact: "test@example.com"}
	if c := newCollector(cfg); c.Async {
		t.Error("newCollector's Collector.Async is true, want false (see the comment on the call in newCollector)")
	}
}

// parse runs parseRoadPage on a fragment of HTML.
func parse(t *testing.T, html string) []models.RoadListing {
	t.Helper()
	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<html><body>" + html + "</body></html>"))
	if err != nil {
		t.Fatal(err)
	}
	return parseRoadPage(doc.Selection, "TEST")
}

// TestParseRoadPageTable covers motorway pages, which list services in a
// table. MSO has used both relative and absolute links.
func TestParseRoadPageTable(t *testing.T) {
	got := parse(t, `<table>
		<tr><th>Services</th><th>Location</th><th>Operator</th><th>Rating</th></tr>
		<tr><td><a href="https://motorwayservices.uk/London_Gateway">London Gateway</a></td><td>M1 at J2/4</td><td>Welcome Break</td><td>3 stars</td></tr>
		<tr><td><a href="/Toddington">Toddington</a></td><td>M1&nbsp;between J11 and J12</td><td>Moto</td><td></td></tr>
	</table>`)
	want := []models.RoadListing{
		{Name: "London Gateway", URL: "https://motorwayservices.uk/London_Gateway", Location: "M1 at J2/4", Operator: "Welcome Break", Rating: "3 stars", Road: "TEST"},
		{Name: "Toddington", URL: "https://motorwayservices.uk/Toddington", Location: "M1 between J11 and J12", Operator: "Moto", Road: "TEST"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// TestParseRoadPageHeadings is a regression test: A-road pages give each
// service a heading and an intro instead of a table row, and the scraper
// used to find nothing on them (so Ringwood, on the A31, never appeared).
// The markup is trimmed from MSO's A31 page.
func TestParseRoadPageHeadings(t *testing.T) {
	got := parse(t, `
		<h2 id="Contents">Contents</h2><div class="toc">...</div>
		<h2 id="Ringwood_services" class="mw-html-heading"><a rel="mw:WikiLink" href="https://motorwayservices.uk/Ringwood" title="Ringwood">Ringwood services</a></h2>
		<div class="intro">A31 westbound at Ringwood, BH24 2AA<span typeof="mw:Entity">&nbsp;</span><i>(no HGV access)</i><br/>Rontec<span typeof="mw:Entity">&nbsp;</span>services.<span typeof="mw:Entity">&nbsp;</span></div>
		<figure><img src="x.jpg"></figure>
		<h2 class="mw-html-heading"><a href="/Picket_Post">Picket Post services</a></h2>
		<div class="intro">A31 between Southampton and Ringwood, BH24 3HN.<br/>Roadchef and BP Express services rated 3½ stars.</div>
		<h2 class="mw-html-heading"><a href="/Somewhere_Else" title="Somewhere Else">See also</a></h2>
		<p>Not an intro, so not a service.</p>`)
	want := []models.RoadListing{
		{Name: "Ringwood", URL: "https://motorwayservices.uk/Ringwood", Location: "A31 westbound at Ringwood, BH24 2AA (no HGV access)", Operator: "Rontec", Road: "TEST"},
		{Name: "Picket Post", URL: "https://motorwayservices.uk/Picket_Post", Location: "A31 between Southampton and Ringwood, BH24 3HN", Operator: "Roadchef & BP Express", Rating: "3½ stars", Road: "TEST"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	// The listing's location still gives the direction, as for motorways.
	if d := inferDirection(got[0].Location); d != "westbound" {
		t.Errorf("direction from %q = %q, want westbound", got[0].Location, d)
	}
}

func TestAbsoluteURL(t *testing.T) {
	for href, want := range map[string]string{
		"/Ringwood":                            "https://motorwayservices.uk/Ringwood",
		"https://motorwayservices.uk/Ringwood": "https://motorwayservices.uk/Ringwood",
	} {
		if got := absoluteURL(href); got != want {
			t.Errorf("absoluteURL(%q) = %q, want %q", href, got, want)
		}
	}
}

// facilitiesFrom runs the detail-page facility parsing on one paragraph of
// HTML, as buildServiceArea does.
func facilitiesFrom(t *testing.T, html string) models.Facilities {
	t.Helper()
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		t.Fatal(err)
	}
	return parseFacilities(splitFacilityText(doc.Find("p").Text()))
}

// TestFacilitiesFullServiceArea is a regression test. A full service area
// writes catering as bare text and the rest in spans, all in one paragraph;
// reading the paragraph whole ran every section into "catering". (Shape
// taken from MSO's Woodall page.)
func TestFacilitiesFullServiceArea(t *testing.T) {
	f := facilitiesFrom(t, `<p><b>Catering: </b>Burger King, KFC, Starbucks
		<span class="shop"><b>Shops: </b>WHSmith</span>
		<span class="amenities"><b>Amenities: </b>Showers, Free Cash Machine</span>
		<span class="outdoor"><b>Outdoor Space: </b>Large grass space behind building</span>
		<span class="charging"><b>Charging Points: </b>GRIDSERVE 40kW CCS</span>
		<span class="forecourt"><b>Forecourt: </b>Shell, Costa Express</span></p>`)
	if want := []string{"Burger King", "KFC", "Starbucks"}; !reflect.DeepEqual(f.CateringBrands, want) {
		t.Errorf("catering = %q, want %q", f.CateringBrands, want)
	}
	if !reflect.DeepEqual(f.FuelBrands, []string{"Shell"}) || !f.EVCharging || !f.HasShowers {
		t.Errorf("fuel=%q ev=%v showers=%v; want Shell, true, true", f.FuelBrands, f.EVCharging, f.HasShowers)
	}
	if f.OutdoorSpaceInfo != "Large grass space behind building" {
		t.Errorf("outdoor = %q", f.OutdoorSpaceInfo)
	}
}

// TestFacilitiesForecourtOnly is a regression test: a forecourt-only site
// marks its facilities "...primary", which the class-based parsing missed,
// so Ringwood (A31) came out with no fuel and everything in "outdoor".
func TestFacilitiesForecourtOnly(t *testing.T) {
	f := facilitiesFrom(t, `<p><span class="outdoorprimary"><b>Outdoor Space: </b>Grass verge only</span>
		<span class="forecourtprimary"><b>Forecourt: </b><span class="brandlabel"><a>Esso</a></span>, <span class="brandlabel"><a>Greggs</a></span>, <span class="brandlabel"><a>Costa Express</a></span></span></p>`)
	if !reflect.DeepEqual(f.FuelBrands, []string{"Esso"}) {
		t.Errorf("fuel = %q, want [Esso]", f.FuelBrands)
	}
	if f.OutdoorSpaceInfo != "Grass verge only" {
		t.Errorf("outdoor = %q, want just the outdoor text", f.OutdoorSpaceInfo)
	}
	if want := []string{"Greggs", "Costa Express"}; !reflect.DeepEqual(f.ForecourtShops, want) {
		t.Errorf("forecourt shops = %q, want %q", f.ForecourtShops, want)
	}
}

func TestSplitFacilityText(t *testing.T) {
	got := splitFacilityText("Intro text. Catering: A, B Shops: C Charging Points: 50kW")
	want := []string{"Catering: A, B", "Shops: C", "Charging Points: 50kW"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := splitFacilityText("No facilities mentioned"); got != nil {
		t.Errorf("no labels: got %q", got)
	}
}
