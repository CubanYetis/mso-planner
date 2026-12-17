package planner

import (
	"regexp"
	"strings"

	"github.com/BigRedS/mso-planner/internal/models"
)

// Brand is a coffee or food chain the traveller can ask for.
type Brand struct {
	Name  string // as shown, and as sent in the form
	Group string // "Coffee" or "Food", for grouping in the picker
	match *regexp.Regexp
}

// DefaultBrands returns the curated list the traveller can pick from, built
// afresh each call. Callers build it once (the web server, at startup) and
// pass it to whatever needs it, rather than this package keeping a shared
// global that the planner would read behind its callers' backs.
//
// It's curated, not read from the database, because the scraped catering
// data is messy: the scraper doesn't split MSO's sections cleanly, so
// entries look like "Starbucks on the Go;Shops: WHSmith;Amenities: Days
// Inn" or "on both sides:  Burger King". Each brand is matched as a whole
// word anywhere in a service's catering and shop text, which copes with
// that, and with variants like "Costa Express" and "Costa Drive Thru".
// Add a chain here when it turns up in the data.
func DefaultBrands() []Brand {
	return []Brand{
		brand("Coffee", "Costa"),
		brand("Coffee", "Starbucks"),
		brand("Coffee", "Pret A Manger", "Pret"),
		brand("Coffee", "M&S Coffee"),
		brand("Coffee", "Lavazza"),
		brand("Coffee", "Wild Bean Café", "Wild Bean"),
		brand("Food", "Burger King"),
		brand("Food", "Chopstix"),
		brand("Food", "Greggs"),
		brand("Food", "KFC"),
		brand("Food", "Krispy Kreme"),
		brand("Food", "LEON"),
		brand("Food", "M&S Food"),
		brand("Food", "McDonald's"),
		brand("Food", "Nando's"),
		brand("Food", "PizzaExpress", "Pizza Express"),
		brand("Food", "Subway"),
		brand("Food", "Taco Bell"),
		brand("Food", "Waitrose"),
	}
}

// brand builds a Brand that matches its name, or any of alsoMatch, as
// whole words, ignoring case. "Whole words" here means not run into other
// letters or digits, so LEON doesn't match "Chameleon".
func brand(group, name string, alsoMatch ...string) Brand {
	var alts []string
	for _, s := range append([]string{name}, alsoMatch...) {
		alts = append(alts, regexp.QuoteMeta(s))
	}
	re := regexp.MustCompile(`(?i)(^|[^\pL\pN])(` + strings.Join(alts, "|") + `)($|[^\pL\pN])`)
	return Brand{Name: name, Group: group, match: re}
}

// FindBrand returns the brand in brands with this name, ignoring case.
func FindBrand(brands []Brand, name string) (Brand, bool) {
	for _, b := range brands {
		if strings.EqualFold(b.Name, name) {
			return b, true
		}
	}
	return Brand{}, false
}

// In reports whether the service's catering or shops mention the brand.
func (b Brand) In(f models.Facilities) bool {
	for _, list := range [][]string{f.CateringBrands, f.ForecourtShops} {
		for _, s := range list {
			if b.match.MatchString(s) {
				return true
			}
		}
	}
	return false
}

// brandsIn returns the names of the wanted brands the service has, in the
// order they were asked for.
func brandsIn(f models.Facilities, wanted []Brand) []string {
	var out []string
	for _, b := range wanted {
		if b.In(f) {
			out = append(out, b.Name)
		}
	}
	return out
}
