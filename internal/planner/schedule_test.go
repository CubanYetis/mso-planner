package planner

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BigRedS/mso-planner/internal/models"
)

// The test route: 600 km in 6 h, so 100 km is exactly 1 h and times can be
// checked by eye.
const (
	testRouteMeters = 600_000
	testRouteTime   = 6 * time.Hour
)

// at places a ranked service km kilometres along the test route.
func at(slug string, km float64, rank int) RouteService {
	return RouteService{ServiceArea: models.ServiceArea{Slug: slug}, AlongMeters: km * 1000, Rank: rank}
}

// describe turns an itinerary into "slug@1h30m0s" / "gap@2h0m0s" strings,
// so a failure shows the whole plan at once.
func describe(stops []Stop) []string {
	var out []string
	for _, s := range stops {
		if s.Gap {
			out = append(out, "gap@"+s.At.String())
			continue
		}
		out = append(out, s.Service.Slug+"@"+s.At.String())
	}
	return out
}

func TestSchedule(t *testing.T) {
	tests := []struct {
		name      string
		services  []RouteService
		routeTime time.Duration
		every     time.Duration
		want      []string
	}{
		{
			name: "best rank in the window wins, next target counts from the chosen stop",
			services: []RouteService{
				at("early-ok", 160, 3),
				at("best", 240, 1),
				at("too-late", 260, 2), // past 2h30
				at("second", 400, 5),   // 2h24 + 2h = 4h24, window 3h54..4h54
			},
			every: 2 * time.Hour,
			want:  []string{"best@2h24m0s", "second@4h0m0s"},
		},
		{
			name:     "window edges count",
			services: []RouteService{at("edge", 150, 1)},
			every:    2 * time.Hour,
			want:     []string{"edge@1h30m0s", "gap@3h30m0s"},
		},
		{
			name: "nothing in the window is a gap, and the next target counts from the gap",
			services: []RouteService{
				at("too-early", 100, 1),
				at("after-gap", 420, 2), // gap at 2h, so next window is 3h30..4h30
			},
			every: 2 * time.Hour,
			want:  []string{"gap@2h0m0s", "after-gap@4h12m0s"},
		},
		{
			name:      "no stop when the destination is within the window",
			services:  []RouteService{at("near-end", 200, 1)},
			routeTime: 2*time.Hour + 30*time.Minute,
			every:     2 * time.Hour,
			want:      nil,
		},
		{
			name:      "a stop when the destination is beyond the window",
			services:  []RouteService{at("halfway", 200, 1)},
			routeTime: 2*time.Hour + 31*time.Minute,
			every:     2 * time.Hour,
			want:      []string{"halfway@2h0m0s"}, // 200 km of 600 km at 6h stays 2h
		},
		{
			name:     "shorter interval, narrower window",
			services: []RouteService{at("too-early", 70, 1), at("a", 75, 2), at("b", 80, 3), at("c", 160, 1)},
			every:    time.Hour, // ±15 min, so the first window is 45m..1h15
			want:     []string{"a@45m0s", "c@1h36m0s", "gap@2h36m0s", "gap@3h36m0s", "gap@4h36m0s", "gap@5h36m0s"},
		},
		{
			name:     "no schedule wanted",
			services: []RouteService{at("a", 200, 1)},
			every:    0,
			want:     nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routeTime := tt.routeTime
			if routeTime == 0 {
				routeTime = testRouteTime
			}
			// The test route's speed must stay 100 km/h whatever its length,
			// so derive the distance from the time.
			routeMeters := float64(routeTime) / float64(time.Hour) * 100_000
			got := describe(Schedule(tt.services, routeMeters, routeTime, tt.every))
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestLegs(t *testing.T) {
	// On the test route 100 km is 1 h.
	stop := func(km float64) Stop {
		return Stop{At: time.Duration(km / 100 * float64(time.Hour)), Service: at("s", km, 1)}
	}
	gap := func(target time.Duration) Stop { return Stop{Target: target, At: target, Gap: true} }

	// describe makes failures readable: "1h0m0s 100km 17%".
	describe := func(legs []Leg) []string {
		var out []string
		for _, l := range legs {
			out = append(out, fmt.Sprintf("%v %.0fkm %.0f%%", l.Time, l.KM(), l.Percent))
		}
		return out
	}
	tests := []struct {
		name  string
		stops []Stop
		want  []string
	}{
		{"no stops: one leg, the whole drive", nil, []string{"6h0m0s 600km 100%"}},
		{
			"each stop from the one before",
			[]Stop{stop(100), stop(300)},
			[]string{"1h0m0s 100km 17%", "2h0m0s 200km 50%", "3h0m0s 300km 100%"},
		},
		{
			"gaps measure from the last real stop, and don't start a leg",
			[]Stop{stop(100), gap(3 * time.Hour), stop(420)},
			[]string{"1h0m0s 100km 17%", "2h0m0s 200km 50%", "3h12m0s 320km 70%", "1h48m0s 180km 100%"},
		},
		{
			"only gaps: everything from departure",
			[]Stop{gap(2 * time.Hour)},
			[]string{"2h0m0s 200km 33%", "6h0m0s 600km 100%"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := describe(Legs(tt.stops, testRouteMeters, testRouteTime))
			if strings.Join(got, " | ") != strings.Join(tt.want, " | ") {
				t.Errorf("got  %v\nwant %v", got, tt.want)
			}
		})
	}
}

// TestScheduleNeverDrivesTooLong checks the promise the window makes: on a
// route with a service every 10 km, no two consecutive stops (or departure
// and the first stop, or the last stop and arrival) are more than every
// plus a quarter apart.
func TestScheduleNeverDrivesTooLong(t *testing.T) {
	var services []RouteService
	for km := 10; km < 600; km += 10 {
		// Rank them so the latest in any window is the worst, to push the
		// schedule towards long legs.
		services = append(services, at("s", float64(km), 1000-km))
	}
	for _, every := range []time.Duration{time.Hour, 90 * time.Minute, 2 * time.Hour, 3 * time.Hour} {
		stops := Schedule(services, testRouteMeters, testRouteTime, every)
		if len(stops) == 0 {
			t.Fatalf("every %v: no stops planned", every)
		}
		limit := every + every/4
		prev := time.Duration(0)
		for _, s := range append(stops, Stop{At: testRouteTime}) {
			if s.Gap {
				t.Errorf("every %v: gap at %v with a service every 6 minutes", every, s.At)
			}
			if leg := s.At - prev; leg > limit {
				t.Errorf("every %v: %v of driving before %v, more than %v", every, leg, s.At, limit)
			}
			prev = s.At
		}
	}
}
