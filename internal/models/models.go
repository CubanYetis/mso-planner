package models

// ServiceArea represents a single services location as scraped from MSO.
// All fields are nullable where MSO may not have the information.
type ServiceArea struct {
	ID     int64
	Slug   string // e.g. "Leicester_Forest_East" — derived from MSO URL path
	Name   string // e.g. "Leicester Forest East"
	MSOURL string // full canonical URL on motorwayservices.uk — used for attribution links

	// Location
	Road      string // e.g. "M1", "A14", "A1(M)"
	Direction string // "northbound", "southbound", "both", "junction" — best-effort from location string
	Location  string // raw location string from MSO, e.g. "M1 between J21 and J21A"
	Postcode  string
	Address   string
	Latitude  float64
	Longitude float64

	// Operator & rating
	Operator  string  // e.g. "Welcome Break", "Moto", "Roadchef"
	MSOrating float32 // 0 if unrated; MSO uses 0.5-step stars up to 5

	// How the site is reached, from MSO's infobox and categories. Recorded
	// for filtering later (e.g. services off the main road).
	Online             *bool    // true: on the carriageway, reached only from it ("Online services"); false: off it, at a junction ("Offline services"); nil: MSO doesn't say
	AlsoAccessibleFrom []string // other roads MSO says can reach it, e.g. ["A4545"]
	SiteType           string   // MSO's description, e.g. "Single site located at a junction"
	MSOType            string   // MSO's kind of site: "motorway", "primary" (A-road), "planned", ...

	// Sites are where the services actually are, from OpenStreetMap's mapped
	// service areas (one per side for a two-sided site). Empty when none
	// matched; MSO's Latitude/Longitude is the fallback.
	Sites []Site

	// Facilities — these come from the detail page
	Facilities Facilities

	// Scraper bookkeeping
	LastScrapedAt string // RFC3339
}

// Facilities holds all the structured facility data we extract from a services detail page.
// Slices hold the brand/chain names exactly as MSO lists them.
type Facilities struct {
	// Catering — named chains in the "Catering:" section
	CateringBrands []string // e.g. ["Costa Coffee", "Burger King", "Greggs"]

	// Forecourt — fuel brands and forecourt shops
	FuelBrands     []string // e.g. ["Shell", "BP", "Esso"]
	ForecourtShops []string // e.g. ["M&S Food", "Wild Bean Café", "SPAR"]

	// Amenities — hotels, ATMs, showers etc
	Hotels      []string // e.g. ["Travelodge", "Premier Inn"]
	HasShowers  bool
	HasATM      bool
	HasPlayArea bool
	HasLPG      bool
	HGVAccess   bool

	// EV charging — parsed from "Charging Points:" line
	EVCharging    bool
	EVChargerInfo string // raw string e.g. "Shell Recharge 175kW CCS & 70kW CHAdeMO"

	// Outdoor space
	OutdoorSpace     bool
	OutdoorSpaceInfo string // raw string e.g. "Grass verges; dog walk area"
	DogFriendly      bool   // true if MSO mentions dog walk / dog area

	// Parking
	ParkingInfo string // raw parking notes; structured later if needed
}

// RoadIndex is the list of roads from the Services_List page.
type RoadIndex struct {
	Road string // e.g. "M1"
	URL  string // e.g. "https://motorwayservices.uk/M1"
}

// RoadListing is an entry from a per-road page table.
type RoadListing struct {
	Name     string
	URL      string
	Location string
	Operator string
	Rating   string // raw star string, e.g. "3½ stars"
	Road     string // which road page this came from
}

// Bounds is a latitude/longitude box, e.g. the area around a planned route.
type Bounds struct {
	MinLat, MinLon, MaxLat, MaxLon float64
}

// Site is one mapped service area (or one side of a two-sided one), from
// OpenStreetMap.
type Site struct {
	OSMType    string       `json:"osm_type"` // "way", "relation" or "node"
	OSMID      int64        `json:"osm_id"`
	Name       string       `json:"name"`
	Lat        float64      `json:"lat"` // centre of the mapped area
	Lon        float64      `json:"lon"`
	Side       string       `json:"side,omitempty"`    // "northbound" etc. when the OSM name says so
	Confidence string       `json:"confidence"`        // "name" (names match) or "near" (only candidate close by)
	Outline    [][2]float64 `json:"outline,omitempty"` // [lat, lon] points of the area's boundary; stored, not listed
}
