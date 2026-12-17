package planner

import "time"

// Stop is one entry in the itinerary: a chosen service, or a gap where the
// traveller wanted a stop and nothing suitable was within reach.
type Stop struct {
	Target  time.Duration // when, from departure, a stop was wanted
	At      time.Duration // when the chosen service is reached; Target for a gap
	Service RouteService  // the chosen service; zero for a gap
	Gap     bool
}

// Schedule plans a stop roughly every `every` of driving along a route of
// routeMeters taking routeTime. services must already be filtered and
// ranked (see Filter and Rank); the best-ranked one in each window wins.
//
// The first stop is aimed at `every` after departure, and each later one at
// `every` after the stop actually chosen, because that's how a drive feels.
// A stop counts if it is within a quarter of `every` either side of its
// target (±30 min at 2 h). When nothing is, the gap is reported and the next
// target moves on from the gap's target, as if the traveller had stopped
// there anyway. No stop is planned once the destination itself is within
// the window: arriving is the stop.
//
// Time along the route is distance along it, scaled by the route's average
// speed. Crude: it ignores slow and fast stretches and time of day, and
// doesn't add time for the stops themselves.
//
// It returns nil if every is zero or negative (no schedule wanted) or the
// route has no length.
func Schedule(services []RouteService, routeMeters float64, routeTime, every time.Duration) []Stop {
	if every <= 0 || routeMeters <= 0 {
		return nil
	}
	slack := ScheduleSlack(every)
	var stops []Stop
	prev := time.Duration(0)
	for {
		target := prev + every
		if routeTime <= target+slack {
			return stops
		}
		best, at, found := bestInWindow(services, routeMeters, routeTime, target-slack, target+slack)
		if !found {
			stops = append(stops, Stop{Target: target, At: target, Gap: true})
			prev = target
			continue
		}
		stops = append(stops, Stop{Target: target, At: at, Service: best})
		prev = at
	}
}

// Leg is the drive to one itinerary entry from the last stop actually
// made (or from departure, if none yet), and how far along the whole route
// the entry is. Gaps aren't stops, so a leg never starts at one.
type Leg struct {
	Time    time.Duration
	Meters  float64
	Percent float64 // of the route's distance, where the entry is
}

// KM is Meters in kilometres, for display.
func (l Leg) KM() float64 {
	return l.Meters / 1000
}

// Legs returns one Leg per entry in stops, then one more for the
// destination. A gap is placed where its target time falls on the route,
// at the route's average speed (the same assumption Schedule makes).
func Legs(stops []Stop, routeMeters float64, routeTime time.Duration) []Leg {
	legs := make([]Leg, 0, len(stops)+1)
	var fromTime time.Duration
	var fromMeters float64
	leg := func(at time.Duration, along float64) Leg {
		l := Leg{Time: at - fromTime, Meters: along - fromMeters}
		if routeMeters > 0 {
			l.Percent = 100 * along / routeMeters
		}
		return l
	}
	for _, st := range stops {
		if st.Gap {
			along := 0.0
			if routeTime > 0 {
				along = routeMeters * float64(st.Target) / float64(routeTime)
			}
			legs = append(legs, leg(st.Target, along))
			continue
		}
		legs = append(legs, leg(st.At, st.Service.AlongMeters))
		fromTime, fromMeters = st.At, st.Service.AlongMeters
	}
	return append(legs, leg(routeTime, routeMeters))
}

// ScheduleSlack is how far either side of its target a stop may be.
func ScheduleSlack(every time.Duration) time.Duration {
	return every / 4
}

// bestInWindow returns the best-ranked service reached between from and to,
// and when it's reached.
func bestInWindow(services []RouteService, routeMeters float64, routeTime, from, to time.Duration) (best RouteService, at time.Duration, found bool) {
	for _, s := range services {
		t := timeAlong(s.AlongMeters, routeMeters, routeTime)
		if t < from || t > to {
			continue
		}
		if !found || s.Rank < best.Rank {
			best, at, found = s, t, true
		}
	}
	return best, at, found
}

// timeAlong estimates when a point alongMeters into the route is reached,
// assuming a constant average speed.
func timeAlong(alongMeters, routeMeters float64, routeTime time.Duration) time.Duration {
	return time.Duration(float64(routeTime) * alongMeters / routeMeters)
}
