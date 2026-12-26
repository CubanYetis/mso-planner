package osm

import (
	"math"
	"reflect"
	"testing"

	"github.com/BigRedS/mso-planner/internal/models"
)

// overpassFixture is shaped like Overpass's "out tags geom" JSON: a node, a
// way with bounds and geometry, and a relation whose outline is its outer
// member.
const overpassFixture = `{"elements":[
 {"type":"node","id":1,"lat":52.1,"lon":-1.1,"tags":{"highway":"rest_area","name":"Lay-by"}},
 {"type":"way","id":2,"bounds":{"minlat":51.50,"minlon":-2.17,"maxlat":51.52,"maxlon":-2.15},
  "geometry":[{"lat":51.50,"lon":-2.17},{"lat":51.52,"lon":-2.17},{"lat":51.52,"lon":-2.15},{"lat":51.50,"lon":-2.17}],
  "tags":{"highway":"services","name":"Moto Leigh Delamere Westbound"}},
 {"type":"relation","id":3,"bounds":{"minlat":51.0,"minlon":-0.2,"maxlat":51.2,"maxlon":0.0},
  "members":[{"type":"way","role":"inner","geometry":[{"lat":51.1,"lon":-0.1}]},
             {"type":"way","role":"outer","geometry":[{"lat":51.0,"lon":-0.2},{"lat":51.2,"lon":0.0}]}],
  "tags":{"highway":"services"}},
 {"type":"way","id":4,"tags":{"highway":"services","name":"Nowhere"}}
]}`

func TestParseFeatures(t *testing.T) {
	fs, err := ParseFeatures([]byte(overpassFixture))
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 3 {
		t.Fatalf("%d features, want 3 (the one without a position is skipped)", len(fs))
	}
	if n := fs[0]; n.Type != "node" || n.Lat != 52.1 || n.Name != "Lay-by" || n.Highway != "rest_area" || n.Outline != nil {
		t.Errorf("node = %+v", n)
	}
	if w := fs[1]; math.Abs(w.Lat-51.51) > 1e-9 || math.Abs(w.Lon+2.16) > 1e-9 || len(w.Outline) != 4 {
		t.Errorf("way: centre %v,%v outline %d points; want bounds centre 51.51,-2.16 and 4 points", w.Lat, w.Lon, len(w.Outline))
	}
	if r := fs[2]; len(r.Outline) != 2 || r.Outline[0] != [2]float64{51.0, -0.2} {
		t.Errorf("relation outline = %v, want the outer member's", r.Outline)
	}
	if _, err := ParseFeatures([]byte("not json")); err == nil {
		t.Error("want an error for a bad response")
	}
}

// site makes a Feature at an offset in metres north/east of a point.
func site(id int64, name string, lat, lon, northM, eastM float64) Feature {
	return Feature{Type: "way", ID: id, Name: name, Highway: "services",
		Lat: lat + northM/111_320, Lon: lon + eastM/(111_320*0.62)} // cos(52°) ≈ 0.62
}

func names(sites []models.Site) []string {
	var out []string
	for _, s := range sites {
		out = append(out, s.Name+"|"+s.Side+"|"+s.Confidence)
	}
	return out
}

func TestMatch(t *testing.T) {
	lat, lon := 52.0, -1.0
	at := func(name, dir string) models.ServiceArea {
		return models.ServiceArea{Name: name, Direction: dir, Latitude: lat, Longitude: lon}
	}
	tests := []struct {
		name     string
		sa       models.ServiceArea
		features []Feature
		want     []string
	}{
		{
			name: "two-sided site: both sides, nearest first, each with its side",
			sa:   at("Leigh Delamere", "both"),
			features: []Feature{
				site(1, "Moto Leigh Delamere Eastbound", lat, lon, 196, 0),
				site(2, "Moto Leigh Delamere Westbound", lat, lon, -115, 0),
				site(3, "Somewhere Else Services", lat, lon, 50, 0),
			},
			want: []string{"Moto Leigh Delamere Westbound|westbound|name", "Moto Leigh Delamere Eastbound|eastbound|name"},
		},
		{
			name: "MSO's bracketed side picks that side",
			sa:   at("Pyecombe (South)", "southbound"),
			features: []Feature{
				site(1, "BP Pyecombe Northbound", lat, lon, 300, 0),
				site(2, "BP Pyecombe Southbound", lat, lon, -100, 0),
			},
			want: []string{"BP Pyecombe Southbound|southbound|name"},
		},
		{
			name:     "'West' in a name isn't a side",
			sa:       at("Swansea West", "both"),
			features: []Feature{site(1, "Moto Swansea West Services", lat, lon, 77, 0)},
			want:     []string{"Moto Swansea West Services||name"},
		},
		{
			name:     "names match regardless of case and punctuation",
			sa:       at("Barack Obama Plaza", "both"),
			features: []Feature{site(1, "barack obama plaza - services", lat, lon, 200, 0)},
			want:     []string{"barack obama plaza - services||name"},
		},
		{
			name:     "no name match: the only site close by is taken, marked near",
			sa:       at("Junction 14 Mayfield", "both"),
			features: []Feature{site(1, "Applegreen Junction 14", lat, lon, 150, 0)},
			want:     []string{"Applegreen Junction 14||near"},
		},
		{
			name:     "no name match and two close by: ambiguous, so none",
			sa:       at("Mystery", "both"),
			features: []Feature{site(1, "A Services", lat, lon, 100, 0), site(2, "B Services", lat, lon, -100, 0)},
			want:     nil,
		},
		{
			name:     "a name match too far away doesn't count",
			sa:       at("Magor", "both"),
			features: []Feature{site(1, "Roadchef Magor Services", lat, lon, 3000, 0)},
			want:     nil,
		},
		{
			name:     "an unnamed site beyond the near distance doesn't count",
			sa:       at("Magor", "both"),
			features: []Feature{site(1, "", lat, lon, 600, 0)},
			want:     nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := names(Match(tt.sa, tt.features)); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
		})
	}

	if got := Match(models.ServiceArea{Name: "No Coords"}, []Feature{site(1, "No Coords", 0, 0, 0, 0)}); got != nil {
		t.Errorf("service without coordinates matched %v", names(got))
	}
}
