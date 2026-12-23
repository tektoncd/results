# Database migrations

Tekton Results stores its database schema as versioned SQL migrations in
[`pkg/api/server/db/migrations`](../pkg/api/server/db/migrations). The
migrations are compiled into the `results-admin` binary, which applies them.
The API server and the retention policy agent never change the schema. At
startup they only read the recorded schema version and refuse to start if it
is not compatible.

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

Each release contains the `tekton-results-db-migrate` Job, which runs
`results-admin migrate-up`. Apply the release as usual:

```sh
kubectl apply -f release.yaml
kubectl wait job/tekton-results-db-migrate -n tekton-pipelines --for=condition=complete --timeout=10m
```

New API server pods exit with an explanatory message until the Job has
completed, and Kubernetes restarts them. Pods of the previous release keep
serving in the meantime.

If a pod of the Job fails, Kubernetes retries it in a new pod.
`kubectl logs job/tekton-results-db-migrate` shows the logs of one pod only;
to see all attempts, run:

```sh
kubectl logs -n tekton-pipelines -l job-name=tekton-results-db-migrate --prefix
```

A finished Job, with its pods and logs, is kept for six hours and then
deleted. A Job's pod template cannot be changed, so applying a different
release within that window fails with `spec.template: ... field is
immutable` for this Job only; everything else in the release is applied.

This conflict only arises when the release file is applied directly. The
Tekton operator removes the existing manifests before it applies the new
ones, so it deletes and re-creates the Job itself as part of an upgrade;
there, do not delete or replace `tekton-results-db-migrate` by hand, because
the operator owns it and reverts the change.

To resolve it, replace just the Job from the release file, which deletes it
and creates it again, and runs the new release's `migrate-up`:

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
| `status` | Print the recorded version, dirty flag, effective version, latest embedded version, the version this release requires (`required`) and the version the API server and retention policy agent will require (`effectiveRequired`, which differs from `required` while [the required version is overridden](#overriding-the-required-version)), as JSON. |
| `check` | Exit non-zero unless the API server and retention policy agent can start against the database, taking an override of the required version into account. |
| `migrate-up` | Apply all pending migrations. A database from a release without versioned migrations is adopted first if its tables match the baseline definition. A schema a later release has already migrated is left unchanged. |
| `migrate-to <version>` | Apply migrations up to `<version>`. Downgrades are refused. |

Place global flags before the command, as in
`results-admin --connect-timeout=20s migrate-up`. The timeouts are
`--connect-timeout` (default `10s`), `--lock-timeout` (default `30s`) and
`--statement-timeout` (default unlimited).
Only one migration runs at a time; a second one waits for the lock up to
`--lock-timeout` and then fails. `--lock-timeout` does not decide how long a
schema change may wait for a table: each migration states that itself, because
building an index without blocking writers has to wait as long as it takes
while other schema changes must give up quickly. Raising `--lock-timeout` does
not make schema changes more patient, and it can make a long index build fail. `--wait-for-database` (default `0`) keeps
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

Run `results-admin status` using the migration Job's image and database
settings. In the cluster, use a one-off Pod with the same ConfigMap and
Secret as the Job. Check the Job and its logs too.

- If `dirty` is false, resolve the reported error and
  [re-create the migration Job](#changing-the-database-after-installation)
  if it exhausted its retries.
- If `dirty` is true, the migration may still be running. Wait for it to
  finish. The runner sets this flag before executing the SQL and clears it
  only after recording success.
- If the runner has stopped and `dirty` remains true, save the status output
  and Job logs for your database administrator. Both migration commands
  refuse to change a dirty database. This version of `results-admin` has
  no recovery command. Do not mark a version complete based on the flag
  alone. The SQL may have committed or rolled back.

While the database is dirty at version N, the API server and retention
policy agent can start if they require at most version N−1. See
[Releases that raise the required version](#releases-that-raise-the-required-version).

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
