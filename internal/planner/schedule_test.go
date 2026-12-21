package planner

import (
	"fmt"
	"reflect"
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

// everyQuarterHour is a 700 km, 7 h route (100 km/h) with a service every
// 25 km (15 minutes), the earlier the better ranked, so each window's pick
// is its earliest service: plans are easy to predict.
func everyQuarterHour() (services []RouteService, routeMeters float64, routeTime time.Duration) {
	for i, km := 0, 25.0; km < 700; i, km = i+1, km+25 {
		services = append(services, at(fmt.Sprintf("s%03.0f", km), km, i+1))
	}
	return services, 700_000, 7 * time.Hour
}

// byName finds services by slug, for pinning.
func byName(services []RouteService, slugs ...string) []RouteService {
	var out []RouteService
	for _, slug := range slugs {
		for _, s := range services {
			if s.Slug == slug {
				out = append(out, s)
			}
		}
	}
	return out
}

func describePlan(stops []Stop) []string {
	var out []string
	for _, s := range stops {
		switch {
		case s.Gap:
			out = append(out, "gap@"+s.At.String())
		case s.Pinned:
			out = append(out, "pin:"+s.Service.Slug+"@"+s.At.String())
		default:
			out = append(out, s.Service.Slug+"@"+s.At.String())
		}
	}
	return out
}

func TestPlan(t *testing.T) {
	services, meters, routeTime := everyQuarterHour()
	every := 150 * time.Minute // ±37.5 min windows
	tests := []struct {
		name string
		pins []string
		want []string
	}{
		{
			// Targets 2h30 then 4h30 (from the 2h stop); the window's
			// earliest service wins. 6h30's window holds the destination.
			name: "no pins is Schedule",
			want: []string{"s200@2h0m0s", "s400@4h0m0s"},
		},
		{
			// The example that motivated this: picking a stop an hour in
			// replans everything after it from there (3h30, then 5h30).
			name: "a pin an hour in replans the rest",
			pins: []string{"s100"},
			want: []string{"pin:s100@1h0m0s", "s300@3h0m0s", "s500@5h0m0s"},
		},
		{
			// A pick is the stop it was picked as: nothing is added before
			// it, even though 3h is past the 2h30 interval (and its leeway).
			name: "a pick beyond the interval is still the first stop",
			pins: []string{"s300"},
			want: []string{"pin:s300@3h0m0s", "s500@5h0m0s"},
		},
		{
			name: "nothing is added before a pin",
			pins: []string{"s450"},
			want: []string{"pin:s450@4h30m0s"},
		},
		{
			// ...nor between pins: the pins are the itinerary up to the last.
			name: "pins come out in journey order whatever order they're given",
			pins: []string{"s600", "s100", "s100"},
			want: []string{"pin:s100@1h0m0s", "pin:s600@6h0m0s"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := describePlan(Plan(services, byName(services, tt.pins...), meters, routeTime, every))
			if strings.Join(got, " ") != strings.Join(tt.want, " ") {
				t.Errorf("got  %v\nwant %v", got, tt.want)
			}
		})
	}
}

func TestPlanWithoutSchedule(t *testing.T) {
	services, meters, routeTime := everyQuarterHour()
	got := describePlan(Plan(services, byName(services, "s300"), meters, routeTime, 0))
	if want := []string{"pin:s300@3h0m0s"}; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("no schedule, one pin: got %v, want %v", got, want)
	}
	if got := Plan(services, nil, meters, routeTime, 0); got != nil {
		t.Errorf("no schedule, no pins: got %v, want nothing", describePlan(got))
	}
}

// TestPlanGapsWithinSegment checks gaps are still reported, per segment.
func TestPlanGapsWithinSegment(t *testing.T) {
	services := []RouteService{at("early", 100, 1), at("late", 650, 2)}
	got := describePlan(Plan(services, byName(services, "early"), 700_000, 7*time.Hour, 2*time.Hour))
	want := []string{"pin:early@1h0m0s", "gap@3h0m0s", "gap@5h0m0s"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestPlanOptions checks each stop offers everything between its
// neighbouring pins, in journey order, including itself.
func TestPlanOptions(t *testing.T) {
	services, meters, routeTime := everyQuarterHour()
	stops := Plan(services, byName(services, "s100", "s400"), meters, routeTime, 150*time.Minute)
	optionSlugs := func(s Stop) []string {
		var out []string
		for _, o := range s.Options {
			out = append(out, o.Service.Slug)
		}
		return out
	}
	// Plan: pin s100 @1h, pin s400 @4h, and nothing after: from 4h the next
	// target is 6h30, and the 7h arrival is within its window.
	got := describePlan(stops)
	if strings.Join(got, " ") != "pin:s100@1h0m0s pin:s400@4h0m0s" {
		t.Fatalf("plan = %v", got)
	}
	first := optionSlugs(stops[0]) // departure .. next pin (s400), so 25..375 km
	if len(first) != 15 || first[0] != "s025" || first[14] != "s375" {
		t.Errorf("first pin's options = %v, want s025..s375 (itself included, s400 not)", first)
	}
	last := optionSlugs(stops[1]) // previous pin (s100) .. destination
	if len(last) != 23 || last[0] != "s125" || last[len(last)-1] != "s675" {
		t.Errorf("last pin's options = %v, want s125..s675", last)
	}
	for _, s := range stops {
		for i := 1; i < len(s.Options); i++ {
			if s.Options[i].At < s.Options[i-1].At {
				t.Fatalf("options out of journey order: %v", optionSlugs(s))
			}
		}
	}

	// An automatic stop after the last pin offers what's between that pin
	// and the destination.
	stops = Plan(services, byName(services, "s100"), meters, routeTime, 150*time.Minute)
	if got := describePlan(stops); strings.Join(got, " ") != "pin:s100@1h0m0s s300@3h0m0s s500@5h0m0s" {
		t.Fatalf("plan = %v", got)
	}
	auto := optionSlugs(stops[1])
	if len(auto) != 23 || auto[0] != "s125" || auto[len(auto)-1] != "s675" {
		t.Errorf("automatic stop's options = %v, want s125..s675", auto)
	}
}

// TestPlanPinsSkipFilters checks a pinned service the filters dropped (so
// not among the candidates) is still planned around.
func TestPlanPinsSkipFilters(t *testing.T) {
	candidates := []RouteService{at("a", 300, 1), at("b", 500, 2)}
	filteredOut := at("chosen-anyway", 100, 0)
	got := describePlan(Plan(candidates, []RouteService{filteredOut}, 600_000, 6*time.Hour, 2*time.Hour))
	if want := "pin:chosen-anyway@1h0m0s a@3h0m0s b@5h0m0s"; strings.Join(got, " ") != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestFindPins(t *testing.T) {
	rankedCopy := at("kept", 100, 3)
	rankedCopy.Reasons = []string{"Rated 4.0"}
	ranked := []RouteService{rankedCopy}
	near := []RouteService{at("kept", 100, 0), at("filtered-out", 200, 0)}
	pinned, missing := FindPins([]string{"filtered-out", "kept", "elsewhere"}, ranked, near)
	if len(pinned) != 2 || pinned[0].Slug != "filtered-out" || pinned[1].Slug != "kept" {
		t.Fatalf("pinned = %v", describePlan([]Stop{{Service: pinned[0]}}))
	}
	if pinned[1].Rank != 3 || len(pinned[1].Reasons) != 1 {
		t.Errorf("kept pin should be the ranked copy, got rank %d reasons %v", pinned[1].Rank, pinned[1].Reasons)
	}
	if !reflect.DeepEqual(missing, []string{"elsewhere"}) {
		t.Errorf("missing = %q, want [elsewhere]", missing)
	}
}

// TestPlanOptionsStartAfterPreviousStop is a regression test: an automatic
// stop offered services before the automatic stop above it, and picking
// one put it ahead of the stop the traveller was keeping.
func TestPlanOptionsStartAfterPreviousStop(t *testing.T) {
	services, meters, routeTime := everyQuarterHour()
	stops := Plan(services, nil, meters, routeTime, 150*time.Minute) // s200 @2h, s400 @4h
	if got := describePlan(stops); strings.Join(got, " ") != "s200@2h0m0s s400@4h0m0s" {
		t.Fatalf("plan = %v", got)
	}
	second := stops[1].Options
	if len(second) == 0 || second[0].Service.Slug != "s225" {
		t.Errorf("second stop's options start at %v, want s225 (just after stop 1, s200)", second[0].Service.Slug)
	}
	if first := stops[0].Options; first[0].Service.Slug != "s025" {
		t.Errorf("first stop's options start at %v, want s025", first[0].Service.Slug)
	}
}
