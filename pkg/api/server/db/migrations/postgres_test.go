//go:build e2e

// Copyright 2026 The Tekton Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	migratepgx "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	resultsdb "github.com/tektoncd/results/pkg/api/server/db"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// These tests need a PostgreSQL server where DB_URL's user may create
// databases, for example:
//
//	DB_URL="host=localhost port=5432 user=postgres password=postgres dbname=postgres sslmode=disable" \
//	  go test -tags=e2e ./pkg/api/server/db/migrations/
//
// Every test runs in its own temporary database.

var opts = Options{ConnectTimeout: 10 * time.Second, LockTimeout: 10 * time.Second}

func tempDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	base := os.Getenv("DB_URL")
	if base == "" {
		t.Skip("DB_URL not set")
	}
	cfg, err := pgx.ParseConfig(base)
	if err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	name := fmt.Sprintf("results_migrations_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})

	var dsn string
	if u, err := url.Parse(base); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		u.Path = "/" + name
		dsn = u.String()
	} else {
		dsn = base + " dbname=" + name
	}
	db, err := Open(dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return dsn, db
}

func exec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func wantErr(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Fatalf("error = %v, want containing %q", err, substr)
	}
}

// gormSchema creates the schema the way releases before versioned migrations
// did.
func gormSchema(t *testing.T, dsn string) {
	t.Helper()
	gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := gdb.AutoMigrate(&resultsdb.Result{}, &resultsdb.Record{}); err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := gdb.DB()
	sqlDB.Close()
}

func TestConnectDoesNotRetryRejectedLogin(t *testing.T) {
	dsn, _ := tempDB(t)
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	bad := fmt.Sprintf("host=%s port=%d user=%s password=wrong-%d dbname=%s sslmode=disable",
		cfg.Host, cfg.Port, cfg.User, time.Now().UnixNano(), cfg.Database)
	o := opts
	o.WaitTimeout = time.Minute
	start := time.Now()
	_, err = Connect(context.Background(), bad, o)
	if err == nil {
		t.Fatal("Connect() with a wrong password succeeded")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("Connect() retried a rejected login for %s", elapsed)
	}
}

func TestMigrateUp(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)

	_, err := Check(ctx, db, RequiredSchemaVersion)
	wantErr(t, err, "run `results-admin migrate-up`")

	latest, err := Latest()
	if err != nil {
		t.Fatal(err)
	}
	s, err := MigrateUp(ctx, dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Status{Initialized: true, Version: int(latest)}); s != want {
		t.Fatalf("status = %+v, want %+v", s, want)
	}
	// A table missed by SQL discovery would be invisible to build monitoring.
	var unobserved string
	if err := db.QueryRowContext(ctx, `SELECT coalesce(string_agg(tablename, ', '), '')
 FROM pg_tables WHERE schemaname=current_schema() AND tablename<>$1
 AND NOT (tablename=ANY($2))`, migrationsTable, embedded.tables).Scan(&unobserved); err != nil || unobserved != "" {
		t.Fatalf("unobserved migration tables %q: %v", unobserved, err)
	}
	if _, err := MigrateUp(ctx, dsn, opts); err != nil {
		t.Fatalf("second migrate-up: %v", err)
	}
	if _, err := Check(ctx, db, RequiredSchemaVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := Check(ctx, db, latest+1); err == nil {
		t.Fatal("Check accepted a version newer than the schema")
	}
	_, err = MigrateTo(ctx, dsn, opts, latest-1)
	if latest > 1 {
		wantErr(t, err, "downgrades are not supported")
	}
}

// TestBaselineStructure keeps the hand-coded expectations in structure.go in
// step with the baseline migration and with the GORM models.
func TestBaselineStructure(t *testing.T) {
	ctx := context.Background()
	t.Run("baseline migration", func(t *testing.T) {
		dsn, db := tempDB(t)
		if _, err := MigrateTo(ctx, dsn, opts, 1); err != nil {
			t.Fatal(err)
		}
		if err := ValidateStructure(ctx, db); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("gorm models", func(t *testing.T) {
		dsn, db := tempDB(t)
		gormSchema(t, dsn)
		if err := ValidateStructure(ctx, db); err != nil {
			t.Fatal(err)
		}
	})
}

func TestValidateStructureDrift(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		stmts []string
		want  string
	}{
		{"missing table", []string{"DROP TABLE records"}, "records: missing table"},
		{"missing column", []string{"ALTER TABLE records DROP COLUMN etag"}, "records.etag: missing column"},
		{"changed type", []string{"ALTER TABLE results ALTER COLUMN name TYPE text"}, "results.name: got text"},
		{"dropped default", []string{"ALTER TABLE results ALTER COLUMN created_time DROP DEFAULT"}, "results.created_time"},
		{"required extra column", []string{"ALTER TABLE results ADD COLUMN x int NOT NULL"}, "results.x: unexpected NOT NULL"},
		{"missing unique index", []string{"DROP INDEX results_by_name"}, "results(parent,name): missing unique index"},
		{"non-unique lookup index", []string{"DROP INDEX records_by_name", "CREATE INDEX records_by_name ON records(parent, result_name, name)"}, "records(parent,result_name,name): missing unique index"},
		{"partial unique index", []string{"DROP INDEX results_by_name", "CREATE UNIQUE INDEX results_by_name ON results(parent, name) WHERE name <> ''"}, "want a valid plain btree"},
		{"extra unique index", []string{"CREATE UNIQUE INDEX x ON records(name)"}, "unexpected unique index"},
		{"missing foreign key", []string{"ALTER TABLE records DROP CONSTRAINT fk_records_result"}, "missing foreign key"},
		{"changed foreign key", []string{"ALTER TABLE records DROP CONSTRAINT fk_records_result", "ALTER TABLE records ADD CONSTRAINT fk FOREIGN KEY (parent, result_id) REFERENCES results(parent, id)"}, "constraint fk on records"},
		{"check constraint", []string{"ALTER TABLE records ADD CONSTRAINT c CHECK (name <> '')"}, "constraint c on records"},
		{"foreign key to another schema", []string{
			"CREATE SCHEMA archive",
			"CREATE TABLE archive.results (LIKE results INCLUDING ALL)",
			"ALTER TABLE records DROP CONSTRAINT fk_records_result",
			"ALTER TABLE records ADD CONSTRAINT fk_records_result FOREIGN KEY (parent, result_id) REFERENCES archive.results(parent, id) ON UPDATE CASCADE ON DELETE CASCADE",
		}, "REFERENCES archive.results(parent,id)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn, db := tempDB(t)
			gormSchema(t, dsn)
			exec(t, db, tc.stmts...)
			wantErr(t, ValidateStructure(ctx, db), tc.want)
		})
	}

	t.Run("compatible additions", func(t *testing.T) {
		dsn, db := tempDB(t)
		gormSchema(t, dsn)
		exec(t, db,
			"CREATE TABLE extra (id int PRIMARY KEY)",
			"ALTER TABLE records ADD COLUMN optional text",
			"ALTER TABLE records ADD COLUMN defaulted int NOT NULL DEFAULT 0",
			"CREATE INDEX extra_idx ON records(type)",
			"CREATE INDEX extra_dup ON results(parent, name)",
			"CREATE UNIQUE INDEX unique_dup ON records(parent, result_name, name)",
		)
		if err := ValidateStructure(ctx, db); err != nil {
			t.Fatal(err)
		}
	})
}

func TestMigrateUpAdoptsExisting(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)
	gormSchema(t, dsn)
	exec(t, db,
		"INSERT INTO results (parent, id, name) VALUES ('ns', '1', 'r')",
		"INSERT INTO records (parent, result_id, result_name, id, name, data) VALUES ('ns', '1', 'r', '2', 'rec', '{}')",
	)
	_, err := Check(ctx, db, RequiredSchemaVersion)
	wantErr(t, err, "to adopt and migrate it")

	latest, err := Latest()
	if err != nil {
		t.Fatal(err)
	}
	s, err := MigrateUp(ctx, dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Status{Initialized: true, Version: int(latest)}); s != want {
		t.Fatalf("status = %+v, want %+v", s, want)
	}
	if _, err := Check(ctx, db, RequiredSchemaVersion); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM records").Scan(&n); err != nil || n != 1 {
		t.Fatalf("records = %d, %v; want existing data kept", n, err)
	}

	// An API server of the earlier release starting afterwards runs GORM
	// AutoMigrate; it must leave the adopted schema valid.
	gormSchema(t, dsn)
	if err := ValidateStructure(ctx, db); err != nil {
		t.Fatalf("schema after earlier-release AutoMigrate: %v", err)
	}
}

func TestMigrateUpRejectsDriftedExisting(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)
	gormSchema(t, dsn)
	exec(t, db, "DROP INDEX records_by_name")
	_, err := MigrateUp(ctx, dsn, opts)
	wantErr(t, err, "cannot adopt the existing Results tables")
	wantErr(t, err, "records(parent,result_name,name): missing unique index")
	s, err := ReadStatus(ctx, db)
	if err != nil || s.Initialized {
		t.Fatalf("status = %+v, %v; want uninitialized", s, err)
	}
}

// TestMigrateUpSchemaNewerThanRelease covers rolling back to this release after
// a later one migrated the schema: migrate-up of this release must accept the
// newer schema instead of failing on a migration version it does not have.
func TestMigrateUpSchemaNewerThanRelease(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)
	if _, err := MigrateUp(ctx, dsn, opts); err != nil {
		t.Fatal(err)
	}
	latest, err := Latest()
	if err != nil {
		t.Fatal(err)
	}
	newer := latest + 2
	exec(t, db, fmt.Sprintf("UPDATE %s SET version = %d, dirty = false", migrationsTable, newer))

	var logged []string
	o := opts
	o.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	s, err := MigrateUp(ctx, dsn, o)
	if err != nil {
		t.Fatalf("migrate-up on a schema newer than this release: %v", err)
	}
	if want := (Status{Initialized: true, Version: int(newer)}); s != want {
		t.Fatalf("status = %+v, want %+v", s, want)
	}
	if !strings.Contains(strings.Join(logged, "\n"), "newer than version") {
		t.Errorf("logged = %q, want a message that the schema is newer", logged)
	}

	// An explicit target is still checked against the recorded version.
	_, err = MigrateTo(ctx, dsn, opts, latest)
	wantErr(t, err, "downgrades are not supported")
}

func TestCheckDirty(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)
	if _, err := MigrateUp(ctx, dsn, opts); err != nil {
		t.Fatal(err)
	}
	latest, _ := Latest()

	// A migration to latest+1 that is running or failed.
	exec(t, db, fmt.Sprintf("UPDATE %s SET version = %d, dirty = true", migrationsTable, latest+1))
	if _, err := Check(ctx, db, latest); err != nil {
		t.Fatalf("dirty newer version must serve code requiring the previous one: %v", err)
	}
	_, err := Check(ctx, db, latest+1)
	wantErr(t, err, "is dirty")
	_, err = MigrateUp(ctx, dsn, opts)
	wantErr(t, err, "is dirty")

	_, err = MigrateTo(ctx, dsn, opts, latest)
	wantErr(t, err, "is dirty")
	_, err = Repair(ctx, dsn, opts)
	wantErr(t, err, "upgrading release")
	o := opts
	o.RepairInterrupted = true
	_, err = MigrateUp(ctx, dsn, o)
	wantErr(t, err, "upgrading release")
	s, err := ReadStatus(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Status{Initialized: true, Version: int(latest + 1), Dirty: true}); s != want {
		t.Fatalf("status = %+v, want %+v", s, want)
	}
}

func TestReadStatusMultipleRows(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)
	if _, err := MigrateUp(ctx, dsn, opts); err != nil {
		t.Fatal(err)
	}
	exec(t, db, fmt.Sprintf("INSERT INTO %s VALUES (99, false)", migrationsTable))
	_, err := Check(ctx, db, RequiredSchemaVersion)
	wantErr(t, err, "more than one version row")
	r, err := Observe(ctx, db)
	if err != nil || r.State != "invalid-history" || r.Next != "" {
		t.Fatalf("unexpected advice: %+v, %v", r, err)
	}
	checkRunbook(t, r)
}

// upMigrations returns every embedded up migration in version order.
func upMigrations(t *testing.T) []struct {
	Version uint
	Name    string
	Body    string
} {
	t.Helper()
	var out []struct {
		Version uint
		Name    string
		Body    string
	}
	entries, err := files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		v, err := strconv.ParseUint(strings.SplitN(name, "_", 2)[0], 10, 32)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, err := files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, struct {
			Version uint
			Name    string
			Body    string
		}{uint(v), name, string(body)})
	}
	slices.SortFunc(out, func(a, b struct {
		Version uint
		Name    string
		Body    string
	}) int {
		return int(a.Version) - int(b.Version)
	})
	return out
}

// catalog is a stable description of everything a migration can create, used
// to show that applying a file twice changes nothing.
func catalog(t *testing.T, db *sql.DB) string {
	t.Helper()
	const q = `
SELECT string_agg(entry, E'\n' ORDER BY entry) FROM (
    SELECT format('column %s.%s %s null=%s default=%s', table_name, column_name,
                  data_type, is_nullable, coalesce(column_default, '-')) AS entry
      FROM information_schema.columns WHERE table_schema = current_schema()
    UNION ALL
    SELECT format('index %s %s', indexrelid::regclass, pg_get_indexdef(indexrelid))
      FROM pg_index JOIN pg_class c ON c.oid = indrelid
      JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema()
    UNION ALL
    SELECT format('constraint %s on %s %s', conname, conrelid::regclass, pg_get_constraintdef(oid))
      FROM pg_constraint WHERE connamespace = (SELECT oid FROM pg_namespace WHERE nspname=current_schema())
) entries`
	var s sql.NullString
	if err := db.QueryRow(q).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s.String
}

// TestMigrationsAreIdempotent applies every up migration through the runner
// and then executes the same file again directly. Re-running a file is the
// recovery path for every interruption, so a second run must succeed and
// change nothing.
func TestMigrationsAreIdempotent(t *testing.T) {
	ctx := context.Background()
	for _, m := range upMigrations(t) {
		t.Run(m.Name, func(t *testing.T) {
			dsn, db := tempDB(t)
			if _, err := MigrateTo(ctx, dsn, opts, m.Version); err != nil {
				t.Fatal(err)
			}
			before := catalog(t, db)
			if _, err := db.Exec(m.Body); err != nil {
				t.Fatalf("second run of %s: %v", m.Name, err)
			}
			if after := catalog(t, db); after != before {
				t.Errorf("re-running %s changed the catalog:\nbefore:\n%s\nafter:\n%s", m.Name, before, after)
			}
		})
	}
}

// TestDownMigrationsReverseUp checks every down migration on an empty
// database, the only place they can run (the baseline's refuses to drop
// data). Releases never downgrade the schema and migrate-to refuses to, so
// this test drives golang-migrate directly. Down files are kept so that a
// future policy can use them, and published files cannot be fixed later, so
// each one must be proven here: stepping down from version V restores exactly
// the catalog of version V-1, a second run changes nothing, and migrating up
// again reaches the same final catalog.
func TestDownMigrationsReverseUp(t *testing.T) {
	dsn, db := tempDB(t)
	drvDB, err := Open(dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	// drv.Close also closes drvDB.
	drv, err := migratepgx.WithInstance(drvDB, &migratepgx.Config{MigrationsTable: migrationsTable})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { drv.Close() })
	src, err := iofs.New(files, ".")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "pgx5", drv)
	if err != nil {
		t.Fatal(err)
	}

	ups := upMigrations(t)
	catalogs := []string{catalog(t, db)}
	for _, up := range ups {
		if err := m.Steps(1); err != nil {
			t.Fatalf("up to %s: %v", up.Name, err)
		}
		catalogs = append(catalogs, catalog(t, db))
	}

	for i := len(ups) - 1; i >= 0; i-- {
		down := strings.TrimSuffix(ups[i].Name, ".up.sql") + ".down.sql"
		if err := m.Steps(-1); err != nil {
			t.Fatalf("%s: %v", down, err)
		}
		if got := catalog(t, db); got != catalogs[i] {
			t.Errorf("%s did not restore the previous catalog:\nwant:\n%s\ngot:\n%s", down, catalogs[i], got)
		}
		body, err := files.ReadFile(down)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(body)); err != nil {
			t.Fatalf("second run of %s: %v", down, err)
		}
		if got := catalog(t, db); got != catalogs[i] {
			t.Errorf("re-running %s changed the catalog:\nwant:\n%s\ngot:\n%s", down, catalogs[i], got)
		}
	}

	if err := m.Up(); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	if got, want := catalog(t, db), catalogs[len(catalogs)-1]; got != want {
		t.Errorf("up after down reached a different catalog:\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// TestBaselineDownKeepsResults checks that reverting the baseline never drops
// data, including a Result whose writer commits while the down file runs: the
// file must wait for it and then refuse, not check, find nothing and drop it.
func TestBaselineDownKeepsResults(t *testing.T) {
	ctx := context.Background()
	down, err := files.ReadFile("001_baseline.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	countResults := func(t *testing.T, db *sql.DB) int {
		t.Helper()
		var n int
		if err := db.QueryRow("SELECT count(*) FROM results").Scan(&n); err != nil {
			t.Fatalf("results after the down file: %v", err)
		}
		return n
	}

	t.Run("non-empty", func(t *testing.T) {
		dsn, db := tempDB(t)
		if _, err := MigrateTo(ctx, dsn, opts, 1); err != nil {
			t.Fatal(err)
		}
		exec(t, db, "INSERT INTO results (parent, id, name) VALUES ('ns', '1', 'r')")
		_, err := db.Exec(string(down))
		wantErr(t, err, "refusing to drop non-empty Results tables")
		if n := countResults(t, db); n != 1 {
			t.Fatalf("results = %d, want 1", n)
		}
	})

	t.Run("concurrent writer", func(t *testing.T) {
		dsn, db := tempDB(t)
		if _, err := MigrateTo(ctx, dsn, opts, 1); err != nil {
			t.Fatal(err)
		}
		writer, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback() //nolint:errcheck // committed below
		if _, err := writer.Exec("INSERT INTO results (parent, id, name) VALUES ('ns', '1', 'r')"); err != nil {
			t.Fatal(err)
		}
		var writerPID int
		if err := writer.QueryRow("SELECT pg_backend_pid()").Scan(&writerPID); err != nil {
			t.Fatal(err)
		}

		runner, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer runner.Close()
		var runnerPID int
		if err := runner.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&runnerPID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := runner.ExecContext(ctx, string(down))
			done <- err
		}()

		// Commit only once the down file waits for the writer, so the Result
		// commits after any check the file could have made before locking.
		blocked := func() bool {
			var n int
			if err := db.QueryRow("SELECT count(*) FROM pg_locks WHERE pid = $1 AND NOT granted", runnerPID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n > 0
		}
		for deadline := time.Now().Add(10 * time.Second); !blocked(); {
			select {
			case err := <-done:
				t.Fatalf("down file finished without waiting for the writer: %v", err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("down file is not waiting for the writer")
			}
			time.Sleep(50 * time.Millisecond)
		}
		var holding bool
		if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND granted AND relation = 'results'::regclass)", writerPID).Scan(&holding); err != nil || !holding {
			t.Fatalf("writer holds its lock on results = %t, %v; want true", holding, err)
		}
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}

		wantErr(t, <-done, "refusing to drop non-empty Results tables")
		if n := countResults(t, db); n != 1 {
			t.Fatalf("results = %d, want the committed Result kept", n)
		}
	})
}

// TestForeignMigrationHistoryIgnored covers another application in the same
// schema that also uses golang-migrate with its default history table: its
// version must neither satisfy the startup check nor stop migrate-up, and its
// history must stay untouched.
func TestForeignMigrationHistoryIgnored(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)
	exec(t, db,
		"CREATE TABLE schema_migrations (version bigint NOT NULL PRIMARY KEY, dirty boolean NOT NULL)",
		"INSERT INTO schema_migrations VALUES (20240101, false)",
	)
	_, err := Check(ctx, db, RequiredSchemaVersion)
	wantErr(t, err, "no schema migration history")

	latest, err := Latest()
	if err != nil {
		t.Fatal(err)
	}
	s, err := MigrateUp(ctx, dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Status{Initialized: true, Version: int(latest)}); s != want {
		t.Fatalf("status = %+v, want %+v", s, want)
	}
	if err := ValidateStructure(ctx, db); err != nil {
		t.Fatal(err)
	}
	var version int64
	var dirty bool
	if err := db.QueryRow("SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty); err != nil || version != 20240101 || dirty {
		t.Fatalf("foreign history = (%d, %t), %v; want (20240101, false)", version, dirty, err)
	}
}

// TestConcurrentlyMigrationsStandAlone executes every up migration inside an
// explicit transaction on a database at the previous version. A file either
// runs there (ordinary DDL, which the runner also executes in the implicit
// transaction a multi-statement query forms) or is rejected with 25001
// because it builds an index CONCURRENTLY, in which case it must be that one
// statement and nothing else. Any other outcome means the file would behave
// differently from what its lock policy assumes.
func TestConcurrentlyMigrationsStandAlone(t *testing.T) {
	ctx := context.Background()
	for _, m := range upMigrations(t) {
		t.Run(m.Name, func(t *testing.T) {
			dsn, db := tempDB(t)
			if m.Version > 1 {
				if _, err := MigrateTo(ctx, dsn, opts, m.Version-1); err != nil {
					t.Fatal(err)
				}
			}
			_, err := db.Exec("BEGIN;\n" + m.Body + "\nROLLBACK;")
			if err == nil {
				if hasConcurrently(m.Body) {
					t.Fatalf("%s builds an index CONCURRENTLY but ran inside a transaction", m.Name)
				}
				return
			}
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != pgerrcode.ActiveSQLTransaction {
				t.Fatalf("%s in a transaction: %v, want success or SQLSTATE 25001", m.Name, err)
			}
			if got := len(statements(m.Body)); got != 1 {
				t.Errorf("%s was rejected with 25001 but has %d statements; a CONCURRENTLY migration must stand alone", m.Name, got)
			}
		})
	}
}

// TestLockGuardIsEffective proves the mechanism the migration files rely on:
// a SET LOCAL in a multi-statement file applies to the statements after it,
// even though nothing issued a BEGIN, and it bounds a lock wait that the
// connection leaves unbounded. Both files are executed the way the runner
// executes a migration — one Exec with no parameters, which pgx sends as a
// simple query, which PostgreSQL runs as one implicit transaction.
//
// Whether an individual migration carries the guard is checked by
// lintLockPolicy; a file that creates only new objects, such as the baseline,
// has no existing table whose lock could be contended.
func TestLockGuardIsEffective(t *testing.T) {
	ctx := context.Background()
	dsn, _ := tempDB(t)
	if _, err := MigrateUp(ctx, dsn, opts); err != nil {
		t.Fatal(err)
	}

	// The runner's own connection must not supply the bound, or the test
	// would pass without the guard being there. One pinned connection, as
	// golang-migrate uses for a whole run.
	unbounded := opts
	unbounded.LockTimeout = 0
	runnerDB, err := Open(dsn, unbounded)
	if err != nil {
		t.Fatal(err)
	}
	defer runnerDB.Close()
	runner, err := runnerDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()

	// A concurrent writer, as an API server of the previous release is.
	blocker, err := Open(dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	held, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	tx, err := held.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck // the test only needs the lock held
	if _, err := tx.ExecContext(ctx, "LOCK TABLE results IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}

	var writerPID int
	if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&writerPID); err != nil {
		t.Fatal(err)
	}
	const ddl = "ALTER TABLE results ADD COLUMN IF NOT EXISTS lock_guard_probe jsonb;"
	start := time.Now()
	_, err = runner.ExecContext(ctx, "SET LOCAL lock_timeout = '1s';\n"+ddl)
	elapsed := time.Since(start)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgerrcode.LockNotAvailable {
		t.Fatalf("guarded DDL behind a writer: %v, want SQLSTATE 55P03", err)
	}
	if elapsed > 30*time.Second {
		t.Errorf("guarded DDL gave up after %s, want about the 1s it set", elapsed)
	}

	assertWriter(t, runnerDB, writerPID, "results")

	// The guard does not outlive the file: the next migration on this
	// connection must not inherit it.
	var lockTimeout string
	if err := runner.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&lockTimeout); err != nil {
		t.Fatal(err)
	}
	if lockTimeout != "0" {
		t.Errorf("lock_timeout = %q after the file, want the connection default", lockTimeout)
	}

	// Without the guard the same statement waits instead, which is what a
	// CREATE INDEX CONCURRENTLY build needs and ordinary DDL must not do.
	// Letting it wait a little and cancelling is enough; what must not happen
	// is that it gives up on its own.
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	start = time.Now()
	_, err = runner.ExecContext(waitCtx, ddl)
	switch waited := time.Since(start); {
	case err == nil:
		t.Fatal("unguarded DDL behind a writer succeeded; the writer did not hold the lock")
	case errors.As(err, &pgErr) && pgErr.Code == pgerrcode.LockNotAvailable:
		t.Fatal("unguarded DDL hit a lock_timeout; only the file may set one")
	case waited < 2*time.Second:
		t.Fatalf("unguarded DDL gave up after %s (%v), want it to keep waiting", waited, err)
	}
	assertWriter(t, blocker, writerPID, "results")
}

// A dirty baseline can mean that its transaction rolled back or that it
// committed before the runner could mark it clean. Neither outcome permits
// a retry to silently reapply or adopt the baseline.
func TestDirtyBaseline(t *testing.T) {
	ctx := context.Background()
	for _, outcome := range []string{"rolled back", "committed"} {
		t.Run(outcome, func(t *testing.T) {
			dsn, db := tempDB(t)
			if _, err := MigrateTo(ctx, dsn, opts, 1); err != nil {
				t.Fatal(err)
			}
			if outcome == "rolled back" {
				exec(t, db, "DROP TABLE records", "DROP TABLE results")
			} else {
				exec(t, db, "INSERT INTO results (parent, id, name) VALUES ('ns', '1', 'r')")
			}
			exec(t, db, "UPDATE "+migrationsTable+" SET dirty = true")

			_, err := Check(ctx, db, 1)
			wantErr(t, err, "is dirty")
			_, err = MigrateUp(ctx, dsn, opts)
			wantErr(t, err, "is dirty")
			_, err = MigrateTo(ctx, dsn, opts, 1)
			wantErr(t, err, "is dirty")

			s, err := ReadStatus(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			if want := (Status{Initialized: true, Version: 1, Dirty: true}); s != want {
				t.Fatalf("status = %+v, want %+v", s, want)
			}
			exists, err := hasResultsTables(ctx, db)
			if err != nil || exists != (outcome == "committed") {
				t.Fatalf("Results tables after retry: exist=%t, err=%v", exists, err)
			}
			if s, err := Repair(ctx, dsn, opts); err != nil || s.Initialized {
				t.Fatalf("repair: %+v %v", s, err)
			}
			if _, err := MigrateUp(ctx, dsn, opts); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := db.QueryRow("SELECT count(*) FROM results").Scan(&n); err != nil || (n == 1) != (outcome == "committed") {
				t.Fatalf("baseline rows %d: %v", n, err)
			}
		})
	}
}

func TestLockTimeout(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)

	// Hold the migration lock as a concurrent results-admin would.
	holderDB, err := Open(dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	holder, err := migratepgx.WithInstance(holderDB, &migratepgx.Config{MigrationsTable: migrationsTable})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := holder.Lock(); err != nil {
		t.Fatal(err)
	}

	r, err := Observe(ctx, db)
	if err != nil || r.Runner == nil {
		t.Fatalf("missing lock holder: %+v %v", r, err)
	}
	short := opts
	short.LockTimeout = 500 * time.Millisecond
	start := time.Now()
	_, err = MigrateUp(ctx, dsn, short)
	wantErr(t, err, "timed out waiting for the migration lock")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("lock wait took %s, want bounded by lock_timeout", d)
	}

	wantErr(t, err, strconv.Itoa(r.Runner.PID))
	assertHolder(t, db, r.Runner.PID)
	if err := holder.Unlock(); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateUp(ctx, dsn, opts); err != nil {
		t.Fatalf("migrate-up after the lock is released: %v", err)
	}
}

// recordMetadataColumns is the contract of 002_record_k8s_metadata: the
// Kubernetes metadata projection columns on records, each with the type
// format_type reports for it. Every one of them is nullable and carries no
// default, because nothing populates them in this release.
var recordMetadataColumns = map[string]string{
	"api_group":            "text",
	"api_version":          "text",
	"kind":                 "text",
	"namespace":            "text",
	"object_name":          "text",
	"object_uid":           "text",
	"cluster_created_time": "timestamp with time zone",
	"cluster_updated_time": "timestamp with time zone",
	"cluster_deleted_time": "timestamp with time zone",
	"owner_uids":           "text[]",
}

// recordMetadataColumnDiffs reports every way the records table departs from
// recordMetadataColumns: a missing column, a different type, NOT NULL, or a
// default expression. It returns the problems rather than failing, so that a
// caller can assert either that there are none or that a particular column is
// named. Only a failure to read the catalog is fatal.
func recordMetadataColumnDiffs(t *testing.T, db *sql.DB) []string {
	t.Helper()
	const q = `
SELECT a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull,
       coalesce(pg_get_expr(d.adbin, d.adrelid), '')
  FROM pg_attribute a
  JOIN pg_class c ON c.oid = a.attrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
 WHERE n.nspname = current_schema() AND c.relname = 'records'
   AND a.attnum > 0 AND NOT a.attisdropped`
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("read records columns: %v", err)
	}
	defer rows.Close()
	type column struct {
		typ     string
		notNull bool
		def     string
	}
	got := map[string]column{}
	for rows.Next() {
		var name string
		var c column
		if err := rows.Scan(&name, &c.typ, &c.notNull, &c.def); err != nil {
			t.Fatalf("read records columns: %v", err)
		}
		got[name] = c
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read records columns: %v", err)
	}

	names := make([]string, 0, len(recordMetadataColumns))
	for name := range recordMetadataColumns {
		names = append(names, name)
	}
	slices.Sort(names)

	var diffs []string
	for _, name := range names {
		want := recordMetadataColumns[name]
		c, ok := got[name]
		if !ok {
			diffs = append(diffs, fmt.Sprintf("records.%s: missing, want %s", name, want))
			continue
		}
		if c.typ != want {
			diffs = append(diffs, fmt.Sprintf("records.%s: type %s, want %s", name, c.typ, want))
		}
		if c.notNull {
			diffs = append(diffs, fmt.Sprintf("records.%s: NOT NULL, want nullable", name))
		}
		if c.def != "" {
			diffs = append(diffs, fmt.Sprintf("records.%s: default %s, want none", name, c.def))
		}
	}
	return diffs
}

// TestRecordMetadataColumns pins the column contract of the projection
// migration, that it leaves existing rows alone, and that the structural
// check still accepts the schema: ValidateStructure tolerates extra nullable
// columns, which is what makes an additive migration on a baseline table
// acceptable at all.
func TestRecordMetadataColumns(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)
	if _, err := MigrateTo(ctx, dsn, opts, 1); err != nil {
		t.Fatal(err)
	}
	exec(t, db,
		"INSERT INTO results (parent, id, name) VALUES ('ns', '1', 'r')",
		"INSERT INTO records (parent, result_id, result_name, id, name, data) VALUES ('ns', '1', 'r', '2', 'rec', '{}')",
	)
	if _, err := MigrateUp(ctx, dsn, opts); err != nil {
		t.Fatal(err)
	}
	if diffs := recordMetadataColumnDiffs(t, db); len(diffs) > 0 {
		t.Errorf("column contract:\n  %s", strings.Join(diffs, "\n  "))
	}
	// `results-admin check --structural` must still accept the schema.
	if err := ValidateStructure(ctx, db); err != nil {
		t.Error(err)
	}
	// No backfill: the pre-existing row reads NULL for every new column.
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM records WHERE api_group IS NULL AND api_version IS NULL
		AND kind IS NULL AND namespace IS NULL AND object_name IS NULL AND object_uid IS NULL
		AND cluster_created_time IS NULL AND cluster_updated_time IS NULL
		AND cluster_deleted_time IS NULL AND owner_uids IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("unprojected rows = %d, %v; want the existing row left NULL", n, err)
	}
}

// TestRecordMetadataColumnsIncompatibleExisting documents what an operator who
// added a column of the same name out of band gets: a migration that succeeds
// without touching it.
func TestRecordMetadataColumnsIncompatibleExisting(t *testing.T) {
	ctx := context.Background()
	dsn, db := tempDB(t)
	if _, err := MigrateTo(ctx, dsn, opts, 1); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "ALTER TABLE records ADD COLUMN kind integer")
	// ADD COLUMN IF NOT EXISTS matches on name only, so the migration skips
	// this column and still succeeds. Out-of-band schema edits are
	// unsupported; SRVKP-13138 owns the check that matters.
	if _, err := MigrateUp(ctx, dsn, opts); err != nil {
		t.Fatalf("migrate-up over a conflicting column: %v", err)
	}
	diffs := recordMetadataColumnDiffs(t, db)
	if !strings.Contains(strings.Join(diffs, "\n"), "kind") {
		t.Errorf("diffs = %v, want a mismatch on kind", diffs)
	}
}

// TestRecordMetadataColumnsOlderWriter checks the rule that makes the
// migration additive: an API server of the previous release keeps writing
// results and records against the migrated schema, the rows it writes leave
// the projection columns NULL, and that release's retention policy agent
// still deletes records by deleting their result through the foreign key.
//
// The stand-in for such a binary is today's resultsdb.Record, which carries
// no projection fields. Once SRVKP-13138 adds them to db.Record, this test
// stops representing a pre-migration binary and must either pin an explicit
// old-shape struct or be deleted.
func TestRecordMetadataColumnsOlderWriter(t *testing.T) {
	ctx := context.Background()
	// Both paths reach version 2 and must behave identically: a database
	// created by this release's migrations, and one created by GORM in a
	// release before versioned migrations and adopted as the baseline.
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dsn string)
	}{
		{"fresh", func(*testing.T, string) {}},
		{"adopted", func(t *testing.T, dsn string) { gormSchema(t, dsn) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn, db := tempDB(t)
			tc.setup(t, dsn)
			if _, err := MigrateUp(ctx, dsn, opts); err != nil {
				t.Fatal(err)
			}
			if diffs := recordMetadataColumnDiffs(t, db); len(diffs) > 0 {
				t.Fatalf("column contract:\n  %s", strings.Join(diffs, "\n  "))
			}

			gdb, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if sqlDB, err := gdb.DB(); err == nil {
					sqlDB.Close()
				}
			})
			if err := gdb.Create(&resultsdb.Result{Parent: "ns", ID: "1", Name: "r"}).Error; err != nil {
				t.Fatalf("older writer creating a Result: %v", err)
			}
			if err := gdb.Create(&resultsdb.Record{
				Parent: "ns", ResultID: "1", ResultName: "r", ID: "2", Name: "rec", Data: []byte("{}"),
			}).Error; err != nil {
				t.Fatalf("older writer creating a Record: %v", err)
			}

			// The Record above carries a zero-valued Result association, as
			// the API server's own writes do. GORM must skip it rather than
			// save it: a saved one inserts a second result whose primary key
			// is a pair of empty strings, which the NOT NULL columns accept,
			// and which every other assertion here would miss. The record
			// count below ignores it, and the cascade check deletes it.
			var n int
			if err := db.QueryRow("SELECT count(*) FROM results").Scan(&n); err != nil || n != 1 {
				t.Fatalf("results rows = %d, %v; want only the one the writer created", n, err)
			}

			if err := db.QueryRow(`SELECT count(*) FROM records WHERE api_group IS NULL AND api_version IS NULL
				AND kind IS NULL AND namespace IS NULL AND object_name IS NULL AND object_uid IS NULL
				AND cluster_created_time IS NULL AND cluster_updated_time IS NULL
				AND cluster_deleted_time IS NULL AND owner_uids IS NULL`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("unprojected rows = %d, %v; want the written row left NULL", n, err)
			}

			// The previous release's retention policy agent deletes results
			// and relies on the cascade to remove their records.
			exec(t, db, "DELETE FROM results")
			if err := db.QueryRow("SELECT count(*) FROM records").Scan(&n); err != nil || n != 0 {
				t.Fatalf("records after deleting results = %d, %v; want the cascade to remove it", n, err)
			}
		})
	}
}
