//go:build e2e && migration_restart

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
	"testing"
	"time"

	"github.com/tektoncd/results/pkg/test/postgres"
)

func TestRestartDuringConcurrentIndex(t *testing.T) {
	pg := postgres.Start(t)
	connectDB := func() (*sql.DB, time.Time) {
		t.Helper()
		o := opts
		o.WaitTimeout = 30 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		db, err := Connect(ctx, pg.DSN("postgres"), o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		var started time.Time
		if err := db.QueryRowContext(ctx, "SELECT pg_postmaster_start_time()").Scan(&started); err != nil {
			t.Fatal(err)
		}
		return db, started
	}
	db, before := connectDB()
	// Only the disposable database administrator creates roles. Run the
	// migration and recovery as the database's unprivileged schema owner.
	for _, role := range []string{"results_owner", "results_reader"} {
		if _, err := db.Exec("CREATE ROLE " + role + " LOGIN PASSWORD '" + pg.Password + "'"); err != nil {
			t.Fatalf("create temporary role %s: %v", role, err)
		}
	}
	exec(t, db, "GRANT USAGE, CREATE ON SCHEMA public TO results_owner")
	dsn := pg.DSN("results_owner")
	m := probeSet(t, probeSQL)
	if _, err := m.run(t.Context(), dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "GRANT SELECT ON "+migrationsTable+" TO results_reader")
	reader, err := Open(pg.DSN("results_reader"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	_, writer := holdWriter(t, db)
	pid, done := startBuild(t, m, db, dsn, writer)
	r, err := Observe(t.Context(), reader)
	if err != nil || r.State != "migrating" || r.Runner == nil || r.Runner.PID != pid {
		t.Fatalf("restricted reader lost liveness: %+v, %v", r, err)
	}
	if len(r.Builds) != 1 || r.Builds[0].Table != "records" {
		t.Fatalf("cannot detect concurrent build under a different role: %+v", r.Builds)
	}
	if err := CancelMigration(t.Context(), reader); err == nil {
		t.Fatal("reader cancelled the migration")
	}
	assertHolder(t, db, pid)
	var valid bool
	if err := db.QueryRow("SELECT indisvalid FROM pg_index WHERE indexrelid='tekton_results_records_probe'::regclass").Scan(&valid); err != nil || valid {
		t.Fatalf("expected an unfinished index: %v", err)
	}
	assertWriter(t, db, writer, "records")
	pg.Restart(t)
	waitFailure(t, done)
	db, after := connectDB()
	if after.Equal(before) {
		t.Fatal("PostgreSQL did not restart")
	}
	dsn = pg.DSN("results_owner")
	probeState(t, m, db, "interrupted", "invalid")
	if _, err := m.run(t.Context(), dsn, opts, 0, true); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "clean", "missing")
	if _, err := m.run(t.Context(), dsn, opts, 0, false); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "clean", "present")
}
