package planner

import "time"

// Preferences is what the traveller cares about on one journey. Every
// planning decision that depends on the user reads it from here, passed in
// explicitly, never from request or session state: that keeps the planner
// testable with plain values, and lets something other than a web form (a
// saved profile, a CLI's flags) fill it in later.
//
// The zero value means "no preferences": nothing required or preferred.
type Preferences struct {
	Fuel    Want
	EV      Want
	DogWalk Want

	// Detour includes stops off the route (within a few km), not just those
	// on it. Off by default: most journeys want on-route stops only.
	Detour bool

	// StopEvery is how much driving the traveller wants between stops; see
	// Schedule. Zero means no schedule. The web form defaults it to 2 h, but
	// the zero value stays "no preferences" here.
	StopEvery time.Duration

	// Brands, if any, are coffee or food chains (see DefaultBrands): only
	// services with at least one of them are kept.
	Brands []Brand

	// CateringOnly drops stops with no catering: petrol stations that MSO
	// lists alongside real service areas (their coffee machines and food
	// counters are listed under the forecourt, not as catering), and sites
	// that haven't opened yet, which have no facilities at all. The web form
	// turns it on unless the traveller asks for petrol stations too.
	CateringOnly bool

	// MainRoadOnly drops services MSO lists as off the carriageway, at a
	// junction ("Offline services"), reached via the slip road and public
	// roads. Ones MSO doesn't classify are kept. The web form turns it on
	// unless the traveller asks for junction services too.
	MainRoadOnly bool
}

// Want is how much the traveller cares about one facility.
type Want int

const (
	DontCare Want = iota
	Prefer        // nice to have: ranks stops that have it higher
	Require       // must have: stops without it are dropped
)

// String is the form/query-string spelling, also used by the template to
// mark the selected option.
func (w Want) String() string {
	switch w {
	case Prefer:
		return "prefer"
	case Require:
		return "require"
	default:
		return "any"
	}
}
