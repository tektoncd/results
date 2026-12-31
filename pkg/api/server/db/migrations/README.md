# Schema migrations: developer guide

This package owns the Tekton Results database schema. It holds the numbered
SQL migrations, the code that applies them (used by the `results-admin`
binary in [`cmd/results-admin`](../../../../../cmd/results-admin)) and the
startup check that the API server and retention policy agent run. For how
operators install, upgrade and repair a database, see the user documentation
in [`docs/database-migrations.md`](../../../../../docs/database-migrations.md);
this file is about changing the schema.

## Layout

| File | Role |
|---|---|
| `NNN_name.up.sql`, `NNN_name.down.sql` | Migrations, embedded with `go:embed` and applied in order by [golang-migrate](https://github.com/golang-migrate/migrate) through its `pgx/v5` driver. `001_baseline` is the schema that GORM AutoMigrate created in earlier releases. |
| `migrations.go` | `RequiredSchemaVersion`, the `tekton_results_schema_migrations` reader and the compatibility check (`Check`, `CheckAtStartup`). Read-only; never creates or locks anything. |
| `admin.go`, `session.go` | Connection handling, migration lock, adoption and stepping forward through embedded SQL. |
| `state.go` | Read-only lock, history, index and progress observations. |
| `repair.go`, `cancel.go` | Recovery checks, preview, cleanup and controlled cancellation. |
| `diagnostics.go` | PostgreSQL errors and operator guidance. |
| `structure.go` | The expected shape of the baseline tables, used to adopt a legacy database. Frozen; see below. |
| `migrations_test.go` | Layout, lint and unit tests, no database needed. |
| `postgres_test.go` | Tests against a real PostgreSQL (`-tags=e2e`, `DB_URL`). |

## How a migration runs

- golang-migrate records `version = N, dirty = true` in `tekton_results_schema_migrations`
  *before* executing `NNN.up.sql` and clears `dirty` afterwards. Each file
  is sent to PostgreSQL as one `Exec` with no parameters, which pgx sends as
  a simple query; PostgreSQL executes a multi-statement simple query as one
  implicit transaction, so a file is rolled back as a whole on error.
- A dirty row at version `N` can mean the SQL is running, rolled back or
  committed before the runner could record success. Plain `migrate-up` and
  `migrate-to` refuse dirty history. Keep migrations idempotent so
  recovery can replay the file even if it already committed.
- The **effective version** used by the startup check is `version` when
  clean and `version - 1` when dirty, so code never depends on a migration
  that has not completed.
- Before marking a concurrent index migration dirty, `heldLock.SetVersion`
  checks for a conflicting object. After the build it verifies the definition
  and validity before recording success. This catches a same-name object
  skipped by `IF NOT EXISTS`. With clean history,
  `repair --index <name>` reuses the original SQL for one applied index,
  verifies the result and leaves migration history intact.
- The release Job runs `migrate-up` with `backoffLimit: 0`. Cancelling a
  migration leaves the Job failed and history dirty.
  Use a separate Job for explicit recovery with `migrate-up --repair-interrupted`
  or `repair` followed by `migrate-up`. Status and `repair --dry-run` only
  read the database. Actual repair checks again
  under lock, removes confirmed invalid indexes and restores the previous
  version with the driver. For version 1, `database.NilVersion` removes the
  row so the runner creates or adopts the baseline.

### Session lifetime and cancellation

A single PostgreSQL session owns the lock, history writes and SQL. All
Results Jobs use the key from `database.GenerateAdvisoryLockId` with the
current database, current schema and Results history table. The pgx adapter
locks during construction, so acquire the outer lock before handing that
same session to the adapter. A private single-connection pool refuses
replacement connections. PostgreSQL permits nested locks on the same
session. `heldLock` keeps each `Steps(1)` inside the outer lock.

The acquisition context uses `--lock-timeout` or a 30-second fallback when
SQL lock waits are unlimited. Cancellation between files stops the loop.
On SIGTERM a separate connection repeatedly requests `pg_cancel_backend`
while the original runner holds the lock and is active. A signal can reach
a short setup statement just before the driver starts a build. Each attempt
has its own timeout and retries stop when the operation returns.
The lock is released when the session ends. PostgreSQL 14+
checks for client disconnects every ten seconds where supported. Detection
depends on the kernel noticing a closed socket. A network partition may
take longer. The runner sets a five-minute idle-in-transaction timeout
and, on PostgreSQL 14+, a five-minute idle session timeout. Neither limits
the duration of an active statement. Avoid long waits between statements
on the runner, including work delegated to the observer.

During a named index repair, history stays clean. Only the concurrent
drop and rebuild carry a leading SQL comment identifying the repair.
`cancel-migration` checks the tagged index against this release's applied
migrations and rechecks the holder, session, active statement and history
before signalling it. After the lock is released, check that history is
unchanged and the repair did not finish in the meantime. If PostgreSQL
hides the statement or tag, cancellation fails safely.

The JSON `state` is derived from history and the granted lock. Operator
conditions can map `migrating` to Progressing and `interrupted` to Degraded
with `message` and `next`. Visibility of activity details depends on the role.
Keep liveness independent of progress, elapsed time and Job logs.

### Future projection status

Keep projection progress separate from SQL migration history. Each typed
projection name (for example `metadata_v1` or `labels_v1`) identifies one
row. A `generation` fences checkpoint and verification writes. A nullable
`verified_at` gates readers for that generation. A JSONB `state` carries
the algorithm version, cursor, counts, failures, barrier and report.
Derive liveness from the projection's session lock. Omit leases, heartbeat
columns and persisted running states. The backfill migration will introduce
this storage and its commands. Schema compatibility alone cannot activate
projection-dependent reads.

### Each file states how long it may block

`--lock-timeout` limits the advisory lock wait and metadata lock waits.
Standalone repair always tries the advisory lock immediately. SQL files
follow two rules.

1. Put each `CREATE INDEX CONCURRENTLY` in its own file as the only
   statement. A build may wait for transactions to finish even after
   hours of work. A timeout can leave an invalid index. The runner sets
   `lock_timeout = 0` on the locked session in a separate statement before
   the build and restores the session default before recording success.
   Concurrent index removal and reconstruction also use unlimited lock
   waits. An explicit statement timeout still applies.
2. Start every other up migration with `SET LOCAL lock_timeout = '30s';`
   or a shorter positive limit. Ordinary DDL can queue application queries
   behind an exclusive lock request. Bounding the wait allows a later
   retry. The setting expires with the file's implicit transaction.

`TestMigrationsDeclareLockPolicy` checks these rules. The PostgreSQL tests
cover index builds waiting for writers, cancellation, recovery and bounded
ordinary DDL. For the first real concurrent index, verify its definition
and recovery on each supported PostgreSQL version and update release
notes. An eviction loses build progress.

### Concurrent index SQL format

Each embedded up file for a concurrent build supplies the version, name,
table, expected definition and SQL for replay. For example:

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS tekton_results_records_by_uid ON records
USING btree (object_uid) WHERE (object_uid IS NOT NULL);
```

Use the exact header above with unqualified lowercase identifiers.
Reserve the `tekton_results_` prefix for managed concurrent indexes.
The loader enforces this convention. Existing baseline indexes keep
their original names.

The suffix starting at `USING` must match PostgreSQL's `pg_get_indexdef` output,
including the access method, spacing, ordering and predicate parentheses.
The supported B-tree and GIN forms allow letters, digits, underscores,
parentheses, commas and whitespace. Whitespace between tokens may wrap.
Put any `--` comments before the statement. Use a unique name and end with
one semicolon. Other concurrent forms require extending the checks first.

The runner asks PostgreSQL to quote the actual schema name and disables
`quote_all_identifiers` on its own connections for consistent comparisons.
The baseline adoption checks stay frozen. Start each new table declaration
on its own line with `CREATE TABLE IF NOT EXISTS <name> (` so catalog
inspection also covers later tables. Test new tables with a live build.

## Adding a migration

1. Add `NNN_name.up.sql` and `NNN_name.down.sql`, where `NNN` is the next
   version. Versions are contiguous and zero-padded like `001`. State the
   file's lock policy as described in
   [Each file states how long it may block](#each-file-states-how-long-it-may-block):
   either the file is a single `CREATE INDEX CONCURRENTLY` statement, or its
   first line is `SET LOCAL lock_timeout = '30s';`.
2. Keep the migration **additive**. It must be correct when applied together
   with every earlier pending migration in one `migrate-up`, against
   existing data, while API servers and retention policy agents of earlier
   releases are still running and writing. Concretely:
   - Add columns to existing tables as nullable or with a default; never
     `SET NOT NULL` later.
   - Add nothing to `results` or `records` that an earlier release's writes
     could violate, and no new constraint of any kind on them: no unique
     index, `CHECK`, foreign key or trigger. New indexes on existing tables
     are non-unique and created `CONCURRENTLY`, one statement per file.
   - A new table that references `results` or `records` declares its foreign
     key `ON DELETE CASCADE` (or `ON DELETE SET NULL`): the retention policy
     agent of earlier releases deletes parent rows without knowing about the
     new table. `NOT VALID` does not help; it skips validating existing rows
     but still enforces the constraint on new writes and deletes.
   - Foreign keys between new tables that must hold for existing data are
     created `NOT VALID` and validated later by an administrative command,
     not by a migration.
   - Do not drop or rename objects that earlier releases use.
   - Make every statement idempotent: `CREATE TABLE IF NOT EXISTS`,
     `ADD COLUMN IF NOT EXISTS`, `CREATE INDEX IF NOT EXISTS`,
     `CREATE OR REPLACE FUNCTION`.

   The restriction is narrow on purpose: `results` and `records` are the
   only tables that writers of the previous release touch. New tables may
   use `NOT NULL`, `CHECK`, unique and foreign-key constraints freely, and
   new columns may carry a `CHECK` that accepts `NULL`. Integrity that an
   older writer cannot satisfy is enforced by the new writers, established
   by backfill and proven by verification before dependent features
   activate; it is not expressed in the schema during the transition.

   A change that cannot meet these rules (`SET NOT NULL`, a unique
   constraint over existing rows, a column type change, dropping a column)
   is not a numbered migration. A numbered migration has one precondition,
   "the previous version is applied", and must succeed unattended from any
   source version while older writers run. Such a change has more (every
   writer on a release ≥ X, backfill complete, verification passed), so it
   is implemented as a separate `results-admin` operation that checks those
   preconditions and refuses otherwise, with `--writes-paused` as the
   operator's assertion where a precondition cannot be read from the
   database. No such operation exists yet; build one when a change needs it.
3. Raise `RequiredSchemaVersion` in `migrations.go` to `NNN` **only if**
   code in the same release depends on objects the migration creates. Point
   it at the last migration whose objects the release's writers need
   (tables, columns), never at an index migration: index builds can take
   long and must not block the release from starting. Index-dependent
   features gate on index validity at runtime instead.

   Raising the version is a user-visible event. A release that does so must
   say so in its release notes, because a failed migration then blocks the
   new release's pods from starting (see
   [Releases that raise the required version](../../../../../docs/database-migrations.md#releases-that-raise-the-required-version)).
4. Do not change the expectations in `structure.go`. They describe the
   schema that releases without versioned migrations created and are used to
   adopt such databases; rule 2 guarantees that no migration adds objects
   they would reject (they tolerate extra tables, nullable or defaulted
   columns and non-unique indexes).
5. Write `NNN_name.down.sql` as the exact inverse, also idempotent
   (`DROP ... IF EXISTS`) and with the same lock policy as the up
   migration. Schema downgrades are not supported: releases never run down
   migrations, `migrate-to` refuses a target below the current version, and
   an application rollback runs the previous release against the newer
   schema (rule 2). Down files are kept so that this policy can change
   later without reconstructing the history. They are not optional
   because, like every published migration, they can never be fixed, so
   `TestDownMigrationsReverseUp` proves each one before it is published.

Published migration files are never edited, renamed or deleted; fix a
mistake with a new migration. CI rejects pull requests that modify an
existing `.sql` file
([`presubmit-ci.yaml`](../../../../../.github/workflows/presubmit-ci.yaml),
"Check published migrations are unchanged").

## Tests

- `go test ./pkg/api/server/db/migrations/` runs without a database:
  `TestEmbeddedMigrations` (contiguous versions, up/down pairs,
  `RequiredSchemaVersion` within range), `TestMigrationsAreAdditive` (the
  rules of step 2 above, enforced by `lintMigration` on every up migration
  after the baseline), `TestMigrationsDeclareLockPolicy` (step 1, on every up
  migration including the baseline) and unit tests for the compatibility rule
  and connection handling.
- `postgres_test.go` exercises adoption, drift detection, dirty state,
  lock timeouts and the real migrations against PostgreSQL. It runs
  every up migration twice (`TestMigrationsAreIdempotent`), runs every up
  migration inside an explicit transaction to see which ones PostgreSQL
  rejects with `25001` (`TestConcurrentlyMigrationsStandAlone`), steps every
  down migration from the latest version to an empty schema, checking that
  each restores the previous version's catalog and is idempotent, and then
  migrates up again (`TestDownMigrationsReverseUp`), and proves
  that a `SET LOCAL` in a file bounds a lock wait the connection leaves
  unbounded (`TestLockGuardIsEffective`):

  ```sh
  DB_URL="host=localhost port=5432 user=postgres password=postgres dbname=postgres sslmode=disable" \
    go test -tags=e2e ./pkg/api/server/db/migrations/
  ```

  `DB_URL`'s user must be allowed to create databases: every test runs in
  its own temporary database, so the tests are safe to run against a shared
  server. In CI, `test/e2e/e2e.sh` runs them against the e2e cluster's
  PostgreSQL, after the DB layer tests in `test/e2e/db/`.

  Add a PostgreSQL test for every new migration that does more than add a
  table or column, in particular for `CONCURRENTLY` index builds and for
  behaviour of the previous release's code against the new schema.
- CI runs both, plus the end-to-end install which waits for the
  `tekton-results-db-migrate` Job.

The `recovery_test.go` fixtures use the production runner against temporary
databases and test cancellation in child processes. The restart test uses
[disposable PostgreSQL in Kind](../../../../../test/e2e/README.md#disposable-postgresql).
It ignores `DB_URL` and replaces only the disposable pod. Run it from the
repository root after installing Results in the Kind cluster.

```sh
KIND_CLUSTER_NAME=tekton-results CGO_ENABLED=1 go test -v -race -count=1 -parallel=1 \
  -tags=e2e,migration_restart -run '^TestRestartDuringConcurrentIndex$' ./pkg/api/server/db/migrations
```
