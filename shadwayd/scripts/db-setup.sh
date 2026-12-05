#!/usr/bin/env bash
#
# One-time bootstrap of the shadwayd databases and roles on a Postgres server.
# Run this for local development and CI before Atlas. Terraform owns the same
# database-and-role contract in GCP. This script never applies schema migrations.
# It is safe to re-run: every step checks for what it creates first.
#
# It sets up four roles, on purpose, so no single credential can do everything:
#   shadwayd_migrator  owns the schema and runs migrations. Only this role may
#                      create, change, or drop tables.
#   shadwayd_app       is what the running service uses. It may read and write
#                      rows but may NOT change the schema. A bug or a stolen app
#                      credential cannot rewrite the shape of the database.
#   shadwayd_dbos      owns the SEPARATE database that DBOS uses for its own
#                      execution bookkeeping. The service never queries it as
#                      application data; keeping it apart makes that impossible
#                      by accident.
#   shadwayd_protected is the only role with access to the `protected` schema
#                      (PII and secrets). The app role has no reach into that
#                      schema at all, and this role has no reach into the app's
#                      `public` schema, so neither credential can read the
#                      other's data. Migration 0030a grants this role its
#                      privileges; here we only create it and let it connect.
#
# And two databases: `shadwayd` (application data) and `shadwayd_dbos` (the DBOS
# system database). They are separate databases, not schemas, because the two
# fault domains must never share a transaction.
#
# After bootstrap, apply the application schema from the repository root with:
#   SHADWAYD_MIGRATOR_DATABASE_URL=... make migration-apply
#
# Connects as a superuser. By default it uses your local Postgres over the Unix
# socket; override with SUPERUSER_DSN for a remote server. Passwords for the
# four roles default to dev-only values; override for anything but local dev.
set -euo pipefail

superuser_dsn="${SUPERUSER_DSN:-postgres:///postgres}"
# A superuser connection to the application database itself, needed to lock down
# its public schema (only a superuser or the schema owner may). Defaults to the
# local socket; override for a remote server.
app_super_dsn="${SHADWAYD_APP_SUPERUSER_DSN:-postgres:///shadwayd}"

migrator_pw="${SHADWAYD_MIGRATOR_PASSWORD:-shadwayd_migrator}"
app_pw="${SHADWAYD_APP_PASSWORD:-shadwayd_app}"
dbos_pw="${SHADWAYD_DBOS_PASSWORD:-shadwayd_dbos}"
protected_pw="${SHADWAYD_PROTECTED_PASSWORD:-shadwayd_protected}"

psql_super() { psql "$superuser_dsn" -v ON_ERROR_STOP=1 -q "$@"; }

# Roles. create role cannot be guarded with IF NOT EXISTS, so check first.
ensure_role() {
  local role="$1" pw="$2"
  if [[ "$(psql_super -tAc "select 1 from pg_roles where rolname = '$role'")" == "1" ]]; then
    echo "  role   $role (exists)"
  else
    echo "  role   $role (create)"
    psql_super -c "create role $role login password '$pw';"
  fi
}

ensure_role shadwayd_migrator "$migrator_pw"
ensure_role shadwayd_app "$app_pw"
ensure_role shadwayd_dbos "$dbos_pw"
ensure_role shadwayd_protected "$protected_pw"

# Databases. create database cannot run in a transaction, so each is its own
# statement, guarded by a pre-check.
ensure_database() {
  local db="$1" owner="$2"
  if [[ "$(psql_super -tAc "select 1 from pg_database where datname = '$db'")" == "1" ]]; then
    echo "  db     $db (exists)"
  else
    echo "  db     $db (create, owner $owner)"
    psql_super -c "create database $db owner $owner;"
  fi
}

ensure_database shadwayd shadwayd_migrator
ensure_database shadwayd_dbos shadwayd_dbos

# The app role may connect to the application database; the migrator owns it. The
# protected role connects to the same database but reaches only schema `protected`
# (granted by migration 0030a); it never gets USAGE on schema public, so it cannot
# read application data, just as the app role cannot read protected data.
psql_super -c "grant connect on database shadwayd to shadwayd_app;"
psql_super -c "grant connect on database shadwayd to shadwayd_protected;"
psql_super -c "revoke all on database shadwayd from public;"

# Lock down the application database's public schema. Postgres 14 grants CREATE
# on the public schema to every role by default, which would let the app role
# create tables. Give ownership of the schema to the migrator, take away the
# permissive defaults, and hand the app role only USAGE — it can use the schema
# but never create objects in it. Only a superuser can do this, which is why it
# lives here and not in a migration. Table- and sequence-level grants are set by
# the first migration (as the migrator, via ALTER DEFAULT PRIVILEGES) so every
# future table grants the app role data access automatically, still without DDL.
psql "$app_super_dsn" -v ON_ERROR_STOP=1 -q -c "
  alter schema public owner to shadwayd_migrator;
  revoke all on schema public from public;
  grant usage on schema public to shadwayd_app;
"

echo "db-setup: done"
