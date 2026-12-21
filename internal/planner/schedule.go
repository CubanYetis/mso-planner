package planner

import (
	"sort"
	"time"
)

// Stop is one entry in the itinerary: a chosen service, or a gap where the
// traveller wanted a stop and nothing suitable was within reach.
type Stop struct {
	Target  time.Duration // when, from departure, a stop was wanted
	At      time.Duration // when the chosen service is reached; Target for a gap
	Service RouteService  // the chosen service; zero for a gap
	Gap     bool

	// Pinned means the traveller chose this stop (see Plan).
	Pinned bool
	// Options are what the traveller could pick here instead, in journey
	// order: every candidate between the neighbouring pinned stops (or
	// departure and destination), including this stop's own service.
	Options []Option
}

// Option is a service a stop could be swapped for, and when it's reached.
type Option struct {
	Service RouteService
	At      time.Duration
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
// route has no length. See Plan for the same with stops the traveller chose.
func Schedule(services []RouteService, routeMeters float64, routeTime, every time.Duration) []Stop {
	return Plan(services, nil, routeMeters, routeTime, every)
}

// Plan is Schedule with stops the traveller has chosen ("pins"). The pins
// are the itinerary up to the last of them, exactly as chosen: nothing is
// added before or between them, so a stop picked as "stop 1" is stop 1 even
// if it's further in than the interval would allow. After the last pin,
// Schedule's rule plans the rest from there: pick a stop an hour in on a
// 2h30 schedule, and the stops after it move to 3h30, 6h, and so on.
//
// (The web keeps the automatic stops above a newly picked one by pinning
// them too, so picking stop 2 leaves stop 1 as it was.)
//
// candidates are the filtered, ranked services stops are chosen from (see
// Filter and Rank). pinned are services on the route the traveller chose;
// they may be ones the filters would drop, since an explicit choice wins.
// With no pins this is exactly Schedule. With no schedule (every <= 0) the
// itinerary is just the pins.
func Plan(candidates, pinned []RouteService, routeMeters float64, routeTime, every time.Duration) []Stop {
	if routeMeters <= 0 {
		return nil
	}
	at := func(s RouteService) time.Duration { return timeAlong(s.AlongMeters, routeMeters, routeTime) }

	// Pins in journey order, each once; they're never chosen automatically
	// elsewhere.
	var pins []RouteService
	isPinned := map[string]bool{}
	for _, p := range pinned {
		if !isPinned[p.Slug] {
			isPinned[p.Slug] = true
			pins = append(pins, p)
		}
	}
	sort.SliceStable(pins, func(i, j int) bool { return pins[i].AlongMeters < pins[j].AlongMeters })
	var free []RouteService
	for _, c := range candidates {
		if !isPinned[c.Slug] {
			free = append(free, c)
		}
	}

	var stops []Stop
	start := time.Duration(0)
	for _, p := range pins {
		stops = append(stops, Stop{Target: at(p), At: at(p), Service: p, Pinned: true})
		start = at(p)
	}
	stops = append(stops, scheduleSegment(free, routeMeters, routeTime, start, routeTime, every)...)
	addOptions(stops, free, at, routeTime)
	return stops
}

// FindPins picks the route service each chosen slug refers to: the ranked
// copy if the filters kept it (so it carries its rank and badges), else the
// unfiltered one, since a choice wins over the filters. Slugs that aren't
// near the route at all come back in missing, in order.
func FindPins(slugs []string, ranked, near []RouteService) (pinned []RouteService, missing []string) {
	find := func(list []RouteService, slug string) (RouteService, bool) {
		for _, s := range list {
			if s.Slug == slug {
				return s, true
			}
		}
		return RouteService{}, false
	}
	for _, slug := range slugs {
		if s, ok := find(ranked, slug); ok {
			pinned = append(pinned, s)
		} else if s, ok := find(near, slug); ok {
			pinned = append(pinned, s)
		} else {
			missing = append(missing, slug)
		}
	}
	return pinned, missing
}

// scheduleSegment applies Schedule's rule to the stretch from start to end:
// the first target is start + every, each next one every after the stop
// chosen, and it ends once end is inside the window. Only services between
// start and end are considered.
func scheduleSegment(services []RouteService, routeMeters float64, routeTime, start, end, every time.Duration) []Stop {
	if every <= 0 {
		return nil
	}
	slack := ScheduleSlack(every)
	var stops []Stop
	prev := start
	for {
		target := prev + every
		if end <= target+slack {
			return stops
		}
		best, at, found := bestInWindow(services, routeMeters, routeTime, max(target-slack, start), min(target+slack, end))
		if !found {
			stops = append(stops, Stop{Target: target, At: target, Gap: true})
			prev = target
			continue
		}
		stops = append(stops, Stop{Target: target, At: at, Service: best})
		prev = at
	}
}

// addOptions fills in each stop's Options: the free candidates strictly
// after the stop before it (chosen or automatic; picking a stop keeps the
// automatic ones above it, so nothing may be offered ahead of them) and
// before the next chosen stop (or departure and destination), plus the
// stop's own service if it's pinned, in journey order.
func addOptions(stops []Stop, free []RouteService, at func(RouteService) time.Duration, routeTime time.Duration) {
	for i := range stops {
		lo, hi := time.Duration(0), routeTime
		for j := i - 1; j >= 0; j-- {
			if !stops[j].Gap {
				lo = stops[j].At
				break
			}
		}
		for j := i + 1; j < len(stops); j++ {
			if stops[j].Pinned {
				hi = stops[j].At
				break
			}
		}
		var opts []Option
		for _, c := range free {
			if t := at(c); t > lo && t < hi {
				opts = append(opts, Option{Service: c, At: t})
			}
		}
		if stops[i].Pinned {
			opts = append(opts, Option{Service: stops[i].Service, At: stops[i].At})
		}
		sort.SliceStable(opts, func(a, b int) bool { return opts[a].At < opts[b].At })
		stops[i].Options = opts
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
