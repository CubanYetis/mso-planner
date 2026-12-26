package osm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DefaultOverpassURL is the main public Overpass instance. It's free with
// fair-use limits; one bulk query per scrape is well within them.
const DefaultOverpassURL = "https://overpass-api.de/api/interpreter"

// serviceAreasQuery fetches every mapped motorway/trunk service area in the
// UK and Ireland (MSO's coverage), with outlines. "body", not "tags":
// only body output includes a relation's members, where its outline is. Only highway=services:
// highway=rest_area is mostly lay-bys, which would crowd the "only one
// close by" matching rule without adding real sites.
const serviceAreasQuery = `[out:json][timeout:180];
area["ISO3166-1"~"^(GB|IE)$"][admin_level=2]->.countries;
nwr["highway"="services"](area.countries);
out body geom;`

// URLFromEnv is OVERPASS_URL, or the public server when it's unset.
func URLFromEnv() string {
	if v := strings.TrimSpace(os.Getenv("OVERPASS_URL")); v != "" {
		return v
	}
	return DefaultOverpassURL
}

// Client fetches service areas from an Overpass server.
type Client struct {
	url       string
	userAgent string
	http      *http.Client
}

// NewClient makes a client for the Overpass server at overpassURL,
// identifying itself with userAgent (Overpass asks for a contact, as
// Nominatim does).
func NewClient(overpassURL, userAgent string) *Client {
	// A bulk query can take a minute or two server-side.
	return &Client{url: overpassURL, userAgent: userAgent, http: &http.Client{Timeout: 5 * time.Minute}}
}

// Fetch runs the bulk service-area query.
func (c *Client) Fetch(ctx context.Context) ([]Feature, error) {
	form := url.Values{"data": {serviceAreasQuery}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("building Overpass request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", c.userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("querying Overpass: %w", err)
	}
	defer resp.Body.Close()
	// Generous cap: the UK and Ireland come to a few MB.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("reading Overpass response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Overpass returned %s: %.200s", resp.Status, body)
	}
	return ParseFeatures(body)
}
