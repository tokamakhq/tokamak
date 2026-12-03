#!/bin/sh
# Tokamak Lite database provisioning, run once by the postgres image on an
# empty data directory (/docker-entrypoint-initdb.d), as the bootstrap
# superuser. It creates one login role per service, each owning only its
# own schema:
#
#   auth  LITE_AUTH_DB_USER  owns tokamak_auth
#   core  LITE_CORE_DB_USER  owns llm_api
#
# Neither role is a superuser, creates roles or databases, or has any right
# on the other's schema: core reaches auth's data only through auth's HTTP
# API. The database and its public schema stay with the superuser, whose
# password Lite never receives.
#
# Values arrive through psql variables, so quoting is psql's (:"ident" and
# :'literal'), whatever characters the passwords contain.
set -eu

: "${LITE_AUTH_DB_USER:?LITE_AUTH_DB_USER is required}"
: "${LITE_AUTH_DB_PASSWORD:?LITE_AUTH_DB_PASSWORD is required}"
: "${LITE_CORE_DB_USER:?LITE_CORE_DB_USER is required}"
: "${LITE_CORE_DB_PASSWORD:?LITE_CORE_DB_PASSWORD is required}"
: "${LITE_APP_DB:?LITE_APP_DB is required}"

# Lite's database must be its own: not the maintenance database the image
# already created (POSTGRES_DB, or the superuser's name when unset), and not
# a template.
maintenance_db="${POSTGRES_DB:-$POSTGRES_USER}"
case "$LITE_APP_DB" in
	"$maintenance_db" | postgres | template0 | template1)
		echo "lite-db-init: LITE_POSTGRES_DB '$LITE_APP_DB' is reserved (maintenance database '$maintenance_db', postgres or a template); choose another name" >&2
		exit 1
		;;
esac

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres \
	-v auth_user="$LITE_AUTH_DB_USER" -v auth_password="$LITE_AUTH_DB_PASSWORD" \
	-v core_user="$LITE_CORE_DB_USER" -v core_password="$LITE_CORE_DB_PASSWORD" \
	-v app_db="$LITE_APP_DB" <<'SQL'
CREATE ROLE :"auth_user" LOGIN PASSWORD :'auth_password'
	NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS;
CREATE ROLE :"core_user" LOGIN PASSWORD :'core_password'
	NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS;
CREATE DATABASE :"app_db";
REVOKE ALL ON DATABASE :"app_db" FROM PUBLIC;
GRANT CONNECT, TEMPORARY ON DATABASE :"app_db" TO :"auth_user", :"core_user";
-- auth's and core's migrations run CREATE SCHEMA IF NOT EXISTS, and PostgreSQL checks the
-- database's CREATE privilege before it looks for the schema. With it the
-- roles can create new schemas of their own, never touch each other's.
GRANT CREATE ON DATABASE :"app_db" TO :"auth_user", :"core_user";
-- The maintenance database is the superuser's alone.
REVOKE CONNECT ON DATABASE postgres FROM PUBLIC;
-- Core's baseline creates functions with function-level SET clauses for
-- these two custom parameters, which PostgreSQL 15+ allows a non-superuser
-- only with SET privilege on them. Core only; nothing broader.
GRANT SET ON PARAMETER tokamak.usage_maintenance, tokamak.usage_rollup_write TO :"core_user";
SQL

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$LITE_APP_DB" \
	-v auth_user="$LITE_AUTH_DB_USER" -v core_user="$LITE_CORE_DB_USER" <<'SQL'
-- Each service's schema, owned by its role and closed to everyone else.
CREATE SCHEMA tokamak_auth AUTHORIZATION :"auth_user";
CREATE SCHEMA llm_api AUTHORIZATION :"core_user";
REVOKE ALL ON SCHEMA tokamak_auth, llm_api FROM PUBLIC;
-- public stays the superuser's; no service creates objects in it.
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
SQL
