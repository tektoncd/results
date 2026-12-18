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
| `admin.go` | `MigrateUp`, `MigrateTo`, `Force`, connection handling and the advisory lock that serialises runners. Adoption of a legacy database happens here. |
| `structure.go` | The expected shape of the baseline tables, used to adopt a legacy database. Frozen; see below. |
| `migrations_test.go` | Layout, lint and unit tests, no database needed. |
| `postgres_test.go` | Tests against a real PostgreSQL (`-tags=e2e`, `DB_URL`). |

## How a migration runs

- golang-migrate records `version = N, dirty = true` in `tekton_results_schema_migrations`
  *before* executing `NNN.up.sql` and clears `dirty` afterwards. Each file
  is sent to PostgreSQL as one `Exec` with no parameters, which pgx sends as
  a simple query; PostgreSQL executes a multi-statement simple query as one
  implicit transaction, so a file is rolled back as a whole on error.
- Any interruption leaves the database dirty at `N`, even when the
  transaction was rolled back. `migrate-up` refuses a dirty database; the
  operator repairs it with `force`. This is why migrations must be
  idempotent: repair is then always `force <N-1> --repaired` + `migrate-up`.
  For a dirty baseline, `<N-1>` is `0`, which erases the history so that the
  next `migrate-up` applies the baseline again or adopts the tables it
  finds.
- The **effective version** used by the startup check is `version` when
  clean and `version - 1` when dirty, so code never depends on a migration
  that has not completed.
- Only one runner migrates at a time (golang-migrate advisory lock, bounded
  by `--lock-timeout`).

### Each file states how long it may block

`lock_timeout` bounds how long a statement waits to *acquire* a lock, not how
long it runs. The two kinds of migration need opposite values, and the
connection cannot supply both:

- `CREATE INDEX CONCURRENTLY` waits for concurrent transactions to finish,
  twice, and those waits are lock waits. Under a `lock_timeout` the build
  aborts as soon as one other session is older than the timeout, after
  however many hours it had already spent, and leaves an `INVALID` index
  that `IF NOT EXISTS` then skips on every retry. It must wait without a
  bound. Elapsed time is not a useful signal either: the same migration
  takes seconds on a new installation and hours on an old one.
- Ordinary DDL takes `ACCESS EXCLUSIVE`. If it queues behind one slow
  session, every query on the table queues behind it, so it must give up
  quickly and be retried.

So the file decides, not the runner:

1. A migration that builds an index `CONCURRENTLY` is **exactly that one
   statement**. PostgreSQL rejects `CONCURRENTLY` inside a transaction block,
   including the implicit one, with SQLSTATE `25001` before doing any work,
   so such a file cannot set `lock_timeout` and does not need to — it
   inherits the connection's.
2. Every other up migration **begins with `SET LOCAL lock_timeout = '30s';`**.
   `SET LOCAL` inside the file's implicit transaction applies to the
   statements that follow and ends with the file, so it cannot leak into the
   next migration on the same connection.

`TestMigrationsDeclareLockPolicy` checks that each file says which of the two
it is, and the PostgreSQL tests prove that the server behaves as assumed.

### Before adding the first `CONCURRENTLY` migration

No migration builds an index yet. The first one that does is also the first
that can run for hours, and three things that are fine today stop being fine
at that moment. This work is planned; do not add a `CONCURRENTLY` migration
without it.

1. **The connection's `lock_timeout` must become `0`.** The runner still
   defaults to `--lock-timeout 30s`, which is right for the DDL we have and
   wrong for an index build: it would abort the build in one of its waits,
   hours in, leaving an `INVALID` index behind. The migration advisory lock
   needs a wait bound of its own at the same time, because `lock_timeout` is
   currently the only thing bounding it and golang-migrate acquires it on a
   context that cannot be cancelled.
2. **The documented wait is too short.** `docs/database-migrations.md` tells
   operators to run `kubectl wait job/tekton-results-db-migrate
   --timeout=10m`, and `--timeout=30m` in the pre-upgrade recipe. A healthy
   build can exceed both, so the documented command would report failure on a
   migration that is working. Raise them, and say in the release notes that
   the Job runs for as long as the build takes — including that it holds off
   autovacuum on that table meanwhile.
3. **Interrupting a build does not currently work.** `migrate-up` blocks for
   the whole statement — PostgreSQL has no asynchronous submission, and the
   runner must stay to release the advisory lock and record the result — but
   cancellation is only checked *between* migrations, and `statement_timeout`
   is `0`. Deleting the Job's pod therefore means SIGTERM, grace period,
   SIGKILL, and a backend that keeps building and keeps holding the advisory
   lock until it next writes to a socket nobody is reading. Recovery also has
   to drop the `INVALID` index before re-running, which `IF NOT EXISTS` will
   not do for you.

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
  `force`, lock timeouts and the real migrations against PostgreSQL. It runs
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
