package planner

import (
	"reflect"
	"testing"

	"github.com/BigRedS/mso-planner/internal/models"
)

// TestBrandIn uses catering entries as they really come out of the scraper,
// mess and all.
func TestBrandIn(t *testing.T) {
	tests := []struct {
		brand    string
		catering string
		want     bool
	}{
		{"Starbucks", "Starbucks on the Go;Shops: WHSmith;Amenities: Days Inn", true},
		{"Starbucks", "Starbucks Drive Thru", true},
		{"Burger King", "on both sides:  Burger King", true},
		{"Costa", "Costa Express", true},
		{"Costa", "Costa Drive Thru;Shops: M&S Food", true},
		{"M&S Food", "Costa Drive Thru;Shops: M&S Food", true},
		{"M&S Coffee", "M&S Coffee to Go", true},
		{"M&S Coffee", "M&S Food", false},
		{"LEON", "LEON", true},
		{"LEON", "leon", true}, // case doesn't matter
		{"LEON", "Chameleon Café", false},
		{"Pret A Manger", "Pret A Manger", true},
		{"Pret A Manger", "Pretzel Stand", false},
		{"McDonald's", "McDonald's Drive Thru", true},
		{"Wild Bean Café", "Wild Bean Café", true},
		{"KFC", "Krispy Kreme", false},
	}
	for _, tt := range tests {
		t.Run(tt.brand+" in "+tt.catering, func(t *testing.T) {
			b, ok := FindBrand(DefaultBrands(), tt.brand)
			if !ok {
				t.Fatalf("no brand %q", tt.brand)
			}
			if got := b.In(models.Facilities{CateringBrands: []string{tt.catering}}); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBrandInShops(t *testing.T) {
	b, _ := FindBrand(DefaultBrands(), "Waitrose")
	if !b.In(models.Facilities{ForecourtShops: []string{"Little Waitrose & Partners"}}) {
		t.Error("brands in forecourt shops should count")
	}
}

func TestBrandNamesAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, b := range DefaultBrands() {
		if seen[b.Name] {
			t.Errorf("%q listed twice", b.Name)
		}
		seen[b.Name] = true
		if b.Group != "Coffee" && b.Group != "Food" {
			t.Errorf("%q has group %q", b.Name, b.Group)
		}
	}
}

func TestFilterBrands(t *testing.T) {
	services := []RouteService{
		svc("starbucks", 0, models.Facilities{CateringBrands: []string{"Starbucks on the Go"}}),
		svc("leon", 0, models.Facilities{CateringBrands: []string{"LEON", "Greggs"}}),
		svc("costa", 0, models.Facilities{CateringBrands: []string{"Costa Express"}}),
		svc("none", 0, models.Facilities{}),
	}
	tests := []struct {
		brands []Brand
		want   []string
	}{
		{nil, []string{"starbucks", "leon", "costa", "none"}},
		{pick(t, "Starbucks", "LEON"), []string{"starbucks", "leon"}}, // any of them
		{pick(t, "Greggs"), []string{"leon"}},
		{[]Brand{brand("Food", "Nobody Sells This")}, nil},
	}
	for _, tt := range tests {
		if got := slugs(Filter(services, Preferences{Brands: tt.brands})); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("brands %v: got %v, want %v", tt.brands, got, tt.want)
		}
	}
}

func TestRankReasonsIncludeBrands(t *testing.T) {
	s := svc("s", 4, models.Facilities{CateringBrands: []string{"LEON", "Starbucks Drive Thru", "Greggs"}})
	got := Rank([]RouteService{s}, Preferences{Brands: pick(t, "Starbucks", "LEON", "Costa")})[0].Reasons
	if want := []string{"Starbucks", "LEON", "Rated 4.0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("reasons = %q, want %q", got, want)
	}
}

// pick looks brands up by name in DefaultBrands, failing the test on a name
// that isn't there.
func pick(t *testing.T, names ...string) []Brand {
	t.Helper()
	var out []Brand
	for _, n := range names {
		b, ok := FindBrand(DefaultBrands(), n)
		if !ok {
			t.Fatalf("no brand %q", n)
		}
		out = append(out, b)
	}
	return out
}

func TestFilterCateringOnly(t *testing.T) {
	services := []RouteService{
		svc("services", 0, models.Facilities{CateringBrands: []string{"Costa Coffee"}, FuelBrands: []string{"Shell"}}),
		svc("petrol-station", 0, models.Facilities{FuelBrands: []string{"Esso"}, ForecourtShops: []string{"Greggs", "Costa Express"}}),
		svc("not-open-yet", 0, models.Facilities{}),
	}
	if got, want := slugs(Filter(services, Preferences{CateringOnly: true})), []string{"services"}; !reflect.DeepEqual(got, want) {
		t.Errorf("catering only: got %v, want %v", got, want)
	}
	if got := slugs(Filter(services, Preferences{})); len(got) != 3 {
		t.Errorf("by default (the zero value): got %v, want all 3", got)
	}
}

func TestFilterMainRoadOnly(t *testing.T) {
	yes, no := true, false
	mk := func(slug string, online *bool) RouteService {
		s := svc(slug, 0, models.Facilities{})
		s.Online = online
		return s
	}
	services := []RouteService{mk("on-carriageway", &yes), mk("at-junction", &no), mk("unclassified", nil)}
	if got, want := slugs(Filter(services, Preferences{MainRoadOnly: true})), []string{"on-carriageway", "unclassified"}; !reflect.DeepEqual(got, want) {
		t.Errorf("main road only: got %v, want %v", got, want)
	}
	if got := slugs(Filter(services, Preferences{})); len(got) != 3 {
		t.Errorf("by default (the zero value): got %v, want all 3", got)
	}
}
