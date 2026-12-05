#!/usr/bin/env bash
# Runs one Go test binary against its own copy of the migrated test database,
# for use as `go test -exec`. Packages run in parallel, and on one shared
# database they took each other's rows: a worker started by one package's
# tests leased the invocations another package had just made. Each binary
# now gets a clone of the template database, dropped when it exits.
#
# Needs SUPERUSER_DSN (to create and drop databases) and
# SHADWAYD_TEST_DATABASE_URL (the migrated template; it must have no open
# connections while clones are made).
set -uo pipefail

: "${SUPERUSER_DSN:?set SUPERUSER_DSN}"
: "${SHADWAYD_TEST_DATABASE_URL:?set SHADWAYD_TEST_DATABASE_URL}"

template="$(sed -E 's#^.*/([^/?]+)(\?.*)?$#\1#' <<<"$SHADWAYD_TEST_DATABASE_URL")"
clone="t_$(date +%s%N | tail -c 10)_$$"
psql_super() { psql "$SUPERUSER_DSN" -v ON_ERROR_STOP=1 -qtA "$@"; }

# Two clones of one template at the same moment can collide on the
# template's lock, so a failed create retries briefly.
for attempt in 1 2 3 4 5 6 7 8 9 10; do
  if psql_super -c "create database $clone template $template owner shadwayd_migrator" 2>/dev/null; then
    break
  fi
  if [[ $attempt -eq 10 ]]; then
    echo "test-own-db: could not clone $template" >&2
    exit 1
  fi
  sleep 0.$((RANDOM % 9 + 1))
done
# Database-level grants are not copied from a template; these mirror
# db-setup.sh.
psql_super -c "grant connect on database $clone to shadwayd_app, shadwayd_protected; revoke all on database $clone from public;"

export SHADWAYD_TEST_DATABASE_URL
SHADWAYD_TEST_DATABASE_URL="$(sed -E "s#/${template}(\?|$)#/${clone}\1#" <<<"$SHADWAYD_TEST_DATABASE_URL")"

"$@"
status=$?
psql_super -c "drop database if exists $clone with (force)" >/dev/null 2>&1
exit $status
