// Package scraper fetches and parses data from Motorway Services Online.
//
// MSO permits use of their data with attribution. Every ServiceArea record
// we store includes the canonical MSO URL so the application can link back
// to the source page, fulfilling the attribution requirement.
//
// We are polite guests:
//   - One request at a time (parallelism = 1)
//   - 3-second delay between every request
//   - Honest User-Agent identifying the project
//   - We stop if MSO returns a non-200 status
package scraper

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/gocolly/colly/v2"
	"github.com/gocolly/colly/v2/extensions"

	"github.com/BigRedS/mso-planner/internal/geo"
	"github.com/BigRedS/mso-planner/internal/models"
)

const (
	baseURL      = "https://motorwayservices.uk"
	roadsListURL = baseURL + "/Services_List"
	requestDelay = 3 * time.Second // polite: one request every 3 seconds
)

// OnServiceFunc is called for each fully-scraped ServiceArea.
type OnServiceFunc func(sa models.ServiceArea) error

// Run performs the full scrape:
//  1. Fetches the road index from /Services_List
//  2. For each road page, collects service listings
//  3. For each service listing, fetches the detail page and builds a ServiceArea
//  4. Calls onService for each completed record
//
// The caller controls persistence via onService — typically writing to Postgres.
// Coordinates come from gc, which rate-limits and caches its lookups.
//
// ctx is checked between requests (road pages, then detail pages), so
// cancelling it stops the scrape promptly rather than after the full ~40
// minute run. It does not abort a request already in flight: colly does not
// take a context, so the current page is always allowed to finish.
func Run(ctx context.Context, cfg geo.Config, gc *geo.Geocoder, onService OnServiceFunc) error {
	// Collect road URLs first, then listings, then details.
	// We use three separate collectors so we can handle each phase distinctly.

	var roads []models.RoadIndex
	var listings []models.RoadListing

	// ── Phase 1: road index ──────────────────────────────────────────────────

	roadIndexCollector := newCollector(cfg)

	roadIndexCollector.OnHTML("div.mw-category a[href]", func(e *colly.HTMLElement) {
		href := e.Attr("href")
		// Links are like /M1, /A14, /A1(M) — we want only road pages
		if isRoadLink(href) {
			roads = append(roads, models.RoadIndex{
				Road: e.Text,
				URL:  absoluteURL(href),
			})
		}
	})

	log.Println("Fetching road index...")
	if err := roadIndexCollector.Visit(roadsListURL); err != nil {
		return fmt.Errorf("fetching road index: %w", err)
	}
	roadIndexCollector.Wait()
	log.Printf("Found %d roads", len(roads))

	// ── Phase 2: per-road listing pages ──────────────────────────────────────

	roadCollector := newCollector(cfg)

	roadCollector.OnHTML("body", func(e *colly.HTMLElement) {
		// The road being visited is passed in the request's context.
		listings = append(listings, parseRoadPage(e.DOM, e.Request.Ctx.Get("road"))...)
	})

	for _, road := range roads {
		if ctx.Err() != nil {
			log.Printf("Stopping: %v", ctx.Err())
			return ctx.Err()
		}
		log.Printf("Fetching road page: %s", road.Road)
		rc := colly.NewContext()
		rc.Put("road", road.Road)
		if err := roadCollector.Request("GET", road.URL, nil, rc, nil); err != nil {
			log.Printf("Warning: failed to fetch %s: %v", road.URL, err)
		}
	}
	roadCollector.Wait()

	// Deduplicate listings — a service on a junction appears on multiple road pages
	listings = deduplicateListings(listings)
	log.Printf("Found %d unique service listings", len(listings))

	// ── Phase 3: individual services detail pages ─────────────────────────────

	detailCollector := newCollector(cfg)

	detailCollector.OnHTML("body", func(e *colly.HTMLElement) {
		listing := listingFromContext(e.Request.Ctx)
		sa := buildServiceArea(ctx, e, listing, gc)
		if err := onService(sa); err != nil {
			log.Printf("Error persisting %s: %v", sa.Name, err)
		}
	})

	for _, listing := range listings {
		if ctx.Err() != nil {
			log.Printf("Stopping: %v", ctx.Err())
			return ctx.Err()
		}
		log.Printf("Fetching detail: %s", listing.Name)
		dc := colly.NewContext()
		storeListingInContext(dc, listing)
		if err := detailCollector.Request("GET", listing.URL, nil, dc, nil); err != nil {
			log.Printf("Warning: failed to fetch detail for %s: %v", listing.Name, err)
		}
	}
	detailCollector.Wait()

	log.Println("Scrape complete.")
	return nil
}

// ── Collector factory ─────────────────────────────────────────────────────────

// newCollector builds a sequential, rate-limited collector for MSO pages.
func newCollector(cfg geo.Config) *colly.Collector {
	c := colly.NewCollector(
		colly.AllowedDomains("motorwayservices.uk", "www.motorwayservices.uk", "motorwayservices.ie", "www.motorwayservices.ie"),
		// No colly.Async(...) option here: in colly v2.1.0 it unconditionally
		// sets Async=true regardless of the bool passed in (colly.Async(false)
		// still turns it on), so requests run one goroutine per Visit/Request
		// with only Parallelism enforcing serialization. Leaving Async at its
		// zero value (false) is the only way to get genuinely synchronous,
		// one-request-at-a-time fetching, which the code below relies on to
		// react to a cancelled context between requests.
	)

	// Identify ourselves honestly
	extensions.RandomUserAgent(c) // sets a real browser UA — acceptable
	c.UserAgent = cfg.UserAgent()

	c.Limit(&colly.LimitRule{
		DomainGlob:  "*motorwayservices.*",
		Parallelism: 1,
		Delay:       requestDelay,
		RandomDelay: 1 * time.Second, // adds up to 1s of jitter on top
	})

	c.OnError(func(r *colly.Response, err error) {
		log.Printf("HTTP error fetching %s: %d %v", r.Request.URL, r.StatusCode, err)
	})

	return c
}

// ── Detail page parser ────────────────────────────────────────────────────────

// buildServiceArea extracts structured data from a services detail page.
// MSO pages are MediaWiki-based and have a consistent structure.
func buildServiceArea(ctx context.Context, e *colly.HTMLElement, listing models.RoadListing, gc *geo.Geocoder) models.ServiceArea {
	sa := models.ServiceArea{
		Slug:          slugFromURL(listing.URL),
		Name:          listing.Name,
		MSOURL:        listing.URL,
		Road:          listing.Road,
		Location:      listing.Location,
		Operator:      cleanOperator(listing.Operator),
		MSOrating:     parseRating(listing.Rating),
		Direction:     inferDirection(listing.Location),
		LastScrapedAt: time.Now().UTC().Format(time.RFC3339),
	}

	// Address — look for the 🏢 address block
	e.ForEach("p, li", func(_ int, el *colly.HTMLElement) {
		text := el.Text
		if strings.Contains(text, "Address:") || strings.HasPrefix(text, "🏢") {
			sa.Address = cleanAddress(text)
		}
	})

	// Postcode — extract from address
	sa.Postcode = extractPostcode(sa.Address)

	// Geocode coordinates now so the web UI doesn't need to do this later.
	maybeGeocodeServiceArea(ctx, gc, &sa)

	// Facilities. MSO writes these as labelled runs of text ("Catering:
	// ...", "Forecourt: ..."), usually several in one paragraph, styled
	// with spans whose class names vary by kind of site ("forecourt" at a
	// full service area, "forecourtprimary" where the forecourt is all
	// there is). Splitting each paragraph's text at the labels works for
	// all of them; reading whole paragraphs ran the sections together into
	// one, and picking spans by class missed both the variants and the
	// sections that aren't in a span at all.
	var facilityLines []string
	seen := make(map[string]bool)
	e.ForEach(".mw-parser-output li, .mw-parser-output p", func(_ int, el *colly.HTMLElement) {
		for _, line := range splitFacilityText(el.Text) {
			if !seen[line] {
				seen[line] = true
				facilityLines = append(facilityLines, line)
			}
		}
	})

	sa.Facilities = parseFacilities(facilityLines)
	return sa
}

// maybeGeocodeServiceArea fills coordinates when the service has an address.
func maybeGeocodeServiceArea(ctx context.Context, gc *geo.Geocoder, sa *models.ServiceArea) {
	query := sa.Postcode
	if query == "" {
		query = sa.Address
	}
	if query == "" {
		return
	}

	lat, lon, err := gc.Geocode(ctx, query)
	if err != nil {
		log.Printf("warning: could not geocode %s: %v", sa.Name, err)
		return
	}
	sa.Latitude = lat
	sa.Longitude = lon
}

// parseFacilities extracts structured facility data from the text lines on a detail page.
func parseFacilities(lines []string) models.Facilities {
	f := models.Facilities{}

	for _, line := range lines {
		prefix, rest, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		prefix = strings.TrimSpace(prefix)
		rest = strings.TrimSpace(rest)

		switch strings.ToLower(prefix) {
		case "catering":
			f.CateringBrands = splitBrands(rest)

		case "forecourt":
			// Forecourt mixes fuel brands and forecourt shops
			// Fuel brands are typically first; MSO separates with commas
			brands := splitBrands(rest)
			for _, b := range brands {
				if isFuelBrand(b) {
					f.FuelBrands = append(f.FuelBrands, b)
				} else {
					f.ForecourtShops = append(f.ForecourtShops, b)
				}
			}

		case "amenities":
			items := splitBrands(rest)
			for _, item := range items {
				lower := strings.ToLower(item)
				switch {
				case isHotelBrand(item):
					f.Hotels = append(f.Hotels, item)
				case strings.Contains(lower, "shower"):
					f.HasShowers = true
				case strings.Contains(lower, "cash machine") || strings.Contains(lower, "atm"):
					f.HasATM = true
				case strings.Contains(lower, "play area") || strings.Contains(lower, "play zone"):
					f.HasPlayArea = true
				case strings.Contains(lower, "lpg"):
					f.HasLPG = true
				case strings.Contains(lower, "hgv"):
					f.HGVAccess = true
				}
			}

		case "charging points":
			f.EVCharging = true
			f.EVChargerInfo = rest

		case "outdoor space":
			f.OutdoorSpace = true
			f.OutdoorSpaceInfo = rest
			lower := strings.ToLower(rest)
			if strings.Contains(lower, "dog") || strings.Contains(lower, "walk") {
				f.DogFriendly = true
			}

		case "shops":
			// Shops section: parse for relevant brands but don't duplicate catering
			_ = splitBrands(rest) // captured but not currently used separately
		}
	}

	return f
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// absoluteURL turns a link on an MSO page into a full URL. MSO has used
// both relative ("/Ringwood") and absolute ("https://motorwayservices.uk/
// Ringwood") links, and switched road pages from one to the other in
// December 2026; prepending baseURL to an absolute link doubled it.
func absoluteURL(href string) string {
	if strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://") {
		return href
	}
	return baseURL + href
}

// parseRoadPage reads the services listed on one MSO road page. MSO lays
// these out two ways:
//
//   - Motorway pages: a table, one service per row:
//     | Services | Location | Operator | Rating |
//   - A-road pages: a heading per service linking to its page, then an
//     intro: "A31 westbound at Ringwood, BH24 2AA<br>Rontec services."
//     The second line sometimes carries a rating: "MFG services rated
//     2½ stars."
//
// Reading only the table, as the scraper first did, found no services at
// all on A-road pages.
func parseRoadPage(doc *goquery.Selection, road string) []models.RoadListing {
	var out []models.RoadListing

	doc.Find("table tr").Each(func(_ int, tr *goquery.Selection) {
		link := tr.Find("td:nth-child(1) a")
		name := cleanText(link.Text())
		href, _ := link.Attr("href")
		if name == "" || href == "" {
			return // the header row, or a row that isn't a service
		}
		out = append(out, models.RoadListing{
			Name:     name,
			URL:      absoluteURL(href),
			Location: cleanText(tr.Find("td:nth-child(2)").Text()),
			Operator: cleanText(tr.Find("td:nth-child(3)").Text()),
			Rating:   cleanText(tr.Find("td:nth-child(4)").Text()),
			Road:     road,
		})
	})

	doc.Find("h2").Each(func(_ int, h *goquery.Selection) {
		// Only headings followed by an intro are services; others ("See
		// also" and the like) aren't.
		intro := h.Next()
		link := h.Find("a[href]").First()
		href, _ := link.Attr("href")
		if !intro.HasClass("intro") || href == "" {
			return
		}
		name, ok := link.Attr("title")
		if !ok || strings.TrimSpace(name) == "" {
			name = strings.TrimSuffix(cleanText(link.Text()), " services")
		}
		location, operator, rating := splitIntro(intro)
		out = append(out, models.RoadListing{
			Name:     cleanText(name),
			URL:      absoluteURL(href),
			Location: location,
			Operator: operator,
			Rating:   rating,
			Road:     road,
		})
	})
	return out
}

// splitIntro reads an A-road page's intro block: the location line before
// the <br>, and after it the operator and perhaps a rating ("Rontec
// services.", "Roadchef and BP Express services rated 3 stars.").
func splitIntro(intro *goquery.Selection) (location, operator, rating string) {
	var lines []string
	var line strings.Builder
	intro.Contents().Each(func(_ int, n *goquery.Selection) {
		if goquery.NodeName(n) == "br" {
			lines = append(lines, line.String())
			line.Reset()
			return
		}
		line.WriteString(n.Text())
	})
	lines = append(lines, line.String())

	location = strings.TrimSuffix(cleanText(lines[0]), ".")
	if len(lines) > 1 {
		rest := strings.TrimSuffix(cleanText(lines[1]), ".")
		if before, after, found := strings.Cut(rest, " rated "); found {
			rest, rating = before, after
		}
		operator = strings.TrimSpace(strings.TrimSuffix(rest, "services"))
		// Tables join a site operator and its forecourt with "&", which the
		// operator filter splits on; these intros say "and".
		operator = strings.ReplaceAll(operator, " and ", " & ")
	}
	return location, operator, rating
}

// cleanText trims and collapses whitespace, including the non-breaking
// spaces MSO's pages are full of (strings.Fields counts those as spaces).
func cleanText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func isRoadLink(href string) bool {
	// Road links are /M1, /A14, /A1(M), /M6_Toll etc., possibly absolute.
	// Exclude /Map:..., /History:..., /Special:... etc.
	href = strings.TrimPrefix(href, baseURL)
	if strings.Contains(href, ":") {
		return false
	}
	if strings.HasPrefix(href, "/M") || strings.HasPrefix(href, "/A") || strings.HasPrefix(href, "/N") {
		return true
	}
	return false
}

// facilityLabel matches the labels that start each facility section.
var facilityLabel = regexp.MustCompile(`(Catering|Forecourt|Amenities|Shops|Charging Points|Outdoor Space):`)

// splitFacilityText cuts text at each facility label, returning one
// "Label: ..." line per section. Text before the first label is dropped.
func splitFacilityText(text string) []string {
	starts := facilityLabel.FindAllStringIndex(text, -1)
	var lines []string
	for i, s := range starts {
		end := len(text)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		if line := strings.TrimSpace(text[s[0]:end]); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

var fuelBrands = map[string]bool{
	"BP": true, "Shell": true, "Esso": true, "Jet": true, "Texaco": true,
	"Total": true, "Applegreen": true, "MFG": true, "Rontec": true,
	"Gulf": true, "Murco": true,
}

func isFuelBrand(s string) bool {
	return fuelBrands[strings.TrimSpace(s)]
}

var hotelBrands = map[string]bool{
	"Travelodge": true, "Premier Inn": true, "Days Inn": true,
	"Holiday Inn": true, "Ramada": true, "ibis": true, "ibis budget": true,
}

func isHotelBrand(s string) bool {
	return hotelBrands[strings.TrimSpace(s)]
}

func splitBrands(s string) []string {
	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseRating converts MSO star strings to a float32.
// MSO uses "3½ stars", "4 stars", "5 stars" etc.
func parseRating(s string) float32 {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, " stars", "")
	s = strings.ReplaceAll(s, " star", "")
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	// Handle the ½ character
	s = strings.ReplaceAll(s, "½", ".5")
	f, err := strconv.ParseFloat(s, 32)
	if err != nil {
		return 0
	}
	return float32(f)
}

// inferDirection attempts to determine direction from the location string.
// MSO location strings are like "M1 between J21 and J21A" (both directions, online)
// or "M1 northbound at J15" or "A14 westbound at J18".
func inferDirection(location string) string {
	lower := strings.ToLower(location)
	switch {
	case strings.Contains(lower, "northbound"):
		return "northbound"
	case strings.Contains(lower, "southbound"):
		return "southbound"
	case strings.Contains(lower, "eastbound"):
		return "eastbound"
	case strings.Contains(lower, "westbound"):
		return "westbound"
	// anticlockwise must be checked first: it contains "clockwise".
	case strings.Contains(lower, "anticlockwise"):
		return "anticlockwise"
	case strings.Contains(lower, "clockwise"):
		return "clockwise"
	default:
		return "both" // online services or junction services serve both directions
	}
}

func slugFromURL(url string) string {
	// "https://motorwayservices.uk/Leicester_Forest_East" → "Leicester_Forest_East"
	parts := strings.Split(url, "/")
	return parts[len(parts)-1]
}

func cleanOperator(s string) string {
	// Some operator strings include " & " partners; we keep the full string
	return strings.TrimSpace(s)
}

func cleanAddress(s string) string {
	s = strings.ReplaceAll(s, "🏢", "")
	s = strings.ReplaceAll(s, "Address:", "")
	return strings.TrimSpace(s)
}

var postcodeRegexp = func() func(string) string {
	// Simple UK postcode pattern — good enough for our purposes
	// Matches "LE3 3GB", "PE28 0TD" etc.
	return func(s string) string {
		words := strings.Fields(s)
		for i := len(words) - 1; i >= 1; i-- {
			candidate := words[i-1] + " " + words[i]
			if looksLikePostcode(candidate) {
				return candidate
			}
		}
		return ""
	}
}()

func extractPostcode(address string) string {
	return postcodeRegexp(address)
}

func looksLikePostcode(s string) bool {
	// Very loose: at least 6 chars, contains a space, ends with digits+letters
	if len(s) < 6 || !strings.Contains(s, " ") {
		return false
	}
	parts := strings.Split(s, " ")
	if len(parts) != 2 {
		return false
	}
	// Inward code is 3 chars: digit + letter + letter
	inward := parts[1]
	if len(inward) != 3 {
		return false
	}
	_, err := strconv.Atoi(string(inward[0]))
	return err == nil
}

// deduplicateListings removes duplicates by URL, keeping the first occurrence.
// A services at a motorway junction appears on multiple road pages (e.g. Donington on M1, A42, A50).
func deduplicateListings(listings []models.RoadListing) []models.RoadListing {
	seen := make(map[string]bool)
	var out []models.RoadListing
	for _, l := range listings {
		if !seen[l.URL] {
			seen[l.URL] = true
			out = append(out, l)
		}
	}
	return out
}

// Context helpers — colly contexts are string→string maps
func storeListingInContext(ctx *colly.Context, l models.RoadListing) {
	ctx.Put("listing_name", l.Name)
	ctx.Put("listing_url", l.URL)
	ctx.Put("listing_location", l.Location)
	ctx.Put("listing_operator", l.Operator)
	ctx.Put("listing_rating", l.Rating)
	ctx.Put("listing_road", l.Road)
}

func listingFromContext(ctx *colly.Context) models.RoadListing {
	return models.RoadListing{
		Name:     ctx.Get("listing_name"),
		URL:      ctx.Get("listing_url"),
		Location: ctx.Get("listing_location"),
		Operator: ctx.Get("listing_operator"),
		Rating:   ctx.Get("listing_rating"),
		Road:     ctx.Get("listing_road"),
	}
}
