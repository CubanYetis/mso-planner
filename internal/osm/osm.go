// Package osm finds where each service area actually is, from
// OpenStreetMap's mapped service areas (highway=services / rest_area).
//
// MSO's grid references can be the building, the car park or the junction,
// and give one point for both sides of a two-sided site. OpenStreetMap maps
// each site's outline, usually one per side, named ("Moto Leigh Delamere
// Westbound"). Matching the two puts each service on the right site, on the
// right side of the road.
//
// Fetching is one bulk Overpass query per run (see Client); matching is
// pure (see Match); Sync stores the result.
package osm

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Feature is one mapped service or rest area.
type Feature struct {
	Type    string // "way", "relation" or "node"
	ID      int64
	Name    string
	Highway string // "services" or "rest_area"
	Lat     float64
	Lon     float64
	Outline [][2]float64 // [lat, lon]; empty for a node
}

// overpassResponse is the part of Overpass's "out body geom" JSON we use.
type overpassResponse struct {
	Elements []struct {
		Type   string            `json:"type"`
		ID     int64             `json:"id"`
		Lat    float64           `json:"lat"` // nodes
		Lon    float64           `json:"lon"`
		Tags   map[string]string `json:"tags"`
		Bounds *struct {
			MinLat float64 `json:"minlat"`
			MinLon float64 `json:"minlon"`
			MaxLat float64 `json:"maxlat"`
			MaxLon float64 `json:"maxlon"`
		} `json:"bounds"` // ways and relations
		Geometry []struct {
			Lat float64 `json:"lat"`
			Lon float64 `json:"lon"`
		} `json:"geometry"` // ways
		Members []struct {
			Role     string `json:"role"`
			Geometry []struct {
				Lat float64 `json:"lat"`
				Lon float64 `json:"lon"`
			} `json:"geometry"`
		} `json:"members"` // relations
	} `json:"elements"`
}

// ParseFeatures reads an Overpass "out body geom" response. A feature's
// centre is the middle of its bounding box (its node position for a node);
// its outline is the way's geometry, or a relation's first outer member.
// type=site relations (Tebay, Gloucester) list their ways with no role, so
// get no outline; phase 2's "inside the site" test will need their ways.
func ParseFeatures(body []byte) ([]Feature, error) {
	var r overpassResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decoding Overpass response: %w", err)
	}
	var out []Feature
	for _, e := range r.Elements {
		f := Feature{Type: e.Type, ID: e.ID, Name: strings.TrimSpace(e.Tags["name"]), Highway: e.Tags["highway"]}
		switch {
		case e.Type == "node":
			f.Lat, f.Lon = e.Lat, e.Lon
		case e.Bounds != nil:
			f.Lat = (e.Bounds.MinLat + e.Bounds.MaxLat) / 2
			f.Lon = (e.Bounds.MinLon + e.Bounds.MaxLon) / 2
		default:
			continue // nowhere to put it
		}
		for _, g := range e.Geometry {
			f.Outline = append(f.Outline, [2]float64{g.Lat, g.Lon})
		}
		if len(f.Outline) == 0 {
			for _, m := range e.Members {
				if m.Role == "outer" && len(m.Geometry) > 0 {
					for _, g := range m.Geometry {
						f.Outline = append(f.Outline, [2]float64{g.Lat, g.Lon})
					}
					break
				}
			}
		}
		out = append(out, f)
	}
	return out, nil
}
