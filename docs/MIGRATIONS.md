# Database migrations

Atlas is the only migration engine for Shadway application data. Reviewed,
forward-only SQL files in `shadwayd/migrations` are the schema source of truth;
`atlas.sum` makes that history immutable. The serving binary never applies a
migration or reads Atlas metadata.

## Ownership boundary

The application database contains three isolated schemas:

| Schema | Owner and purpose |
| --- | --- |
| `public` | Shadway application state; the app role has DML but no DDL. |
| `protected` | Protected state; only the protected role and migrator can use it. |
| `atlas` | `atlas_schema_revisions`; only the migrator can use it. |

Atlas must never connect to `shadwayd_dbos`. DBOS owns that separate database and
its internal schema.

The infrastructure repository must provide PostgreSQL 16 and these effective
logical identities:

| Role | Required access |
| --- | --- |
| `shadwayd_migrator` | Own and migrate `public`, `protected`, and `atlas`. |
| `shadwayd_app` | DML in `public`; no DDL and no access to the other schemas. |
| `shadwayd_protected` | DML in `protected`; no access to `public` or `atlas`. |
| `shadwayd_dbos` | Own and access only the separate DBOS database. |

GCP may establish those identities using passwords, IAM database authentication,
Workload Identity, or a Cloud SQL connector. Atlas's current interface is a
PostgreSQL URL in `SHADWAYD_MIGRATOR_DATABASE_URL`; the credential does not have
to be a persistent password or live in any particular secret store.

## Authoring a migration

Install the exact Atlas version in `.atlas-version`, then run:

```sh
make migration-new NAME=add_example
# edit the new SQL file
make migration-hash
make generate
make migration-check
```

Commit the SQL file, `atlas.sum`, and generated sqlc output together. Never edit,
rename, or delete a checksummed historical migration. Fix mistakes with a new
forward migration.

Apply commands explicitly select file transactions, and configuration requires
strictly linear order. A PostgreSQL operation
that cannot run in a transaction must declare `-- atlas:txmode none` in that file
and be reviewed for its partial-failure and retry behavior.

For a local database, first run `shadwayd/scripts/db-setup.sh`, then:

```sh
export SHADWAYD_MIGRATOR_DATABASE_URL='postgres://shadwayd_migrator:.../shadwayd'
make migration-apply
make migration-status
```

## CI and releases

CI deliberately exercises two databases. Atlas replays the whole directory on
its own disposable PostgreSQL 16 instance for generic validation. It separately
bootstraps Shadway's named roles, applies as `shadwayd_migrator`, verifies a
second apply is a no-op, tests privileges, checks sqlc, and runs integration tests.

Terraform provisions infrastructure but does not apply application migrations.
A release job for the exact Shadway commit runs
`atlas migrate apply --env gcp --tx-mode file`,
verifies status, and only then permits application rollout. Atlas's advisory lock
serializes competing migration jobs. Any migration failure stops the release.

Every migration must remain compatible with all old API instances, old workers,
active DBOS workflow versions, new API instances, and new workers that can coexist
during a rolling deployment. Use expand, deploy compatible code, backfill, move
readers and writers, and contract only after no live binary or workflow version
can reference the old shape. Rollbacks use backward-compatible application
rollback or a new forward corrective migration, not automatic down-migrations.

To upgrade the PostgreSQL major version, validate both the old and new versions
in CI, upgrade Cloud SQL, and only then remove old-version coverage.
