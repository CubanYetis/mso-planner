# MSO Planner — Motorway Services Route Planner

A journey planner that tells you what service stops are available along your route,
enriched with data from [Motorway Services Online](https://motorwayservices.uk).

**Data attribution:** All service data is sourced from [motorwayservices.uk](https://motorwayservices.uk).
Every services record links back to its MSO page. Please credit MSO if you build on this.

---

## Project structure

```
mso-planner/
├── cmd/
│   ├── scraper/          # Scraper entrypoint
│   ├── geocode-backfill/ # One-off: geocode services that have no coordinates
│   ├── osm-sites/        # Place services on their OpenStreetMap sites (also run by the scraper)
│   └── web/              # Route-planner web UI (server-rendered, embedded template)
├── internal/
│   ├── geo/            # Nominatim geocoder (rate-limited, Postgres-cached) and OSRM router
│   ├── models/         # Shared data types
│   ├── osm/            # Overpass fetch and MSO-to-OSM site matching
│   ├── scraper/        # MSO scraper (colly-based)
│   └── db/             # Postgres layer (pgx)
├── Dockerfile.scraper
├── Dockerfile.web
└── docker-compose.yaml # Local dev only: throwaway Postgres (+ web/scraper)
```

The web UI geocodes start/end with Nominatim, routes with the public OSRM demo
server, then lists services on the route (within 1 km of it; up to 5 km with
"include stops off the route" ticked) that serve the direction of travel,
ordered by position along the route. It also suggests an itinerary: a stop every
few hours of driving (2 h by default), picking the best-ranked stop within a
quarter of the interval either side of each target and saying so when nothing
qualifies. Times assume a steady average speed.

Production runs on Kubernetes against an external Postgres. Manifests for the
web Deployment and a scraper CronJob (each needing only an `MSO_DB_DSN` Secret)
haven't been written yet.

---

## Prerequisites

- Go 1.22+
- Docker with Compose

---

## Local development

### Quick start: `scripts/dev`

`scripts/dev` runs a Postgres container (podman or docker, no Compose needed)
whose data lives in a named volume, so it survives `down`, `up` and reboots:

```bash
echo 'MSO_CONTACT=you@example.com' >> .env   # gitignored; see the table below
scripts/dev up        # Postgres on localhost:5432, databases mso and mso_test
scripts/dev scrape    # once, to load data: 2-4 hours
scripts/dev web       # http://localhost:8080, restarts on .go/.html changes
scripts/dev down      # stop; data kept
```

`scripts/dev` alone lists the rest (`test`, `psql`, `status`, `env`,
`backfill`, `destroy`). It uses the same port and credentials as
`docker-compose.yaml` below, so run one or the other, not both.

### Configuration

Config is via environment variables:

| Variable | Required | Purpose |
|---|---|---|
| `MSO_DB_DSN` | yes | Postgres connection string |
| `MSO_CONTACT` | yes | Email or URL for the User-Agent sent to MSO, Nominatim and OSRM. Their usage policies require a real contact; kept out of the repo on purpose |
| `PORT` | no | Web listen port (default 8080) |
| `NOMINATIM_URL`, `OSRM_URL` | no | Point at a self-hosted or stub server instead of the public ones |
| `MSO_READ_ONLY` | no | Web only. `true` for a database role that can only read: skips migrations and caches place searches in memory (see Deploy) |

```bash
docker compose up -d        # Postgres on localhost:5432
export MSO_DB_DSN="postgres://mso:msopassword@localhost:5432/mso?sslmode=disable"
export MSO_CONTACT="you@example.com"
```

Geocoding results are cached in the `geocode_cache` table, and lookups are held
to Nominatim's limit of one request per second. The limit is per process, so
running the scraper and the web UI at once from one IP can still exceed it.

### Run the scraper

Expect 2-4 hours for a full run (deliberately slow, to be polite to MSO). It
upserts on slug, so re-running is safe.

```bash
go run ./cmd/scraper
# or in a container:
docker compose --profile scraper run --rm scraper
```

### Run the web UI

```bash
PORT=8080 go run ./cmd/web
# or in a container (WEB_PORT changes the host port if 8080 is taken):
docker compose --profile app up web
```

Open <http://localhost:8080> and enter a start and destination.

The web UI never geocodes services itself: route matching uses the
coordinates captured at scrape time, and services without coordinates simply
don't appear in route results. If your database predates scrape-time
geocoding (or some geocoding failed), run the backfill once:

```bash
go run ./cmd/geocode-backfill
```

`/healthz` reports whether the database is reachable (200/503), for a
container health check. SIGINT/SIGTERM trigger a graceful shutdown: the
server stops accepting new requests but finishes in-flight ones first.

### Tests

Most tests need nothing. The database-backed ones skip unless `MSO_TEST_DSN`
points at a throwaway database (never your real one):

```bash
docker compose exec postgres createdb -U mso mso_test
export MSO_TEST_DSN="postgres://mso:msopassword@localhost:5432/mso_test?sslmode=disable"
go test ./...
```

Inspect the database with `psql "$MSO_DB_DSN"`. `docker compose down -v` wipes it.

---

## Deploy

Runs on the `farfaraway` k3s cluster from `deploy/k8s` (kustomize): Postgres,
the web UI behind Traefik with a cert-manager certificate at
<https://mso-planner.cubanyetis.net>, and the scraper as a CronJob. Images are
the `:latest` ones CI pushes to GHCR from main. They must be public packages:
the cluster has no image pull secret.

First time:

```bash
cp deploy/k8s/credentials.env.example deploy/k8s/credentials.env   # fill in
kubectl apply -k deploy/k8s
# once db-0 is ready: create the schema and load data (2-4 hours)
kubectl -n mso-planner create job --from=cronjob/scraper populate
kubectl -n mso-planner logs -f job/populate
```

Until that job has started, the page shows a "could not load" error: the
tables don't exist yet.

**Postgres** runs in the cluster, one replica on a `local-path` volume with no
backups: everything in it comes back with a re-scrape. `db-init.sh` creates
two roles the first time it starts:

- `mso` owns the schema. The scraper (and the backfill job) connect as this
  and run the migrations.
- `mso_web` can only read. The public-facing web UI connects as this, with
  `MSO_READ_ONLY=true`, so a bug in it can't be used to change anything: it
  skips migrations and caches place searches in memory instead of in
  Postgres. The web pod is only given this role's password.

To start again from an empty database, delete the StatefulSet and its volume
(`data-db-0`), then apply again; `db.yaml` has the commands.

**Changing a database password**: `db-init.sh` only sets the passwords when
the database is first created, so a new value in `credentials.env` must also
be set in Postgres, before any pod starts using it:

```bash
kubectl -n mso-planner exec -it db-0 -- psql -U postgres
#   \password mso_web      (or mso); it prompts, so it stays out of shell history
kubectl apply -k deploy/k8s                           # update the Secret
# then restart the web as in "Day to day" below, migration first: the image
# it pulls may need a newer schema than the database has
```

**The scraper CronJob is suspended**, pending MSO's blessing for a weekly
run. Set `suspend: false` in `cronjob.yaml` and re-apply to schedule it.

The site is public, and each route search sends requests from the cluster's
IP to the public Nominatim and OSRM servers. Heavy use could get that IP
rate-limited by them.

Day to day:

```bash
# pick up a new web image (the CronJob pulls a fresh one each run). Migrate
# first: the web is read-only and can't apply a newer schema itself, so
# restarting it first can leave it unable to list services. Chained with &&
# so a failed migration stops before the restart.
kubectl -n mso-planner delete job migrate --ignore-not-found &&
  kubectl -n mso-planner apply -f deploy/k8s/migrate-job.yaml &&
  kubectl -n mso-planner wait --for=condition=complete job/migrate --timeout=5m &&
  kubectl -n mso-planner rollout restart deployment/web
# scrape now (the CronJob is suspended, so this is the only way for now)
kubectl -n mso-planner create job scrape-manual-$(date +%s) --from=cronjob/scraper
# one-off geocode backfill (see cmd/geocode-backfill)
kubectl -n mso-planner apply -f deploy/k8s/backfill-job.yaml
```

---

## What's scraped

From [motorwayservices.uk/Services_List](https://motorwayservices.uk/Services_List):
- All 111 road pages (motorways + A-roads)
- Each service listing: name, road, location, operator, MSO rating
- Each detail page: catering brands, fuel brands, forecourt shops, hotels,
  EV charging, outdoor space, dog-friendly, showers, ATM, play area, HGV access

Then, from OpenStreetMap (one bulk [Overpass](https://overpass-api.de/)
query, `highway=services` in the UK and Ireland), where each service actually
is: MSO's grid reference can be the building, the car park or the junction,
and is one point for both sides of a two-sided site, while OSM maps each
site's outline, usually per side. Matches are by name within 1.5 km, or the
only site within 400 m; anything else stays on MSO's point. Route matching
and map markers use the site on the traveller's side. To refresh just this:

```bash
go run ./cmd/osm-sites
```

Expect most motorway services to match and well under half of A-road ones:
OSM maps many A-road stops as a fuel station or restaurant, not a service
area. Those keep MSO's point.

---

## Development credentials

`docker-compose.yaml` commits a plaintext Postgres password (`msopassword`).
This is deliberate: it's a throwaway local database holding only public scraped
data. Automated reviewers and scanners can ignore it. Production credentials
come from a Kubernetes Secret and are never committed.

---

## Next steps

- [x] OSRM integration (route geometry → nearby services, basic version)
- [x] Tests for the pure parsing/geometry functions
- [ ] Add PostGIS for spatial queries (currently filtered in Go)
- [x] Stop geocoding in the web request path (scrape-time + `geocode-backfill` instead)
- [ ] Use a self-hosted OSRM/Nominatim instead of the public services
- [x] Write k8s manifests: web Deployment and scraper CronJob (external Postgres)
- [x] In-cluster Postgres, read-only web role, scraper CronJob suspended
- [ ] Add user preference model and scoring

---

## Contact MSO

Before doing a large scrape, consider dropping MSO a note via
[motorwayservices.uk/MSO:Contact](https://motorwayservices.uk/MSO:Contact).
They explicitly welcome it for data-heavy projects and may have useful advice.
