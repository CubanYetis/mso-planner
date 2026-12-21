package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BigRedS/mso-planner/internal/db"
	"github.com/BigRedS/mso-planner/internal/geo"
	"github.com/BigRedS/mso-planner/internal/models"
	"github.com/BigRedS/mso-planner/internal/planner"
)

const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 15 * time.Second
	// Planning a route makes two sequential geocode calls plus one routing
	// call, each with its own ~12s upstream timeout, so this needs headroom.
	writeTimeout = 40 * time.Second
	// requestTimeout bounds everything one page load does (database,
	// geocoding, routing). It's under writeTimeout so the handler gives up
	// and can say so before the server cuts the connection.
	requestTimeout  = 35 * time.Second
	idleTimeout     = 2 * time.Minute
	shutdownTimeout = 10 * time.Second
)

//go:embed templates/*.html
var templatesFS embed.FS

var templates = template.Must(template.New("page").Funcs(template.FuncMap{
	"join": strings.Join,
	"yesno": func(v bool) string {
		if v {
			return "Yes"
		}
		return "No"
	},
	"hm": formatHM,
}).ParseFS(templatesFS, "templates/*.html"))

// defaultLimit is how many services the list shows unless asked otherwise.
const defaultLimit = 200

// searchFilters are the non-preference search fields: where from and to,
// and the narrowing options for browsing without a route.
type searchFilters struct {
	Road      string
	Operators []string // see db.ListServicesOptions
	// AvoidOperators: skip services run by Operators, rather than keep
	// only those. The default, as avoiding a chain is the usual reason.
	AvoidOperators bool
	Start          string
	End            string
	Limit          int

	// StartPick and EndPick hold a place the traveller chose from the
	// alternatives offered, as formatPick writes it; see parsePick.
	StartPick string
	EndPick   string

	// PinsFor ties chosen stops to the journey they were chosen for (see
	// pinsFor): pins are only honoured while From and To are unchanged.
	PinsFor string
}

type routeData struct {
	Start       string
	End         string
	StartLat    float64
	StartLon    float64
	EndLat      float64
	EndLon      float64
	Geometry    []geo.Point
	Roads       []string
	Distance    float64
	Duration    float64
	DistanceKM  float64
	DurationHrs float64
}

// Time is the route's driving time, as OSRM estimated it.
func (r routeData) Time() time.Duration {
	return time.Duration(r.Duration * float64(time.Second))
}

// pageData is everything index.html renders.
type pageData struct {
	Filters       searchFilters
	OptionsSet    []string // options changed from their defaults, for the Options heading
	OperatorOpts  []option
	DefaultLimit  int // so the template can tell whether Limit was set
	BrandGroups   []brandGroup
	Brands        []string // chosen brands, for the dropdown's heading
	PrefControls  []prefControl
	Detour        bool
	Petrol        bool     // include petrol-station stops (the opt-in checkbox)
	Junction      bool     // include services at junctions (the opt-in checkbox)
	DroppedPins   []string // chosen stops not on this route, by name
	Pins          []string // chosen stops, carried as hidden fields when there is no itinerary to show them
	StopEvery     time.Duration
	StopEveryOpts []option
	StopSlack     time.Duration // how far either side of a target a stop may be
	Itinerary     []itineraryRow
	Arrival       planner.Leg    // the final leg, to the destination
	StopNumbers   map[string]int // slug -> stop number, to mark table rows
	Services      []planner.RouteService
	Error         string
	Route         routeData
	From, To      endpoint
	FromAlts      []altLink // other places "From" could have meant
	ToAlts        []altLink
	MapPoints     []mapPoint
	RouteError    string
}

// main configures the application dependencies and starts the HTTP server. It
// shuts down gracefully on SIGINT/SIGTERM, finishing in-flight requests
// before the process exits.
func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	dsn := os.Getenv("MSO_DB_DSN")
	if dsn == "" {
		logger.Error("MSO_DB_DSN environment variable is required")
		os.Exit(1)
	}

	geoCfg, err := geo.ConfigFromEnv()
	if err != nil {
		logger.Error(err.Error())
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		logger.Error("database connection failed", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	// In read-only mode the web connects as a role that can only read, so
	// a bug in the public-facing part can't be used to change anything. The
	// scraper owns the schema and runs the migrations; place searches are
	// cached in memory instead of in Postgres.
	geoCache := pool
	if readOnly(os.Getenv("MSO_READ_ONLY")) {
		logger.Info("read-only: not migrating, caching place searches in memory")
		geoCache = nil
	} else {
		logger.Info("running migrations")
		if err := pool.Migrate(ctx); err != nil {
			logger.Error("migration failed", "error", err)
			os.Exit(1)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", makeHandler(pool, geo.NewGeocoder(geoCfg, geoCache), geo.NewRouter(geoCfg), planner.DefaultBrands()))
	mux.HandleFunc("/healthz", makeHealthzHandler(pool))
	mux.HandleFunc("/favicon.ico", http.NotFound)
	mux.HandleFunc("/robots.txt", robotsTxt)

	addr := ":8080"
	if port := os.Getenv("PORT"); port != "" {
		addr = ":" + port
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", addr)
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server failed", "error", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		logger.Info("shutting down: signal received")
		stop() // restore default signal behaviour so a second signal force-quits

		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
			os.Exit(1)
		}
		logger.Info("shut down cleanly")
	}
}

// pinger is satisfied by *db.Pool; declared narrowly here so /healthz is
// testable without a real database.
type pinger interface {
	Ping(ctx context.Context) error
}

// makeHealthzHandler reports whether the database is reachable. It is meant
// for a Kubernetes liveness/readiness probe.
func makeHealthzHandler(p pinger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := p.Ping(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, "database unreachable: %v\n", err)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ok")
	}
}

// makeHandler builds the page handler with its database and geo clients.
func makeHandler(pool *db.Pool, gc *geo.Geocoder, rt *geo.Router, brands []planner.Brand) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		filters := parseFilters(r)
		prefs := parsePreferences(r.URL.Query(), brands)
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()

		var route routeData
		var routeError string
		var from, to endpoint
		var pins []string // stops the traveller chose, by slug
		var fromAlts, toAlts []altLink
		if filters.Start != "" && filters.End != "" {
			var fromErr, toErr error
			from, fromErr = resolveEnd(ctx, gc, filters.Start, filters.StartPick)
			to, toErr = resolveEnd(ctx, gc, filters.End, filters.EndPick)
			switch {
			case fromErr != nil || toErr != nil:
				var msgs []string
				if fromErr != nil {
					msgs = append(msgs, "From: "+fromErr.Error())
				}
				if toErr != nil {
					msgs = append(msgs, "To: "+toErr.Error())
				}
				routeError = strings.Join(msgs, ". ")
			default:
				// Show what was matched, and keep it on the next search.
				// Done before routing, so that if the best match can't be
				// routed to, the alternatives are still offered. A place
				// with no label (Nominatim gave no name) keeps what was
				// typed, rather than blanking the box.
				if from.Place.Label == "" {
					from.Place.Label = filters.Start
				}
				if to.Place.Label == "" {
					to.Place.Label = filters.End
				}
				filters.Start, filters.StartPick = from.Place.Label, formatPick(from.Place)
				filters.End, filters.EndPick = to.Place.Label, formatPick(to.Place)
				fromAlts, toAlts = altLinks(r.URL.Query(), filters, from, to)
				// Chosen stops belong to this journey: a new From or To
				// (including via a "Not this?" link) starts afresh.
				filters.PinsFor = pinsFor(from.Place, to.Place)
				pins = pinsFromQuery(r.URL.Query(), filters.PinsFor)

				var err error
				route, err = planRoute(ctx, rt, from.Place, to.Place)
				if err != nil {
					routeError = fmt.Sprintf("route error: %v", err)
				}
			}
		}

		// The limit applies to the final results (see selectServices), not to the
		// candidates: limiting by name in SQL first would spend the slots on
		// services that the route match or the preferences then drop.
		// The form's part of the page, so an error page still shows the
		// search (journey, options and chosen stops) to try again with.
		page := pageData{
			Filters:       filters,
			OptionsSet:    optionsSet(prefs, filters),
			OperatorOpts:  operatorOptions(nil, filters.Operators),
			DefaultLimit:  defaultLimit,
			BrandGroups:   brandGroups(brands, prefs.Brands),
			Brands:        brandNames(prefs.Brands),
			PrefControls:  prefControls(prefs),
			Detour:        prefs.Detour,
			Petrol:        !prefs.CateringOnly,
			Junction:      !prefs.MainRoadOnly,
			StopEvery:     prefs.StopEvery,
			StopEveryOpts: stopEveryOptions(prefs.StopEvery),
			StopSlack:     planner.ScheduleSlack(prefs.StopEvery),
			Pins:          pins,
			From:          from,
			To:            to,
			FromAlts:      fromAlts,
			ToAlts:        toAlts,
			RouteError:    routeError,
		}

		operators, err := pool.Operators(ctx)
		if err != nil {
			page.Error = fmt.Sprintf("could not load operators: %v", err)
			renderTemplate(w, page)
			return
		}
		page.OperatorOpts = operatorOptions(operators, filters.Operators)

		// With a route, candidates are whatever lies near it, not services on
		// roads the route names: MSO files some services under a road other
		// than the one a route reports (the M42's under "A42", say), and the
		// geometry decides properly anyway (see selectServices).
		var near *models.Bounds
		var include []string
		if len(route.Geometry) > 0 {
			b := planner.RouteBounds(route.Geometry)
			near = &b
			// Only with a route: without one there's no itinerary for a
			// choice to be part of, and the plain list keeps its filters.
			include = pins
		}
		listed, err := pool.ListServices(ctx, db.ListServicesOptions{
			Road:           filters.Road,
			Near:           near,
			Include:        include, // chosen stops win over the filters
			Operators:      filters.Operators,
			AvoidOperators: filters.AvoidOperators,
			// planner.Filter below is what decides; this only stops the SQL
			// LIMIT being spent on services that would be filtered out anyway.
			WithFuel: prefs.Fuel == planner.Require,
			WithEV:   prefs.EV == planner.Require,
			Limit:    db.MaxListLimit,
		})
		if err != nil {
			page.Error = fmt.Sprintf("could not load services: %v", err)
			renderTemplate(w, page)
			return
		}

		services, itinerary, dropped := selectServices(listed, route, prefs, filters.Limit, pins)
		legs := planner.Legs(itinerary, route.Distance, route.Time())
		rows, stopNumbers := numberStops(itinerary, legs)
		var points []mapPoint
		if len(route.Geometry) > 0 {
			points = mapPoints(services, stopNumbers, itinerary)
		}

		page.Itinerary = rows
		page.Arrival = legs[len(legs)-1]
		page.StopNumbers = stopNumbers
		page.Services = services
		page.Route = route
		page.MapPoints = points
		page.DroppedPins = dropped
		renderTemplate(w, page)
	}
}

// parseFilters reads the search filters from the query string.
func parseFilters(r *http.Request) searchFilters {
	query := r.URL.Query()
	limit := defaultLimit
	if v := query.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}

	return searchFilters{
		Road:      strings.ToUpper(strings.TrimSpace(query.Get("road"))),
		Operators: nonEmpty(query["operator"]),
		// Anything but "only" avoids: that's the usual reason to pick one.
		AvoidOperators: query.Get("operator_mode") != "only",
		Start:          strings.TrimSpace(query.Get("start")),
		StartPick:      query.Get("start_pick"),
		EndPick:        query.Get("end_pick"),
		End:            strings.TrimSpace(query.Get("end")),
		Limit:          limit,
	}
}

// prefControl is one facility's don't care/prefer/require select on the
// search form.
type prefControl struct {
	Name  string // query parameter, as read by parsePreferences
	Label string
	Value planner.Want
}

func prefControls(p planner.Preferences) []prefControl {
	return []prefControl{
		{"fuel", "Fuel", p.Fuel},
		{"ev", "EV charging", p.EV},
		{"dog", "Dog walk", p.DogWalk},
	}
}

// parsePreferences reads the traveller's preferences from the search form:
// "prefer" or "require" per facility, anything else meaning don't care.
// "on" and "1" mean require, so links from when these were checkboxes still
// work. detour is a checkbox, so "on" when ticked and absent otherwise.
func parsePreferences(query url.Values, brands []planner.Brand) planner.Preferences {
	return planner.Preferences{
		Fuel:    parseWant(query.Get("fuel")),
		EV:      parseWant(query.Get("ev")),
		DogWalk: parseWant(query.Get("dog")),
		Brands:  parseBrands(query["brand"], brands),
		// A checkbox to opt in, so the default (hide petrol stations) needs
		// nothing in the URL: browsers send nothing for an unticked box.
		CateringOnly: query.Get("petrol") != "on",
		// Opt-in for the same reason.
		MainRoadOnly: query.Get("junction") != "on",
		Detour:       query.Get("detour") == "on",

		StopEvery: parseStopEvery(query.Get("every")),
	}
}

// stopEveryChoices are the intervals the form offers. Free entry would need
// validating; a short list can't be wrong.
var stopEveryChoices = []time.Duration{
	time.Hour,
	90 * time.Minute,
	2 * time.Hour,
	150 * time.Minute,
	3 * time.Hour,
}

const defaultStopEvery = 2 * time.Hour

// parseStopEvery reads the "every" select: minutes from stopEveryChoices, or
// "off" for no schedule. Anything else, including a missing value, gets the
// default, so a schedule is planned unless the traveller turns it off.
func parseStopEvery(v string) time.Duration {
	if v == "off" {
		return 0
	}
	minutes, err := strconv.Atoi(v)
	if err != nil {
		return defaultStopEvery
	}
	for _, d := range stopEveryChoices {
		if d == time.Duration(minutes)*time.Minute {
			return d
		}
	}
	return defaultStopEvery
}

// option is one <option> of a select built in Go rather than the template.
type option struct {
	Value    string
	Label    string
	Selected bool
}

func stopEveryOptions(current time.Duration) []option {
	opts := []option{{Value: "off", Label: "No schedule", Selected: current == 0}}
	for _, d := range stopEveryChoices {
		opts = append(opts, option{
			Value:    strconv.Itoa(int(d.Minutes())),
			Label:    formatHM(d),
			Selected: d == current,
		})
	}
	return opts
}

// itineraryRow is a planned stop with its number and leg, for display;
// gaps aren't stops, so they get no number.
type itineraryRow struct {
	planner.Stop
	Number int
	Leg    planner.Leg
}

// numberStops numbers the chosen stops 1, 2, 3... and maps each chosen
// service's slug to its number, so the table can mark it. legs is
// planner.Legs for the itinerary; each row gets its own.
func numberStops(itinerary []planner.Stop, legs []planner.Leg) ([]itineraryRow, map[string]int) {
	rows := make([]itineraryRow, len(itinerary))
	numbers := map[string]int{}
	n := 0
	for i, st := range itinerary {
		rows[i] = itineraryRow{Stop: st, Leg: legs[i]}
		if !st.Gap {
			n++
			rows[i].Number = n
			numbers[st.Service.Slug] = n
		}
	}
	return rows, numbers
}

// formatHM writes a duration as drivers say it: "45m", "2h", "1h30".
func formatHM(d time.Duration) string {
	d = d.Round(time.Minute)
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	switch {
	case h == 0:
		return fmt.Sprintf("%dm", m)
	case m == 0:
		return fmt.Sprintf("%dh", h)
	default:
		return fmt.Sprintf("%dh%02d", h, m)
	}
}

func parseWant(v string) planner.Want {
	switch v {
	case "prefer":
		return planner.Prefer
	case "require", "on", "1":
		return planner.Require
	default:
		return planner.DontCare
	}
}

// endpoint is one end of the journey: what the traveller typed, the place
// it was taken to mean, and the other places it might have meant.
type endpoint struct {
	Typed        string
	Place        geo.Place
	Alternatives []geo.Place // best first; none when the place was picked
}

// resolveEnd finds the place for one end of the journey. A pick (see
// parsePick) that still matches the typed text is used as is; otherwise
// the text is searched for, and the best match used.
func resolveEnd(ctx context.Context, gc *geo.Geocoder, typed, pick string) (endpoint, error) {
	if p, ok := parsePick(pick, typed); ok {
		return endpoint{Typed: typed, Place: p}, nil
	}
	places, err := gc.Search(ctx, typed)
	if errors.Is(err, geo.ErrNoResults) {
		return endpoint{}, fmt.Errorf("couldn't find %q. Try just the place's name (\"Donington Park\" rather than \"Donington race circuit\"), a town, or a postcode", typed)
	}
	if err != nil {
		return endpoint{}, fmt.Errorf("couldn't look up %q: %w", typed, err)
	}
	return endpoint{Typed: typed, Place: places[0], Alternatives: places[1:]}, nil
}

// formatPick writes a chosen place into a query parameter: "lat,lon,label".
func formatPick(p geo.Place) string {
	return fmt.Sprintf("%.6f,%.6f,%s", p.Lat, p.Lon, p.Label)
}

// parsePick reads a formatPick value back. It only counts while typed is
// still the place's label: once the traveller edits the box, they mean
// something new and it's searched for afresh. That keeps a choice across
// searches without any JavaScript to clear it.
func parsePick(v, typed string) (geo.Place, bool) {
	parts := strings.SplitN(v, ",", 3)
	if len(parts) != 3 || parts[2] != typed {
		return geo.Place{}, false
	}
	lat, err1 := strconv.ParseFloat(parts[0], 64)
	lon, err2 := strconv.ParseFloat(parts[1], 64)
	// ParseFloat accepts "NaN", which every range check below lets through.
	if err1 != nil || err2 != nil || math.IsNaN(lat) || math.IsNaN(lon) ||
		lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return geo.Place{}, false
	}
	return geo.Place{Label: parts[2], Lat: lat, Lon: lon}, true
}

// altLink is a "did you mean" link: the same search, with one end swapped
// for another candidate.
type altLink struct {
	Label string
	URL   string
}

// altLinks builds the links for each end's alternatives. Each link keeps
// every other parameter of the search, and pins both ends (the unchanged
// one to what it already resolved to), so following it re-plans without
// searching again.
func altLinks(query url.Values, filters searchFilters, from, to endpoint) (fromAlts, toAlts []altLink) {
	link := func(end string, p geo.Place) altLink {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		q.Set("start", filters.Start)
		q.Set("start_pick", filters.StartPick)
		q.Set("end", filters.End)
		q.Set("end_pick", filters.EndPick)
		q.Set(end, p.Label)
		q.Set(end+"_pick", formatPick(p))
		return altLink{Label: p.Label, URL: "/?" + q.Encode()}
	}
	for _, p := range from.Alternatives {
		fromAlts = append(fromAlts, link("start", p))
	}
	for _, p := range to.Alternatives {
		toAlts = append(toAlts, link("end", p))
	}
	return fromAlts, toAlts
}

// planRoute requests a driving route between two places.
func planRoute(ctx context.Context, rt *geo.Router, from, to geo.Place) (routeData, error) {
	r, err := rt.Route(ctx, geo.Point{Lat: from.Lat, Lon: from.Lon}, geo.Point{Lat: to.Lat, Lon: to.Lon})
	if err != nil {
		return routeData{}, err
	}

	return routeData{
		Start:       from.Label,
		End:         to.Label,
		StartLat:    from.Lat,
		StartLon:    from.Lon,
		EndLat:      to.Lat,
		EndLon:      to.Lon,
		Geometry:    r.Geometry,
		Roads:       planner.ExtractRoadNames(r.Steps),
		Distance:    r.Distance,
		Duration:    r.Duration,
		DistanceKM:  r.Distance / 1000,
		DurationHrs: r.Duration / 3600,
	}, nil
}

func renderTemplate(w http.ResponseWriter, data pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := templates.ExecuteTemplate(w, "index.html", data); err != nil {
		http.Error(w, "template rendering failed", http.StatusInternalServerError)
		slog.Error("template rendering failed", "error", err)
	}
}

// selectServices turns the candidate services into the table's rows and the
// itinerary, applying limit last so that it can't cut anything the earlier
// steps would have kept.
//
// With a route, only the honest answer will do: if nothing matches, the table
// is empty rather than silently reverting to the unfiltered road list.
// Services are matched on coordinates captured at scrape time — none are
// geocoded here, while a user waits; services without coordinates simply don't
// appear. The survivors are ranked and the limit keeps the best-ranked, still
// in journey order. Without a route, the first limit survivors are kept.
//
// pins are stops the traveller chose (by slug); the itinerary is planned
// around them (see planner.Plan), even if the filters would have dropped
// them. Pins not near this route are left out, and returned by name as
// dropped so the page can say so. The itinerary is planned from every ranked
// survivor, before the limit, and its stops are always kept in the table.
func selectServices(listed []models.ServiceArea, route routeData, prefs planner.Preferences, limit int, pins []string) ([]planner.RouteService, []planner.Stop, []string) {
	if len(route.Geometry) == 0 {
		services := planner.Filter(wrapServices(listed), prefs)
		if len(services) > limit {
			services = services[:limit]
		}
		return services, nil, nil
	}

	near := planner.ServicesNearRoute(listed, route.Geometry)
	services := planner.Rank(planner.Filter(near, prefs), prefs)
	pinned, missing := planner.FindPins(pins, services, near)
	dropped := namesOf(missing, listed)
	itinerary := planner.Plan(services, pinned, route.Distance, route.Time(), prefs.StopEvery)

	inItinerary := map[string]bool{}
	for _, st := range itinerary {
		if !st.Gap {
			inItinerary[st.Service.Slug] = true
		}
	}
	var rows []planner.RouteService
	inRows := map[string]bool{}
	for _, s := range services {
		// Ranks are distinct, 1..len, so this keeps exactly limit of them,
		// plus any itinerary stops ranked below that.
		if s.Rank <= limit || inItinerary[s.Slug] {
			rows = append(rows, s)
			inRows[s.Slug] = true
		}
	}
	// Pins the filters dropped aren't among services; list them too.
	for _, p := range pinned {
		if !inRows[p.Slug] {
			rows = append(rows, p)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].AlongMeters < rows[j].AlongMeters })
	return rows, itinerary, dropped
}

// namesOf gives the names of the services with these slugs, as the
// database knows them; a slug it doesn't know is shown as is.
func namesOf(slugs []string, listed []models.ServiceArea) []string {
	var out []string
	for _, slug := range slugs {
		name := slug
		for _, sa := range listed {
			if sa.Slug == slug {
				name = sa.Name
			}
		}
		out = append(out, name)
	}
	return out
}

// pinsFor identifies a journey by its two ends, as resolved (see
// formatPick), so chosen stops can be tied to it.
func pinsFor(from, to geo.Place) string {
	return formatPick(from) + "|" + formatPick(to)
}

// pinsFromQuery reads the chosen stops, but only if they were chosen for
// this journey (pins_for matches): a new From or To starts afresh.
//
// Every stop's dropdown sends a "pin", in itinerary order: a slug for a
// chosen stop, "" for none (a gap, or "Automatic" on a chosen one), or
// "auto:slug" for an automatic stop left as it was. Since the planner only
// plans after the last chosen stop, the automatic stops above a chosen one
// are kept by pinning them too: picking stop 2 leaves stop 1 where it was.
// Automatic stops below the last chosen one are dropped, to be replanned.
func pinsFromQuery(query url.Values, journey string) []string {
	if query.Get("pins_for") != journey {
		return nil
	}
	values := query["pin"]
	last := -1 // the last explicitly chosen stop
	for i, v := range values {
		if v = strings.TrimSpace(v); v != "" && !strings.HasPrefix(v, autoPin) {
			last = i
		}
	}
	var chosen []string
	for _, v := range values[:last+1] {
		chosen = append(chosen, strings.TrimPrefix(strings.TrimSpace(v), autoPin))
	}
	pins := uniqueNonEmpty(chosen)
	if len(pins) > maxPins {
		pins = pins[:maxPins] // the page is public: bound the work a URL can ask for
	}
	return pins
}

// autoPin marks an automatic stop's dropdown value: the stop the planner
// chose, kept only if a stop after it is chosen (see pinsFromQuery).
const autoPin = "auto:"

// maxPins is how many chosen stops a request may carry. It counts the
// automatic stops kept above a pick too (see pinsFromQuery), so it must be
// more than any real itinerary's stops: automatic stops are at least 45
// minutes apart on the shortest interval, so 50 is a 37-hour drive, and no
// UK route comes near. It still bounds the work a public URL can ask for.
const maxPins = 50

// uniqueNonEmpty trims values and drops blanks and repeats, keeping order.
func uniqueNonEmpty(values []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range nonEmpty(values) {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// parseBrands looks up the brand names it recognises in brands, each once,
// in the order given; unknown names are dropped.
func parseBrands(values []string, brands []planner.Brand) []planner.Brand {
	var out []planner.Brand
	seen := map[string]bool{}
	for _, v := range values {
		b, ok := planner.FindBrand(brands, strings.TrimSpace(v))
		if ok && !seen[b.Name] {
			seen[b.Name] = true
			out = append(out, b)
		}
	}
	return out
}

// brandNames lists brands' names, for display.
func brandNames(brands []planner.Brand) []string {
	var out []string
	for _, b := range brands {
		out = append(out, b.Name)
	}
	return out
}

// brandGroup is one heading in the brand picker, with its brands.
type brandGroup struct {
	Name    string
	Options []option
}

// brandGroups lays out brands under their group headings, in list order,
// ticking those chosen.
func brandGroups(brands, chosen []planner.Brand) []brandGroup {
	isChosen := map[string]bool{}
	for _, c := range chosen {
		isChosen[c.Name] = true
	}
	var groups []brandGroup
	for _, b := range brands {
		if len(groups) == 0 || groups[len(groups)-1].Name != b.Group {
			groups = append(groups, brandGroup{Name: b.Group})
		}
		g := &groups[len(groups)-1]
		g.Options = append(g.Options, option{Value: b.Name, Label: b.Name, Selected: isChosen[b.Name]})
	}
	return groups
}

// robotsTxt asks crawlers to stay away entirely. Nothing here is worth
// indexing, and every search they followed would spend the free geocoding
// and routing servers' allowance. The page's robots meta tag backs this up
// for crawlers that skip robots.txt but honour the tag.
func robotsTxt(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, "User-agent: *\nDisallow: /\n")
}

// readOnly reads MSO_READ_ONLY. Only clear yeses count, so a typo leaves
// the web in its normal mode, where it fails loudly at startup (migrating
// needs write access) rather than quietly half-working.
func readOnly(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// nonEmpty trims each value and drops the blank ones.
func nonEmpty(values []string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// operatorOptions builds the operator checkboxes: every operator in the
// database, ticked if selected. A selected name the database doesn't know
// (from an old link, say) is added at the end, ticked, so it isn't silently
// dropped from the next search.
func operatorOptions(all, selected []string) []option {
	isSelected := map[string]bool{}
	for _, s := range selected {
		isSelected[strings.ToLower(s)] = true
	}
	var opts []option
	known := map[string]bool{}
	for _, name := range all {
		known[strings.ToLower(name)] = true
		opts = append(opts, option{Value: name, Label: name, Selected: isSelected[strings.ToLower(name)]})
	}
	for _, s := range selected {
		if !known[strings.ToLower(s)] {
			opts = append(opts, option{Value: s, Label: s, Selected: true})
		}
	}
	return opts
}

// optionsSet describes, briefly, each option that differs from its
// default, so the collapsed Options heading shows what's in effect.
func optionsSet(prefs planner.Preferences, filters searchFilters) []string {
	var out []string
	for _, c := range prefControls(prefs) {
		switch c.Value {
		case planner.Prefer:
			out = append(out, c.Label+" nice to have")
		case planner.Require:
			out = append(out, c.Label+" must have")
		}
	}
	if prefs.Detour {
		out = append(out, "detours")
	}
	if !prefs.CateringOnly {
		out = append(out, "petrol stations")
	}
	if !prefs.MainRoadOnly {
		out = append(out, "junction services")
	}
	if filters.Road != "" {
		out = append(out, "road "+filters.Road)
	}
	if len(prefs.Brands) > 0 {
		out = append(out, strings.Join(brandNames(prefs.Brands), " or "))
	}
	if len(filters.Operators) > 0 {
		verb := "only"
		if filters.AvoidOperators {
			verb = "avoid"
		}
		out = append(out, verb+" "+strings.Join(filters.Operators, " or "))
	}
	if filters.Limit != defaultLimit {
		out = append(out, fmt.Sprintf("limit %d", filters.Limit))
	}
	return out
}

// mapPoint is one service marker for the map, built here so the template
// can hand it to the page's script as JSON (html/template encodes Go values
// in a <script> as JSON, escaping them safely).
type mapPoint struct {
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
	Name  string  `json:"name"`
	URL   string  `json:"url"`
	Label string  `json:"label"` // one line under the name in the popup
	Stop  int     `json:"stop"`  // itinerary stop number; 0 if not a chosen stop
}

// mapPoints turns the route's services into map markers. Chosen stops are
// labelled with their stop number and time; the rest with rank and how far
// along the route they are. Only call it with a route: without one the
// services have no place on it.
func mapPoints(services []planner.RouteService, stopNumbers map[string]int, itinerary []planner.Stop) []mapPoint {
	at := map[string]time.Duration{}
	for _, st := range itinerary {
		if !st.Gap {
			at[st.Service.Slug] = st.At
		}
	}
	var out []mapPoint
	for _, s := range services {
		p := mapPoint{Lat: s.Latitude, Lon: s.Longitude, Name: s.Name, URL: s.MSOURL, Stop: stopNumbers[s.Slug]}
		detour := "on route"
		if !s.OnRoute() {
			detour = fmt.Sprintf("~%.1f km detour", s.DetourKM())
		}
		if p.Stop > 0 {
			p.Label = fmt.Sprintf("Stop %d · %s · %.0f km · %s", p.Stop, formatHM(at[s.Slug]), s.AlongKM(), detour)
		} else {
			p.Label = fmt.Sprintf("Rank #%d · %.0f km · %s", s.Rank, s.AlongKM(), detour)
		}
		out = append(out, p)
	}
	return out
}

// wrapServices lists services without route positions, for when no route
// was planned.
func wrapServices(services []models.ServiceArea) []planner.RouteService {
	out := make([]planner.RouteService, len(services))
	for i, sa := range services {
		out[i] = planner.RouteService{ServiceArea: sa}
	}
	return out
}
