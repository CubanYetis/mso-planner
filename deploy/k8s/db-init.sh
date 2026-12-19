#!/bin/sh
# Creates the app's database and its two roles. The postgres image runs this
# once, from /docker-entrypoint-initdb.d, when its data directory is empty;
# delete the PVC to have it run again on a fresh database.
#
#   mso      owns the database. The scraper connects as this; it runs the
#            migrations, so it creates (and owns) every table.
#   mso_web  can read every table mso creates, and nothing else: no writes,
#            no schema changes. The public-facing web UI connects as this, so
#            a bug there can't be used to change anything.
#
# Passwords come from the environment (see credentials.env.example) and are
# passed to psql as variables, so the shell never splices them into SQL.
set -eu

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres \
	-v mso_pw="$MSO_DB_PASSWORD" -v web_pw="$MSO_WEB_DB_PASSWORD" <<'SQL'
CREATE ROLE mso LOGIN PASSWORD :'mso_pw';
CREATE ROLE mso_web LOGIN PASSWORD :'web_pw';
CREATE DATABASE mso OWNER mso;
-- Nobody but these two (and the superuser) gets in, and they get into
-- nothing else: by default every role may connect to (and make temporary
-- tables in) the built-in databases too.
REVOKE ALL ON DATABASE mso FROM PUBLIC;
REVOKE ALL ON DATABASE postgres FROM PUBLIC;
REVOKE ALL ON DATABASE template1 FROM PUBLIC;
GRANT CONNECT ON DATABASE mso TO mso, mso_web;
SQL

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname mso <<'SQL'
-- In Postgres 15+ only the database owner can create in schema public, so
-- mso_web can't create tables; it just needs to see into the schema.
GRANT USAGE ON SCHEMA public TO mso_web;
-- Tables don't exist yet (the scraper's first run creates them), so grant
-- read access to whatever mso creates from now on.
ALTER DEFAULT PRIVILEGES FOR ROLE mso IN SCHEMA public GRANT SELECT ON TABLES TO mso_web;
SQL
