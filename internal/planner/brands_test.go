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
			b, ok := FindBrand(tt.brand)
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
	b, _ := FindBrand("Waitrose")
	if !b.In(models.Facilities{ForecourtShops: []string{"Little Waitrose & Partners"}}) {
		t.Error("brands in forecourt shops should count")
	}
}

func TestBrandNamesAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, b := range Brands {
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
		brands []string
		want   []string
	}{
		{nil, []string{"starbucks", "leon", "costa", "none"}},
		{[]string{"Starbucks", "LEON"}, []string{"starbucks", "leon"}}, // any of them
		{[]string{"Greggs"}, []string{"leon"}},
		{[]string{"Not A Brand"}, nil},
	}
	for _, tt := range tests {
		if got := slugs(Filter(services, Preferences{Brands: tt.brands})); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("brands %q: got %v, want %v", tt.brands, got, tt.want)
		}
	}
}

func TestRankReasonsIncludeBrands(t *testing.T) {
	s := svc("s", 4, models.Facilities{CateringBrands: []string{"LEON", "Starbucks Drive Thru", "Greggs"}})
	got := Rank([]RouteService{s}, Preferences{Brands: []string{"Starbucks", "LEON", "Costa"}})[0].Reasons
	if want := []string{"Starbucks", "LEON", "Rated 4.0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("reasons = %q, want %q", got, want)
	}
}
