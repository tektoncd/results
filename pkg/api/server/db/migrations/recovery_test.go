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
	"fmt"
	"os"
	osexec "os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgerrcode"
)

const probeSQL = "CREATE INDEX CONCURRENTLY IF NOT EXISTS tekton_results_records_probe ON records USING btree (created_time);"

// Production only embeds the baseline. Exercise additional versions through
// the real engine without reserving a migration number or shipping test SQL.
func probeSet(t *testing.T, sqlText string) migrationSet {
	t.Helper()
	baseline, err := files.ReadFile("001_baseline.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	m := loadSet(fstest.MapFS{
		"001_baseline.up.sql": {Data: baseline},
		"002_probe.up.sql":    {Data: []byte(sqlText)},
	})
	if m.err != nil {
		t.Fatal(m.err)
	}
	return m
}

func waitFor(t *testing.T, what string, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ready(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func holdWriter(t *testing.T, db *sql.DB) (*sql.Tx, int) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	var pid int
	if err := tx.QueryRow("SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("LOCK TABLE records IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}

func assertWriter(t *testing.T, db *sql.DB, pid int, table string) {
	t.Helper()
	var held bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid=$1 AND relation=$2::regclass AND mode='RowExclusiveLock' AND granted)`, pid, table).Scan(&held); err != nil || !held {
		t.Fatalf("writer PID %d lost its lock on %s: %v", pid, table, err)
	}
}

func assertHolder(t *testing.T, db *sql.DB, pid int) {
	t.Helper()
	key, err := lockKey(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	got, err := holder(t.Context(), db, key)
	if err != nil || got == nil || got.PID != pid {
		t.Fatalf("expected holder PID %d, got %+v, %v", pid, got, err)
	}
}

func probeState(t *testing.T, m migrationSet, db *sql.DB, state, indexState string) Report {
	t.Helper()
	r, err := m.observe(t.Context(), db, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range r.Indexes {
		if i.Name == "tekton_results_records_probe" && r.State == state && i.State == indexState {
			return r
		}
	}
	t.Fatalf("want %s and %s, got %+v", state, indexState, r)
	return r
}

func startBuild(t *testing.T, m migrationSet, db *sql.DB, dsn string, writer int) (int, <-chan error) {
	t.Helper()
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	o := opts
	o.LockTimeout = 150 * time.Millisecond
	o.Release = "v1-test"
	go func() { _, err := m.run(ctx, dsn, o, 0, false); done <- err }()
	waitFor(t, "index to wait for writer", func() bool {
		select {
		case err := <-done:
			t.Fatalf("build exited early: %v", err)
		default:
		}
		r, err := m.observe(ctx, db, 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(r.Builds) == 1 && r.Builds[0].Phase == "waiting for writers before build"
	})
	r := probeState(t, m, db, "migrating", "building")
	if r.Runner == nil || r.Runner.PID != r.Builds[0].PID || r.Runner.Application != "results-admin/v1-test" || r.Runner.ElapsedSeconds == nil || r.Runner.WaitEvent == "" {
		t.Fatalf("runner %+v, progress %+v", r.Runner, r.Builds)
	}
	assertWriter(t, db, writer, "records")
	return r.Runner.PID, done
}

func waitFailure(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("interrupted runner succeeded")
		}
	case <-time.After(6 * time.Second):
		t.Fatal("runner did not exit promptly")
	}
}

func TestInterruptedIndex(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, probeSQL)
	if _, err := m.run(ctx, dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "clean", "missing")
	tx, writer := holdWriter(t, db)
	pid, done := startBuild(t, m, db, dsn, writer)
	// The advisory lock budget must not cut short a concurrent build.
	select {
	case err := <-done:
		t.Fatalf("build stopped while waiting for writer: %v", err)
	case <-time.After(350 * time.Millisecond):
	}
	_, err := m.run(ctx, dsn, opts, 0, true)
	wantErr(t, err, strconv.Itoa(pid))
	assertHolder(t, db, pid)
	assertWriter(t, db, writer, "records")
	_, err = Check(ctx, db, 2)
	wantErr(t, err, "wait for migration")
	assertHolder(t, db, pid)
	if err := CancelMigration(ctx, db); err != nil {
		t.Fatal(err)
	}
	waitFailure(t, done)
	assertWriter(t, db, writer, "records")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	r := probeState(t, m, db, "interrupted", "invalid")
	if r.Next != "results-admin repair" {
		t.Fatal(r.Message)
	}
	// Even a newly created release Job must leave the cancellation in place.
	_, err = m.run(ctx, dsn, opts, 0, false)
	wantErr(t, err, "is dirty")
	probeState(t, m, db, "interrupted", "invalid")
	p, err := m.inspectRepair(ctx, db, 0)
	if err != nil || !strings.Contains(p.String(), "tekton_results_records_probe") {
		t.Fatalf("preview %v: %v", p, err)
	}
	probeState(t, m, db, "interrupted", "invalid")
	wrong := probeSet(t, strings.Replace(probeSQL, "created_time", "name", 1))
	_, err = wrong.run(ctx, dsn, opts, 0, true)
	wantErr(t, err, "does not match")
	probeState(t, m, db, "interrupted", "invalid")
	if _, err := m.run(ctx, dsn, opts, 0, true); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "clean", "missing")
	if _, err := m.run(ctx, dsn, opts, 0, false); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "clean", "present")
	// A committed build whose completion was lost must survive replay.
	var before, after int64
	if err := db.QueryRow("SELECT 'tekton_results_records_probe'::regclass::oid").Scan(&before); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "UPDATE "+migrationsTable+" SET dirty=true")
	o := opts
	o.RepairInterrupted = true
	if _, err := m.run(ctx, dsn, o, 0, false); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT 'tekton_results_records_probe'::regclass::oid").Scan(&after); err != nil || after != before {
		t.Fatalf("index changed: %d -> %d, %v", before, after, err)
	}
}

func TestSkippedInvalidIndexStaysDirty(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, probeSQL)
	if _, err := m.run(ctx, dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	// Simulate an earlier interrupted build outside this history. The
	// definition matches but IF NOT EXISTS will skip the invalid index.
	tx, _ := holdWriter(t, db)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET lock_timeout='200ms'"); err != nil {
		t.Fatal(err)
	}
	_, err = conn.ExecContext(ctx, probeSQL)
	wantErr(t, err, "lock timeout")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	_, err = m.run(ctx, dsn, opts, 0, false)
	wantErr(t, err, "missing or invalid")
	if got := probeState(t, m, db, "interrupted", "invalid"); !got.Dirty || got.Version != 2 {
		t.Fatal(got)
	}
}

func TestOtherBuildBlocksRepair(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, probeSQL)
	if _, err := m.run(ctx, dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	tx, writer := holdWriter(t, db)
	done := make(chan error, 1)
	go func() { _, err := db.Exec("CREATE INDEX CONCURRENTLY unrelated ON records (name)"); done <- err }()
	waitFor(t, "other build", func() bool {
		r, err := m.observe(ctx, db, 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(r.Builds) == 1 && r.Builds[0].Index == "unrelated"
	})
	if got := probeState(t, m, db, "clean", "missing"); got.Next != "results-admin status" {
		t.Errorf("expected advice to wait: %+v", got)
	}
	exec(t, db, "UPDATE "+migrationsTable+" SET version=2, dirty=true")
	_, err := m.run(ctx, dsn, opts, 0, true)
	wantErr(t, err, "index build")
	assertWriter(t, db, writer, "records")
	var cancelled bool
	if err := db.QueryRow("SELECT pg_cancel_backend(pid) FROM pg_stat_progress_create_index WHERE datname=current_database() AND relid='records'::regclass").Scan(&cancelled); err != nil || !cancelled {
		t.Fatal(err)
	}
	waitFailure(t, done)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	o := opts
	o.RepairInterrupted = true
	if _, err := m.run(ctx, dsn, o, 0, false); err != nil {
		t.Fatal(err)
	}
	r := probeState(t, m, db, "clean", "present")
	for _, i := range r.Indexes {
		if i.Name == "unrelated" && i.State == "invalid" {
			if !r.IndexesReady || r.Next != "results-admin check" || !strings.Contains(r.Message, "outside managed index repair") {
				t.Fatal(r)
			}
			checkRunbook(t, r)
			return
		}
	}
	t.Fatal("unrelated invalid index was lost")
}

func TestInterruptedDDL(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, "SET LOCAL lock_timeout = '30s'; ALTER TABLE records ADD COLUMN IF NOT EXISTS probe int")
	if _, err := m.run(ctx, dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	tx, writer := holdWriter(t, db)
	done := make(chan error, 1)
	go func() { _, err := m.run(ctx, dsn, opts, 0, false); done <- err }()
	var pid int
	waitFor(t, "blocked DDL", func() bool {
		r, err := Observe(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if r.State == "migrating" && r.Runner.WaitEvent == "relation" {
			pid = r.Runner.PID
			return true
		}
		return false
	})
	assertWriter(t, db, writer, "records")
	var terminated bool
	if err := db.QueryRow("SELECT pg_terminate_backend($1)", pid).Scan(&terminated); err != nil || !terminated {
		t.Fatal(err)
	}
	waitFailure(t, done)
	assertWriter(t, db, writer, "records")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	_, err := Check(ctx, db, 2)
	wantErr(t, err, "results-admin repair")
	r, err := m.observe(ctx, db, 0)
	if err != nil || r.State != "interrupted" {
		t.Fatalf("%+v, %v", r, err)
	}
	o := opts
	o.RepairInterrupted = true
	if _, err := m.run(ctx, dsn, o, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := Check(ctx, db, 2); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerProcess(t *testing.T) {
	mode := os.Getenv("RESULTS_TEST_RUNNER")
	if mode == "" {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	sqlText := probeSQL
	if mode == "slow" {
		sqlText = "SET LOCAL lock_timeout='30s'; SELECT pg_sleep(2); ALTER TABLE records ADD COLUMN IF NOT EXISTS slow_probe int"
	}
	o := opts
	o.LockTimeout = 0
	_, err := probeSet(t, sqlText).run(ctx, os.Getenv("RESULTS_TEST_DSN"), o, 0, false)
	if err != nil {
		t.Fatal(err)
	}
}

func runnerProcess(t *testing.T, dsn, mode string) (*os.Process, <-chan error) {
	t.Helper()
	cmd := osexec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunnerProcess$")
	cmd.Env = append(os.Environ(), "RESULTS_TEST_RUNNER="+mode, "RESULTS_TEST_DSN="+dsn)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return cmd.Process, done
}

func TestCancellationFollowsRunnerAcrossStatements(t *testing.T) {
	ctx := t.Context()
	_, db := tempDB(t)
	key, err := lockKey(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var pid int
	if err := conn.QueryRowContext(ctx, "SELECT pg_backend_pid() FROM pg_advisory_lock($1::bigint)", key).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	runner, cancel := context.WithCancel(ctx)
	stop := watchCancellation(runner, db, key, pid)
	defer stop()
	cancel()

	// The driver's SQL uses a separate context. Even if the first signal
	// reaches a setup statement, a subsequent build must also be cancelled.
	for i := 1; i <= 2; i++ {
		_, err := conn.ExecContext(ctx, "SELECT pg_sleep(2)")
		if pgCode(err) != pgerrcode.QueryCanceled {
			t.Fatalf("statement %d escaped cancellation: %v", i, err)
		}
	}
}

func TestSIGTERM(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, probeSQL)
	if _, err := m.run(ctx, dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	_, writer := holdWriter(t, db)
	process, done := runnerProcess(t, dsn, "index")
	waitFor(t, "blocked build", func() bool {
		r, err := Observe(ctx, db)
		return err == nil && r.State == "migrating" && len(r.Builds) == 1 && r.Builds[0].Phase == "waiting for writers before build"
	})
	assertWriter(t, db, writer, "records")
	r := probeState(t, m, db, "migrating", "building")
	pid := r.Runner.PID
	other, otherDone := runnerProcess(t, dsn, "index")
	waitFor(t, "runner queued for advisory lock", func() bool {
		var waiting bool
		err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))").Scan(&waiting)
		return err == nil && waiting
	})
	assertHolder(t, db, pid)
	if err := other.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFailure(t, otherDone)
	assertHolder(t, db, pid)
	if err := process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFailure(t, done)
	// Through a port-forward PostgreSQL can observe the disconnect after
	// the local process exits. Wait for the session lock to be released.
	waitFor(t, "migration lock release after SIGTERM", func() bool {
		r, err := Observe(ctx, db)
		return err == nil && r.Runner == nil
	})
	assertWriter(t, db, writer, "records")
	probeState(t, m, db, "interrupted", "invalid")
}

func TestLostClientAfterDDL(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	if _, err := MigrateTo(ctx, dsn, opts, 1); err != nil {
		t.Fatal(err)
	}
	process, done := runnerProcess(t, dsn, "slow")
	waitFor(t, "slow DDL", func() bool {
		r, err := Observe(ctx, db)
		return err == nil && r.State == "migrating" && r.Runner.WaitEvent == "PgSleep"
	})
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitFailure(t, done)
	waitFor(t, "orphan completion", func() bool {
		r, err := Observe(ctx, db)
		return err == nil && r.State == "interrupted"
	})
	var added bool
	if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid='records'::regclass AND attname='slow_probe')").Scan(&added); err != nil || !added {
		t.Fatalf("DDL did not commit: %v", err)
	}
	m := probeSet(t, "SET LOCAL lock_timeout='30s'; SELECT pg_sleep(2); ALTER TABLE records ADD COLUMN IF NOT EXISTS slow_probe int")
	if _, err := m.run(ctx, dsn, opts, 0, true); err != nil {
		t.Fatal(err)
	}
	if s, err := m.run(ctx, dsn, opts, 0, false); err != nil || s.Dirty || s.Version != 2 {
		t.Fatalf("replay %+v: %v", s, err)
	}
}

func TestLockDiagnostics(t *testing.T) {
	dsn, db := tempDB(t)
	m := probeSet(t, "SET LOCAL lock_timeout='250ms'; ALTER TABLE records ADD COLUMN probe int")
	if _, err := m.run(t.Context(), dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	_, pid := holdWriter(t, db)
	_, err := m.run(t.Context(), dsn, opts, 0, false)
	wantErr(t, err, "no invalid Results index")
	assertWriter(t, db, pid, "records")
}

func TestStartupMigrationState(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	if _, err := MigrateTo(ctx, dsn, opts, 1); err != nil {
		t.Fatal(err)
	}
	exec(t, db, fmt.Sprintf("UPDATE %s SET version=3,dirty=true", migrationsTable))
	_, err := Check(ctx, db, 3)
	wantErr(t, err, "results-admin repair")
	exec(t, db, "UPDATE "+migrationsTable+" SET version=4")
	key, err := lockKey(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var pid int
	if err := c.QueryRowContext(ctx, "SELECT pg_backend_pid() FROM pg_advisory_lock($1::bigint)", key).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := Check(ctx, db, 3); err != nil {
		t.Fatal(err)
	}
	assertHolder(t, db, pid)
}

func TestStopBetweenMigrations(t *testing.T) {
	dsn, db := tempDB(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := probeSet(t, probeSQL)
	o := opts
	o.Logf = func(format string, a ...any) {
		if strings.HasPrefix(fmt.Sprintf(format, a...), "completed migration 1 ") {
			cancel()
		}
	}
	if _, err := m.run(ctx, dsn, o, 0, false); err == nil {
		t.Fatal("cancelled run succeeded")
	}
	r := probeState(t, m, db, "clean", "missing")
	if r.Version != 1 || r.Runner != nil {
		t.Fatalf("stopped at %+v", r)
	}
	if _, err := m.run(t.Context(), dsn, opts, 0, false); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "clean", "present")
}

func TestScopedRepair(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, probeSQL)
	if _, err := m.run(ctx, dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "UPDATE "+migrationsTable+" SET version=2,dirty=true", "CREATE SCHEMA other", "CREATE TABLE other.records(id int)", "CREATE INDEX tekton_results_records_probe ON other.records(id)")
	if _, err := m.inspectRepair(ctx, db, 0); err != nil {
		t.Fatal(err)
	}
	// Drift after preview must be checked afresh at execution.
	exec(t, db, "CREATE UNIQUE INDEX tekton_results_records_probe ON results (id)")
	r, err := m.report(ctx, db)
	if err != nil || r.Next != "" || r.State != "interrupted" {
		t.Fatalf("unexpected advice for collision: %+v, %v", r, err)
	}
	checkRunbook(t, r)
	_, err = m.run(ctx, dsn, opts, 0, true)
	wantErr(t, err, "does not match")
	s, err := ReadStatus(ctx, db)
	if err != nil || !s.Dirty {
		t.Fatalf("lost dirty history: %+v %v", s, err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM pg_class WHERE relname='tekton_results_records_probe'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("unexpected index count %d: %v", count, err)
	}
}

// Prove the Go deadline independently of lock_timeout, before a migration
// driver has even created the history table.
func TestLockBeforeInitialization(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	key, err := lockKey(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	var pid int
	if err := blocker.QueryRowContext(ctx, "SELECT pg_backend_pid() FROM pg_advisory_lock($1::bigint)", key).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	worker, err := Open(dsn, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	c, err := worker.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	limit, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err = acquire(limit, c, db, key, 200*time.Millisecond, false)
	wantErr(t, err, strconv.Itoa(pid))
	assertHolder(t, db, pid)
	_, err = PreviewRepair(ctx, db)
	wantErr(t, err, strconv.Itoa(pid))
	assertHolder(t, db, pid)
	var absent bool
	if err := db.QueryRow("SELECT to_regclass($1) IS NULL", migrationsTable).Scan(&absent); err != nil || !absent {
		t.Fatalf("created history without lock: %v", err)
	}
}

func TestRepairAfterCleanupInterruption(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, probeSQL)
	if _, err := m.run(ctx, dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	tx, pid := holdWriter(t, db)
	_, done := startBuild(t, m, db, dsn, pid)
	if err := CancelMigration(ctx, db); err != nil {
		t.Fatal(err)
	}
	waitFailure(t, done)
	o := opts
	o.LockTimeout = 300 * time.Millisecond
	assertWriter(t, db, pid, "records")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "interrupted", "invalid")
	// Hold a read lock on history so the DROP can commit but SetVersion
	// cannot truncate history. A second recovery must tolerate the missing index.
	reader, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	if err := reader.QueryRow("SELECT pg_backend_pid() FROM " + migrationsTable).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	_, err = m.run(ctx, dsn, o, 0, true)
	if pgCode(err) != "55P03" {
		t.Fatalf("expected failure resetting history, got %v", err)
	}
	var held bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=$1 AND relation=$2::regclass AND mode='AccessShareLock' AND granted)", pid, migrationsTable).Scan(&held); err != nil || !held {
		t.Fatalf("history reader lost lock: %v", err)
	}
	if err := reader.Rollback(); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "interrupted", "missing")
	o = opts
	o.RepairInterrupted = true
	if _, err := m.run(ctx, dsn, o, 0, false); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "clean", "present")
}

func TestIndexCollisionKeepsHistoryClean(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, probeSQL)
	if _, err := m.run(ctx, dsn, opts, 1, false); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "CREATE INDEX tekton_results_records_probe ON records (name)")
	_, err := m.run(ctx, dsn, opts, 0, false)
	wantErr(t, err, "does not match")
	s, err := ReadStatus(ctx, db)
	if err != nil || s.Dirty || s.Version != 1 {
		t.Fatalf("collision changed history: %+v, %v", s, err)
	}
	if got := probeState(t, m, db, "clean", "mismatched"); got.Next != "" {
		t.Fatalf("unsafe advice for pending collision: %+v", got)
	} else {
		checkRunbook(t, got)
	}
	exec(t, db, "DROP INDEX tekton_results_records_probe")
	if _, err := m.run(ctx, dsn, opts, 0, false); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerSettings(t *testing.T) {
	ctx := t.Context()
	_, db := tempDB(t)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := configureRunner(ctx, conn, "test-release"); err != nil {
		t.Fatal(err)
	}
	var ok bool
	err = conn.QueryRowContext(ctx, `SELECT current_setting('idle_in_transaction_session_timeout')::interval = interval '5 minutes'
 AND coalesce(current_setting('idle_session_timeout',true),'5min')::interval = interval '5 minutes'
 AND current_setting('application_name')='results-admin/test-release'`).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("runner configuration: %v, %v", ok, err)
	}
}

func TestIndexRecovery(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	exec(t, db, `CREATE SCHEMA "Results Team"`)
	var database string
	if err := db.QueryRow("SELECT quote_ident(current_database())").Scan(&database); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "ALTER DATABASE "+database+` SET search_path = "Results Team", public`,
		"ALTER DATABASE "+database+" SET quote_all_identifiers = on")
	custom, err := Open(dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer custom.Close()
	var configured bool
	if err := custom.QueryRow(`SELECT current_schema()='Results Team' AND current_setting('quote_all_identifiers')='off'`).Scan(&configured); err != nil || !configured {
		t.Fatalf("unexpected schema or identifier quoting: %v", err)
	}
	baseline, err := files.ReadFile("001_baseline.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	m := loadSet(fstest.MapFS{
		"001_baseline.up.sql": {Data: baseline},
		"002_extra.up.sql":    {Data: []byte("SET LOCAL lock_timeout='30s';\nCREATE TABLE IF NOT EXISTS extra (id int, owners text[]);")},
		"003_list.up.sql": {Data: []byte(`-- order matters
CREATE INDEX CONCURRENTLY IF NOT EXISTS tekton_results_records_probe ON records
USING btree (created_time DESC NULLS LAST, parent DESC) INCLUDE (id)
WHERE (created_time IS NOT NULL);`)},
		"004_owners.up.sql": {Data: []byte(`CREATE INDEX CONCURRENTLY IF NOT EXISTS tekton_results_by_owner ON extra
USING gin (owners) WHERE (owners IS NOT NULL);`)},
	})
	if _, err := m.run(ctx, dsn, opts, 0, false); err != nil {
		t.Fatal(err)
	}
	r := probeState(t, m, custom, "clean", "present")
	if !r.IndexesReady {
		t.Fatalf("expected ready indexes: %+v", r)
	}
	exec(t, custom, "DROP INDEX tekton_results_records_probe", "DROP INDEX tekton_results_by_owner")
	r = probeState(t, m, custom, "clean", "missing")
	if r.IndexesReady || r.Next != "results-admin repair --index tekton_results_records_probe" {
		t.Fatalf("first repair: %+v", r)
	}
	checkRunbook(t, r)
	// Builds on a later table must also prevent repair of a baseline table.
	tx, err := custom.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("LOCK TABLE extra IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := custom.ExecContext(ctx, "CREATE INDEX CONCURRENTLY unrelated ON extra (id)")
		done <- err
	}()
	waitFor(t, "build on extra", func() bool {
		report := probeState(t, m, custom, "clean", "missing")
		return len(report.Builds) == 1 && report.Builds[0].Table == "extra"
	})
	_, err = m.repairIndex(ctx, dsn, opts, "tekton_results_records_probe", false)
	wantErr(t, err, "index build")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tekton_results_records_probe", "tekton_results_by_owner"} {
		if _, err := m.repairIndex(ctx, dsn, opts, name, true); err != nil {
			t.Fatal(err)
		}
		var absent bool
		if err := custom.QueryRow("SELECT to_regclass($1) IS NULL", name).Scan(&absent); err != nil || !absent {
			t.Fatalf("dry run created %s: %v", name, err)
		}
		if _, err := m.repairIndex(ctx, dsn, opts, name, false); err != nil {
			t.Fatal(err)
		}
		next := probeState(t, m, custom, "clean", "present")
		if next.Status != r.Status || next.IndexesReady != (name == "tekton_results_by_owner") {
			t.Fatalf("after %s: %+v", name, next)
		}
		if name == "tekton_results_records_probe" && next.Next != "results-admin repair --index tekton_results_by_owner" {
			t.Fatalf("second repair: %+v", next)
		}
		checkRunbook(t, next)
	}
	for _, name := range []string{"tekton_results_by_owner", "records_by_name", "extra", "unknown"} {
		if _, err := m.repairIndex(ctx, dsn, opts, name, false); err == nil {
			t.Fatalf("repaired %s", name)
		}
	}
	exec(t, custom, "DROP INDEX tekton_results_records_probe", "CREATE INDEX tekton_results_records_probe ON records (name)")
	_, err = m.repairIndex(ctx, dsn, opts, "tekton_results_records_probe", false)
	wantErr(t, err, "does not match")
	if got := probeState(t, m, custom, "clean", "mismatched"); got.IndexesReady || got.Next != "" {
		t.Errorf("unsafe recommendation for mismatched index: %+v", got)
	}

	// Never rebuild a missing index on a fallback table in another schema.
	exec(t, custom, "DROP TABLE extra", "CREATE TABLE public.extra (owners text[])")
	_, err = m.repairIndex(ctx, dsn, opts, "tekton_results_by_owner", false)
	wantErr(t, err, "current schema")
	var created bool
	if err := db.QueryRow("SELECT to_regclass('public.tekton_results_by_owner') IS NOT NULL").Scan(&created); err != nil || created {
		t.Fatalf("unexpected fallback index: %v, %v", created, err)
	}
}

func TestInvalidIndexWithCleanHistory(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, strings.Replace(probeSQL, "CREATE INDEX", "CREATE\nINDEX", 1))
	unknown := probeSet(t, strings.Replace(probeSQL, "records_probe", "other_probe", 1))
	if _, err := m.run(ctx, dsn, opts, 0, false); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "DROP INDEX tekton_results_records_probe")
	tx, writer := holdWriter(t, db)
	o := opts
	o.LockTimeout = 150 * time.Millisecond
	cancelRepair := func(phase string) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			_, err := m.repairIndex(ctx, dsn, o, "tekton_results_records_probe", false)
			done <- err
		}()
		waitFor(t, phase, func() bool {
			select {
			case err := <-done:
				t.Fatalf("repair exited early: %v", err)
			default:
			}
			r, err := m.observe(ctx, db, 0)
			if err != nil {
				t.Fatal(err)
			}
			return r.Runner != nil && r.Runner.WaitEvent != "" && r.Runner.Activity == "active" &&
				r.State == "clean" && r.Next == "results-admin status" && (len(r.Builds) > 0) == (phase == "create")
		})
		select {
		case err := <-done:
			t.Fatalf("%s timed out while waiting for writer: %v", phase, err)
		case <-time.After(350 * time.Millisecond):
		}
		r, err := m.observe(ctx, db, 0)
		if err != nil || r.Runner == nil || r.Runner.RepairIndex != "tekton_results_records_probe" {
			t.Fatalf("unidentified repair: %+v, %v", r.Runner, err)
		}
		if err := unknown.cancelMigration(ctx, db); err == nil {
			t.Fatal("cancelled repair of an unknown index")
		}
		if err := m.cancelMigration(ctx, db); err != nil {
			t.Fatal(err)
		}
		waitFailure(t, done)
		assertWriter(t, db, writer, "records")
		r = probeState(t, m, db, "clean", "invalid")
		if r.Dirty || r.Version != 2 || r.Next != "results-admin repair --index tekton_results_records_probe" {
			t.Fatal(r)
		}
	}
	cancelRepair("create")
	cancelRepair("drop")
	assertWriter(t, db, writer, "records")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	r := probeState(t, m, db, "clean", "invalid")
	if r.Dirty || r.IndexesReady {
		t.Fatal(r)
	}
	if _, err := m.repairIndex(ctx, dsn, opts, "tekton_results_records_probe", true); err != nil {
		t.Fatal(err)
	}
	probeState(t, m, db, "clean", "invalid")
	if _, err := m.repairIndex(ctx, dsn, opts, "tekton_results_records_probe", false); err != nil {
		t.Fatal(err)
	}
	if got := probeState(t, m, db, "clean", "present"); !got.IndexesReady || got.Status != r.Status {
		t.Fatal(got)
	}
}

func TestCancelIgnoresUnrelatedStatement(t *testing.T) {
	ctx := t.Context()
	dsn, db := tempDB(t)
	m := probeSet(t, probeSQL)
	if _, err := m.run(ctx, dsn, opts, 0, false); err != nil {
		t.Fatal(err)
	}
	key, err := lockKey(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	pid, err := configureRunner(ctx, conn, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := acquire(ctx, conn, db, key, time.Second, true); err != nil {
		t.Fatal(err)
	}
	// Even a verified Results lock holder may be doing unrelated work.
	other, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := conn.ExecContext(other, "SELECT pg_sleep(30)"); done <- err }()
	defer func() { stop(); <-done }()
	waitFor(t, "sleep", func() bool {
		r, err := holder(ctx, db, key)
		return err == nil && r != nil && r.PID == pid && r.WaitEvent == "PgSleep"
	})
	if err := m.cancelMigration(ctx, db); err == nil {
		t.Error("cancelled an unrelated statement")
	}
	if r, err := holder(ctx, db, key); err != nil || r == nil || r.WaitEvent != "PgSleep" {
		t.Fatalf("unrelated query interrupted: %+v, %v", r, err)
	}
}
