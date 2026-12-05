#!/usr/bin/env bash
#
# DBOS application-version drain gate. Until versioned worker services exist, a
# workflow started under one SHADWAYD_APP_VERSION must keep an old-version worker
# available until it finishes. Cloud Run's ordinary rollout does not guarantee
# that, so this gate blocks a version-changing deploy while incomplete workflows
# from an older version are still live.
#
# It counts rows in the DBOS system database whose workflow is not yet finished
# (PENDING or ENQUEUED) and whose application_version differs from the version we
# are about to deploy. Non-zero means "do not deploy": let them drain, or pass
# OVERRIDE=1 to proceed deliberately.
#
# Connect through the Cloud SQL Auth Proxy: point DBOS_DSN at the dbos role over
# 127.0.0.1. The schema defaults to `dbos` (the dbos-transact default).
#
# Usage:
#   DBOS_DSN='postgres://shadwayd_dbos:PW@127.0.0.1:5432/shadwayd_dbos?sslmode=disable' \
#   TARGET_APP_VERSION='<git-sha-or-version>' \
#     ./shadwayd/scripts/dbos-version-gate.sh
set -euo pipefail

: "${DBOS_DSN:?set DBOS_DSN to the shadwayd_dbos system database}"
: "${TARGET_APP_VERSION:?set TARGET_APP_VERSION to the version being deployed}"
schema="${DBOS_SCHEMA:-dbos}"

# A database the runtime has never booted against has no DBOS schema yet: the
# first deploy to a new environment. Nothing can be running there, so the
# gate is clear. A query error anywhere else still blocks.
exists="$(psql "$DBOS_DSN" -tA -v ON_ERROR_STOP=1 -c "SELECT to_regclass('${schema}.workflow_status') IS NOT NULL;")"
if [[ "$exists" != "t" ]]; then
  echo "drain gate: clear (no ${schema}.workflow_status yet; first deploy to this database)"
  exit 0
fi

# IS DISTINCT FROM also flags version-less (NULL) rows, which likewise need the
# current worker; that is the safe side to err on.
blocking="$(psql "$DBOS_DSN" -tA -v ON_ERROR_STOP=1 -c "
  SELECT count(*)
  FROM ${schema}.workflow_status
  WHERE status IN ('PENDING', 'ENQUEUED')
    AND application_version IS DISTINCT FROM '${TARGET_APP_VERSION}';
")"

if [[ "$blocking" -eq 0 ]]; then
  echo "drain gate: clear (no incomplete workflows from another application version)"
  exit 0
fi

echo "drain gate: $blocking incomplete workflow(s) belong to a different application version than '${TARGET_APP_VERSION}'." >&2
if [[ "${OVERRIDE:-0}" == "1" ]]; then
  echo "drain gate: OVERRIDE=1 set, proceeding anyway." >&2
  exit 0
fi
echo "Refusing a version-changing deploy while they are live. Wait for them to drain, or set OVERRIDE=1." >&2
exit 1
