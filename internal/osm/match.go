package osm

import (
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/BigRedS/mso-planner/internal/models"
)

const (
	// nameMatchMeters is how far from MSO's point a site whose name
	// matches can be: MSO's points were 23-196 m from the sites in testing,
	// and a two-sided site's far side is further.
	nameMatchMeters = 1500
	// nearMatchMeters is how close a site must be to be accepted on
	// distance alone, when no name matches and it's the only one there.
	nearMatchMeters = 400
)

// Match finds the mapped site(s) for one MSO service:
//
//   - every site within nameMatchMeters whose name contains the service's
//     name (all sides of a two-sided site), narrowed to the service's own
//     side when MSO's name says which ("Pyecombe (South)") and the sites
//     say too;
//   - failing that, the one site within nearMatchMeters, if there's
//     exactly one;
//   - otherwise nothing: ambiguous or unmapped, reported rather than
//     guessed (MSO's point stays the fallback).
func Match(sa models.ServiceArea, features []Feature) []models.Site {
	if sa.Latitude == 0 && sa.Longitude == 0 {
		return nil
	}
	want := nameTokens(coreName(sa.Name))
	var named, near []Feature
	for _, f := range features {
		d := distanceMeters(sa.Latitude, sa.Longitude, f.Lat, f.Lon)
		if d <= nameMatchMeters && len(want) > 0 && containsAll(nameTokens(f.Name), want) {
			named = append(named, f)
		} else if d <= nearMatchMeters {
			near = append(near, f)
		}
	}

	if len(named) > 0 {
		if side := serviceSide(sa); side != "" {
			var same []Feature
			for _, f := range named {
				if s := sideOf(f.Name); s == "" || s == side {
					same = append(same, f)
				}
			}
			if len(same) > 0 {
				named = same
			}
		}
		return toSites(named, "name", sa)
	}
	if len(near) == 1 {
		return toSites(near, "near", sa)
	}
	return nil
}

func toSites(fs []Feature, confidence string, sa models.ServiceArea) []models.Site {
	sort.SliceStable(fs, func(i, j int) bool {
		return distanceMeters(sa.Latitude, sa.Longitude, fs[i].Lat, fs[i].Lon) < distanceMeters(sa.Latitude, sa.Longitude, fs[j].Lat, fs[j].Lon)
	})
	var out []models.Site
	for _, f := range fs {
		out = append(out, models.Site{
			OSMType: f.Type, OSMID: f.ID, Name: f.Name,
			Lat: f.Lat, Lon: f.Lon, Outline: f.Outline,
			Side: sideOf(f.Name), Confidence: confidence,
		})
	}
	return out
}

var (
	parenthetical = regexp.MustCompile(`\([^)]*\)`)
	nonWord       = regexp.MustCompile(`[^\pL\pN]+`)
)

// coreName drops MSO's bracketed qualifier: "Pyecombe (South)" is
// "Pyecombe"; the qualifier is read separately as the side.
func coreName(name string) string {
	return parenthetical.ReplaceAllString(name, " ")
}

// nameTokens lower-cases a name and splits it into words, ignoring
// punctuation ("Barack Obama Plaza", "Junction 14 Mayfield").
func nameTokens(name string) []string {
	return strings.Fields(nonWord.ReplaceAllString(strings.ToLower(name), " "))
}

func containsAll(have, want []string) bool {
	set := map[string]bool{}
	for _, h := range have {
		set[h] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}

// sideWord is the direction a word names ("north" or "northbound" is
// "northbound"), or "" for any other word.
func sideWord(w string) string {
	switch w {
	case "north", "northbound":
		return "northbound"
	case "south", "southbound":
		return "southbound"
	case "east", "eastbound":
		return "eastbound"
	case "west", "westbound":
		return "westbound"
	case "clockwise", "anticlockwise":
		return w
	}
	return ""
}

// sideOf reads a side from an OSM name: only the explicit "...bound" and
// clockwise words count, since "West" is often part of a name (Swansea
// West, Cardiff West).
func sideOf(name string) string {
	for _, t := range nameTokens(name) {
		if strings.HasSuffix(t, "bound") || t == "clockwise" || t == "anticlockwise" {
			if s := sideWord(t); s != "" {
				return s
			}
		}
	}
	return ""
}

// serviceSide is the side an MSO service is on, from its bracketed name
// ("Pyecombe (South)") or, failing that, its direction ("southbound").
func serviceSide(sa models.ServiceArea) string {
	for _, m := range parenthetical.FindAllString(sa.Name, -1) {
		for _, t := range nameTokens(m) {
			if s := sideWord(t); s != "" {
				return s
			}
		}
	}
	if strings.HasSuffix(sa.Direction, "bound") && sideWord(sa.Direction) != "" {
		return sa.Direction
	}
	return ""
}

const earthRadiusMeters = 6371000.0

func distanceMeters(lat1, lon1, lat2, lon2 float64) float64 {
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat, dLon := rad(lat2-lat1), rad(lon2-lon1)
	a := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(rad(lat1))*math.Cos(rad(lat2))*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * earthRadiusMeters * math.Asin(math.Sqrt(a))
}
