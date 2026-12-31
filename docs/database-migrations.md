# Database migrations

Tekton Results stores its database schema as versioned SQL migrations in
[`pkg/api/server/db/migrations`](../pkg/api/server/db/migrations). The
migrations are compiled into the `results-admin` image. Use the Kubernetes
Job shipped with the target release for all schema administration. This
keeps the SQL, recovery checks and administration commands together.
The API server and the retention policy agent never change the schema. At
startup they check compatibility using read-only queries.

This page is for people who install and operate Tekton Results. Developers
changing the schema should read the
[developer guide](../pkg/api/server/db/migrations/README.md).

## How versions work

- Migrations are numbered and applied in order, one at a time, even within a
  single `migrate-up`. The database records the version of the last
  migration together with a `dirty` flag in the
  `tekton_results_schema_migrations` table. The flag is set while that
  migration runs and cleared when it completes.
- The **effective version** is the last migration that has fully completed:
  the recorded version when it is clean, and one less when it is dirty. For
  example, upgrading from 3 to 5 records 4 (dirty), 4, 5 (dirty), then 5;
  the effective version moves 3, 3, 4, 4, 5.
- Each release requires a minimum schema version (`RequiredSchemaVersion` in
  [`migrations.go`](../pkg/api/server/db/migrations/migrations.go)). A
  process starts only if the effective version is at or above it; otherwise
  it exits and is restarted until the migrations catch up.
- Migrations are additive, so a schema at a higher version keeps serving
  older releases. Several releases can share a schema, and upgrading across
  several releases at once applies all pending migrations in one step.
- The schema only moves forward. Schema downgrades, for example from
  version 2 to version 1, are not supported, and `results-admin` refuses
  them. To roll back, deploy the previous release: the schema stays at its
  higher version, which the previous release runs against.
- Most releases keep the required version of the release before them. A
  release that raises it says so in its release notes; see
  [Releases that raise the required version](#releases-that-raise-the-required-version).

## Installing and upgrading

The examples in this guide use the standalone namespace `tekton-pipelines`.
If Tekton Results is installed in a different namespace, use that namespace
in every command. On OpenShift, the Tekton Operator typically installs
Tekton Results in `openshift-pipelines`.

Each release contains the `tekton-results-db-migrate` Job. It runs
`results-admin --wait-for-database=10m migrate-up` to wait for PostgreSQL
and apply pending migrations. Apply the release as usual:

```sh
kubectl apply -f release.yaml
kubectl wait job/tekton-results-db-migrate -n tekton-pipelines --for=condition=complete --timeout=10m
```

The wait timeout only limits how long `kubectl` waits. A healthy index build
can take hours. Check [migration status](#recovering-from-a-failed-migration)
before retrying. Schedule the Job on a node that can run uninterrupted.
An eviction, node drain or restart can discard the entire build. A retry
starts it from the beginning.

New API pods restart until the schema version they require is available.
Pods of the previous release keep serving in the meantime.

The Job does not retry a failed pod (`backoffLimit: 0`). If a migration
fails or is cancelled, inspect the logs and [check the migration
state](#recovering-from-a-failed-migration). Even a new release Job refuses
to continue while the migration history is dirty.

```sh
kubectl logs job/tekton-results-db-migrate -n tekton-pipelines
```

For standalone installs, collect logs within 24 hours of Job completion or
failure. Kubernetes can then remove the Job and its pods. You can still
inspect the database with a one-off `status` Job after the logs expire.
The Tekton Operator removes the TTL and manages its own Job lifecycle.

A Job's pod template cannot be changed, so applying a different
release within that window fails with `spec.template: ... field is
immutable` for this Job only; everything else in the release is applied.

This conflict only arises when the release file is applied directly. The
Tekton operator removes the existing manifests before it applies the new
ones, so it deletes and re-creates the Job itself as part of an upgrade;
there, do not delete or replace `tekton-results-db-migrate` by hand, because
the operator owns it and reverts the change.

For a standalone upgrade within 24 hours, you can delete the **finished**
Job before applying the new release. Save its logs first.

```sh
kubectl delete job tekton-results-db-migrate -n tekton-pipelines
```

If you already applied the release and hit the immutable template error,
replace only the finished Job from the new release file.

```sh
kubectl apply -f release.yaml -l app.kubernetes.io/name=tekton-results-db-migrate --force
kubectl wait job/tekton-results-db-migrate -n tekton-pipelines --for=condition=complete --timeout=10m
```

Always restrict `--force` to the Job with the label selector as shown; never
use it on the whole release file.
Do not replace the Job while a migration is running!

Rolling back to an earlier release within the window does not need the Job
at all: the earlier release runs against the newer schema, and applying its
release file fails only for the Job. After the window, when the Job has been
deleted, applying the earlier release creates it again; it finds the schema
already above its own latest migration, reports that there is nothing to
apply, and completes.

`migrate-up` is idempotent; running it again on an up-to-date database, or on
a database a later release has already migrated, does nothing.

### Database privileges

By default the migration Job, the API server and the retention policy agent
all use the credentials in the `tekton-results-postgres` Secret. The Job
creates and changes tables and indexes, so its role needs the `CREATE`
privilege on the schema Tekton Results uses (`public` by default) and must own
the Tekton Results tables. The API server and the retention policy agent need
`SELECT`, `INSERT`, `UPDATE` and `DELETE` on the Tekton Results tables, and
`SELECT` on the migration history table `tekton_results_schema_migrations`
for the version check they run at startup.

If the role of the API server and the retention policy agent must not change
the schema, give the Job a role of its own. In the examples below,
`results_admin` is the Job's role, `results_app` the role in
`tekton-results-postgres`, and `public` the schema Tekton Results uses.

1. Both roles must use the same schema. Tekton Results does not choose one:
   it uses the first schema in the role's `search_path`, which by default is
   a schema named like the role if one exists, and `public` otherwise.
   Connected as `results_app`, find the schema with `SELECT current_schema();`
   and use it instead of `public` in all the statements below. Then, as the
   owner of the schema or a superuser, give both roles access to it and set
   the Job's role to use it:

   ```sql
   GRANT CREATE, USAGE ON SCHEMA public TO results_admin;
   GRANT USAGE ON SCHEMA public TO results_app;
   ALTER ROLE results_admin SET search_path = public;
   ```

2. Only when adopting a database created by an earlier release: transfer the
   ownership of its tables to the Job's role, and grant the application role
   access to them in the same transaction, so that the running API server and
   retention policy agent do not lose access in between. Run this as a
   superuser, or as the current owner of the tables if that role can
   `SET ROLE results_admin`. Each `ALTER TABLE` waits for the queries running
   on its table and blocks new ones until the transaction ends.

   ```sql
   BEGIN;
   ALTER TABLE public.results OWNER TO results_admin;
   ALTER TABLE public.records OWNER TO results_admin;
   GRANT SELECT, INSERT, UPDATE, DELETE ON public.results, public.records TO results_app;
   COMMIT;
   ```

3. As the Job's role, let the application role use the tables the Job
   creates now and in later releases, and grant access to the tables that
   already exist:

   ```sql
   ALTER DEFAULT PRIVILEGES IN SCHEMA public
     GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO results_app;
   GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO results_app;
   ```

   This also lets the application role write to the migration history table;
   to keep it read-only for that role, revoke the write privileges on
   `tekton_results_schema_migrations` once the Job has created it.

4. Create a Secret, for example `tekton-results-postgres-admin`, with the
   `POSTGRES_USER` and `POSTGRES_PASSWORD` of the Job's role, and apply the
   release with the Job's credentials taken from it, for example with this
   patch in a kustomize overlay:

   ```yaml
   apiVersion: batch/v1
   kind: Job
   metadata:
     name: tekton-results-db-migrate
     namespace: tekton-pipelines
   spec:
     template:
       spec:
         containers:
           - name: db-migrate
             env:
               - name: DB_USER
                 valueFrom:
                   secretKeyRef:
                     name: tekton-results-postgres-admin
                     key: POSTGRES_USER
               - name: DB_PASSWORD
                 valueFrom:
                   secretKeyRef:
                     name: tekton-results-postgres-admin
                     key: POSTGRES_PASSWORD
   ```

   If the Job already ran with the application role and failed, delete it and
   apply the overlay again.

### Releases that raise the required version

Most releases do not raise `RequiredSchemaVersion`, and their migrations can
fail or run long without affecting the running release. A release that does
raise it says so in its release notes. For such a release, if the migration
fails, no pod of the new release can start until the database is repaired
(see [Recovering from a failed migration](#recovering-from-a-failed-migration)):

- Applying `release.yaml` keeps the previous release's pods serving while
  the new ones restart, so the installation is degraded but available.
- The Tekton operator removes the previous release's Deployments before it
  creates the new ones, so the installation is unavailable until repaired.

To take the risk out of the upgrade itself, run the new release's
migrations first, while the previous release keeps serving, and apply the
release only after they completed:

```sh
kubectl apply -f release.yaml -l app.kubernetes.io/name=tekton-results-db-migrate --force
kubectl wait job/tekton-results-db-migrate -n tekton-pipelines --for=condition=complete --timeout=30m
kubectl apply -f release.yaml
```

With the operator, do not modify or replace `tekton-results-db-migrate`: the
operator owns it and reverts changes. Instead, before upgrading the
operator, run `results-admin migrate-up` with the new release's image from a
Job under a different name that the operator does not manage. The simplest
way is to copy the installed Job, which already carries the database
settings the operator applied, rename it, drop the labels and owner the
operator uses to recognise it, and swap in the new image (the
`results-admin` image reference is in the new release's `release.yaml`):

```sh
kubectl get job tekton-results-db-migrate -n tekton-pipelines -o json \
  | jq 'del(.status, .metadata.uid, .metadata.resourceVersion, .metadata.creationTimestamp,
            .metadata.generation, .metadata.managedFields, .metadata.ownerReferences,
            .metadata.labels, .metadata.annotations, .spec.selector,
            .spec.template.metadata.labels)
        | .metadata.name = "results-db-migrate-pre-upgrade"
        | .spec.backoffLimit = 0
        | .spec.template.metadata.labels["app.kubernetes.io/version"] = "<new release version>"
        | .spec.template.spec.containers[0].args = ["--wait-for-database=10m", "migrate-up"]
        | .spec.template.spec.containers[0].image = "<results-admin image of the new release>"' \
  | kubectl apply -f -
kubectl wait job/results-db-migrate-pre-upgrade -n tekton-pipelines --for=condition=complete --timeout=30m
kubectl delete job results-db-migrate-pre-upgrade -n tekton-pipelines
```

Once it completes, upgrade the operator; the release's own Job then finds
nothing to do. If the installed Job has already been removed, take the Job
from the new release's `release.yaml` instead, rename it and remove its
labels before applying.

### Upgrading from a release without versioned migrations

Releases before versioned migrations created the schema on API server
startup, so their databases have the Results tables but no version history.
No extra step is needed: apply the new release as above. Before migrating,
the migration Job checks that the existing tables match the definition those
releases created and, if they do, records them as schema version 1. Existing
data is not changed, and API servers of the earlier release keep serving
until they are replaced.

Databases created by releases before v0.5.0 are not supported. Those
releases created the schema from a SQL script whose tables differ from the
ones later releases create, so the migration Job refuses to adopt them.

If the tables differ, for example because the database was changed outside
Tekton Results, the Job fails and its log lists every difference:

```sh
kubectl logs job/tekton-results-db-migrate -n tekton-pipelines
```

Fix the reported differences, then re-create the Job from the release file
you installed, as described in
[Changing the database after installation](#changing-the-database-after-installation)
(the Job's template is unchanged, so `--force` would not re-create it).

## Administration

`results-admin` reads the same configuration as the API server (the
`tekton-results-api-config` ConfigMap mounted at `/etc/tekton/results`, plus
`DB_USER` and `DB_PASSWORD` from the environment). If `DB_SSLMODE` requires a
custom CA certificate, the migration Job needs that certificate mounted as
well, like the API server and the retention policy agent do; see
[The database migration Job](./database-ssl-mode-custom-CA-cert.md#the-database-migration-job).

| Command | Purpose |
|---|---|
| `status` | Print schema versions, runner, index health, progress and the next action as JSON. |
| `check` | Exit non-zero unless the API server and retention policy agent can start against the database, taking an override of the required version into account. |
| `migrate-up` | Apply all pending migrations. A database from a release without versioned migrations is adopted first if its tables match the baseline definition. A schema a later release has already migrated is left unchanged. |
| `migrate-up --repair-interrupted` | Explicitly repair an eligible interruption and apply pending migrations under the same lock. |
| `repair --dry-run` | Preview the proposed cleanup and history change without taking a migration lock or writing to the database. |
| `repair` | Apply recovery immediately without a prompt. Run `migrate-up` afterward. |
| `repair --index <name> --dry-run` | Preview recovery of one applied index without changing the database. |
| `repair --index <name>` | Rebuild one missing or invalid managed index with clean migration history. |
| `cancel-migration` | Cancel an active migration or named index repair and check the outcome. |
| `migrate-to <version>` | Apply migrations up to `<version>`. Downgrades are refused. |

Place global flags before the command, as in
`results-admin --connect-timeout=20s migrate-up`. The timeouts are
`--connect-timeout` (default `10s`), `--lock-timeout` (default `30s`) and
`--statement-timeout` (default unlimited).
A second runner waits up to `--lock-timeout` for the migration lock.
With `--lock-timeout=0`, the migration lock still has a 30-second limit.
Standalone repair refuses a busy migration lock immediately.

Ordinary schema migrations set a local lock timeout of up to 30 seconds.
Concurrent index creation and removal wait for other transactions without
a lock timeout, including during repair. No special flags are needed for
a busy database. An explicit `--statement-timeout` still limits total runtime
per statement.

`--wait-for-database` (default `0`) keeps
retrying for the given duration while the database is not reachable yet,
for example while it is still starting; rejected logins and other errors
fail immediately. A connection attempt still in progress when that duration
ends is not cut short; each attempt is bounded by `--connect-timeout`, per
host when several hosts are configured. Before each retry it reads the
configuration file again, so
database settings changed in the `tekton-results-api-config` ConfigMap while
it waits are used. Kubernetes updates a mounted ConfigMap within about a
minute; values passed as environment variables, such as the credentials from
the `tekton-results-postgres` Secret, are fixed for the life of the pod. The
migration Job uses `--wait-for-database=10m`, so it does not fail when it
starts before the database or before the database settings are in place.

## Changing the database after installation

Use this procedure when the database settings change after the release was
applied, for example when Tekton Results was installed with the default
settings and is then pointed at an external database, or when switching from
the bundled database to an external one. Data is not copied between
databases.

1. Change the settings in the `tekton-results-api-config` ConfigMap and the
   credentials in the `tekton-results-postgres` Secret.
2. Run the migration Job against the new database. If the Job from the
   installation is still waiting for the database and the credentials did
   not change, it picks up the new ConfigMap settings by itself; wait for it
   to complete. Otherwise, re-create only the Job from the release file you
   installed. Do not apply the whole file again: that would overwrite the
   ConfigMap with the release defaults.

   ```sh
   kubectl delete job tekton-results-db-migrate -n tekton-pipelines --ignore-not-found
   kubectl apply -f release.yaml -l app.kubernetes.io/name=tekton-results-db-migrate
   kubectl wait job/tekton-results-db-migrate -n tekton-pipelines --for=condition=complete --timeout=10m
   ```

   Use the same file you installed (`release.yaml` or `release_base.yaml`).
3. Restart the components that read the database settings at startup:

   ```sh
   kubectl rollout restart deployment tekton-results-api tekton-results-retention-policy-agent -n tekton-pipelines
   ```

Running the Job before the restart lets the existing pods keep serving from
the old database until the new one is ready, and the restarted pods start
without waiting.

## Recovering from a failed migration

### Inspect the release Job

Use the Job manifest from the release being installed. Keep the database
settings, Secret, CA mounts and migration role of your installation.
Connect directly to PostgreSQL. Transaction and statement pooling can move
a query away from the session holding the migration lock.

To inspect state even after Job logs expire, create a one-off Job from the
release file. For example, with `yq` v4 and `kubectl`:

```sh
job=$(yq 'select(.kind == "Job" and .metadata.name == "tekton-results-db-migrate") |
  del(.metadata.name, .metadata.labels) |
  .metadata.generateName = "results-admin-" |
  .spec.backoffLimit = 0 |
  .spec.template.spec.containers[0].args = ["status"]' release.yaml |
  kubectl create -n tekton-pipelines -f - -o name)
kubectl logs -n tekton-pipelines -f "$job"
```

The table below shows the command inside the Job. To take the next step,
repeat the example with the corresponding arguments, for example
`["repair", "--dry-run"]` or `["migrate-up"]`. Keep the image and Pod
version label from the same release. Each invocation creates a new Job.

| State | Meaning | Next command |
|---|---|---|
| `uninitialized-empty` | No migration history or Results tables | `results-admin migrate-up` |
| `uninitialized-legacy` | Tables exist and need validation before adoption | `results-admin migrate-up` |
| `clean` | Pending migrations | `results-admin migrate-up` |
| `clean` | All migrations recorded | `results-admin check` |
| `ahead` | A newer release already migrated this database | `results-admin check` |
| `uninitialized-empty` | A runner holds the lock before initialization | `results-admin status` |
| `uninitialized-legacy` | A runner holds the lock during adoption | `results-admin status` |
| `clean` | A runner holds the lock or an index is being built | `results-admin status` |
| `ahead` | A runner holds the lock on a newer schema | `results-admin status` |
| `clean` | An applied managed index needs recovery | `results-admin repair --index <name>` |
| `clean` | A managed index name collides with another object or its table is missing | `""` |
| `interrupted` | An index or table does not match the interrupted migration | `""` |
| `invalid-history` | Migration history contains multiple rows or a nonpositive version | `""` |
| `migrating` | A migration is running | `results-admin status` |
| `interrupted` | No runner owns the migration and it is safe to repair | `results-admin repair` |
| `interrupted` | A build is active, recovery is unsafe or a newer image is needed | `results-admin status` |

Read `message` for the reason behind `next`. A runner can hold the lock
between files even while history is clean. Check status again in that case.
If the image is too old, repeat the status Job with the upgrading release's
image. An empty `next` (`""`) means there is no safe automatic recovery
command. Save status and Job logs for Tekton Results support. If someone
manually created a conflicting object, ask its creator to resolve the
collision and recheck status. For `invalid-history`, `status` returns JSON
and exits successfully. Startup checks and migration commands refuse
malformed history. Do not edit the migration history manually.

An invalid index created manually does not change `next`. Ask its creator
to investigate. If all migrations are complete and no managed index needs
repair, `next` remains `results-admin check`.

The JSON includes `initialized`, `version`, `dirty`, `effective`, `latest`,
`required` and `effectiveRequired` (including any override). A dirty row
means work started. Only the migration lock tells you whether a runner is
still present. The `runner` field reports its PID, application, activity,
query elapsed time and wait event when visible. Match that PID to
`builds` for the phase and block counters. Counters can reset between
phases. Some details are hidden from other database roles.

If the Pod is gone but the same runner remains `idle`, wait five minutes
and repeat `status`. PostgreSQL 14 and later close idle migration sessions
after that interval. Active statements can take hours. If the idle holder
persists, save the report and Job logs for Tekton Results support.

### Recover one index

`indexesReady` reports whether the release's managed concurrent indexes have
been verified. A compatible schema alone does not guarantee index readiness.
Inspect `indexes` for each index's state. A usable index is `present` and a
live build is `building`. An index from a pending migration can be `missing`
until you run `migrate-up`. Resolve interrupted migrations first.

Names beginning with `tekton_results_` are reserved for managed indexes.
A conflicting definition detected before a build leaves history at the
previous clean version. Results never removes a conflicting object.

With clean history, follow the exact `next` command for a `missing` or
`invalid` index from an applied migration. Pause independent schema changes.
For example, if `status` names `tekton_results_records_by_uid`, use these arguments in
separate Jobs with the same release image.

1. Optionally preview with `["repair", "--index", "tekton_results_records_by_uid", "--dry-run"]`.
2. Run `["repair", "--index", "tekton_results_records_by_uid"]` to recreate and verify it.
3. Run `["status"]` again. Repeat for the next index if needed.

Each repair leaves migration history unchanged. If a build is interrupted,
check status and repeat the named repair when ready. A `mismatched` index
or a missing target table requires Tekton Results support. Repair refuses
to build an index on a table in a different schema. It preserves healthy,
unique, constraint-backed and unrelated indexes.

### Stop or recover a migration

Inspect Job logs and run `["status"]` to check progress. A long wait alone
does not prove a runner is stuck. To stop an active migration or a named
index repair, run `["cancel-migration"]` in a separate Job using the same
release and migration role. It immediately requests cancellation of the
verified active statement. Check status again because the operation can
finish during cancellation.

After confirmed cancellation the stopped Job fails and does not retry.

- A migration leaves dirty history. Explicitly repair it before replay.
- A named repair leaves history clean. During its drop or build,
  `runner.repairIndex` identifies the index. When ready, repeat the
  `repair --index` command recommended by status if the index still needs
  work. A plain `repair` is only for dirty history.

If a Job failed before a migration started and history is clean, you can
run `["migrate-up"]` again without repair.

When you are ready to resume an eligible interrupted migration, pause
independent schema changes. Optionally preview the repair with
`["repair", "--dry-run"]`. Choose one of these recovery paths.

- Run `["migrate-up", "--repair-interrupted"]` in a one-off Job to repair
  and replay under the same lock.
- Run `["repair"]` to restore clean history, then run `["migrate-up"]` in
  another Job when ready to replay.

Both paths recheck the database under lock, remove only invalid indexes
matching the interrupted migration's expected definition and restore the
previous clean version. For version 1, repair removes the history row.
On replay, the Job validates and adopts the baseline tables if they
committed, or creates them if the baseline rolled back.

If the Job reports a permissions error, check ownership and grants. For
storage exhaustion, free space before retrying. After a database shutdown
or connection loss, reconnect and check status. For login or TLS errors,
check the Secret, hostname and CA mount. A lock timeout can roll back DDL
or leave an invalid index. Check status before retrying. Keep the underlying
database error from the Job logs for support.

## Overriding the required version

If a release declares a higher required version than its code actually
needs and you cannot run its migrations yet, you can set
`DB_SCHEMA_REQUIRED_VERSION_OVERRIDE` in the API configuration to the version
to require instead. The API server and retention policy agent log a warning
on every start while the override is set, and `results-admin check` and
`status` print one too. Remove it once the database has
been migrated. The override is compared with the effective version like the
required version is; it does not bypass an uninitialized database.

## Changing the schema

Schema changes are made by adding migration files to this repository, not
by editing the database. Migrations only add objects and never require
writers to stop, which is what lets an upgrade be a plain apply of the
release, and a rollback a plain apply of the previous one. Changes that
would need all writers on a newer release first, such as making a column
required, are not migrations; if one is ever needed it ships as a separate
`results-admin` command that checks its preconditions and is run on request,
and the release notes say so. The rules for writing a migration, raising
the required version and testing are in the developer guide at
[`pkg/api/server/db/migrations/README.md`](../pkg/api/server/db/migrations/README.md).
