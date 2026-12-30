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
	"sync/atomic"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	migratepgx "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const defaultLockWait = 30 * time.Second

// WithInstance takes its own connection from a pool and locks while
// initializing history. Give it only the session that already owns the
// lock. A replacement session would have lost the lock, so refuse it.
func (m migrationSet) run(ctx context.Context, dsn string, o Options, target uint, repairOnly bool) (s Status, err error) {
	if m.err != nil {
		return s, m.err
	}
	var sealed atomic.Bool
	var connected atomic.Pointer[pgx.Conn]
	db, err := connect(ctx, dsn, o,
		stdlib.OptionBeforeConnect(func(context.Context, *pgx.ConnConfig) error {
			if sealed.Load() {
				return errors.New("migration session lost")
			}
			return nil
		}),
		stdlib.OptionAfterConnect(func(_ context.Context, c *pgx.Conn) error { connected.Store(c); return nil }))
	if err != nil {
		return s, err
	}
	sealed.Store(true)
	db.SetMaxOpenConns(1)
	defer db.Close() //nolint:errcheck // driver also closes this pool
	// Keep a handle for constructor failure, when the driver can leak its
	// checked-out session. Publish the connection across the connector callback.
	physical := connected.Load()
	if physical == nil {
		return s, errors.New("migration session unavailable")
	}
	observer := stdlib.OpenDB(*physical.Config())
	defer observer.Close() //nolint:errcheck // read-only observer
	conn, err := db.Conn(ctx)
	if err != nil {
		return s, err
	}
	defer conn.Close() //nolint:errcheck // returned explicitly before driver initialization
	key, err := lockKey(ctx, conn)
	if err != nil {
		return s, err
	}
	pid, err := configureRunner(ctx, conn, o.Release)
	if err != nil {
		return s, err
	}
	if err := acquire(ctx, conn, observer, key, o.LockTimeout, repairOnly); err != nil {
		return s, err
	}

	s, err = ReadStatus(ctx, conn)
	if err != nil {
		return s, err
	}
	recoverDirty := s.Dirty && o.RepairInterrupted && target == 0
	if repairOnly || recoverDirty {
		if err := m.cleanup(ctx, conn, pid, o); err != nil {
			return s, err
		}
	} else if s.Dirty {
		return s, fmt.Errorf("schema version %d is dirty, run results-admin status before retrying", s.Version)
	}
	if err := conn.Close(); err != nil {
		return s, err
	}
	if err := ctx.Err(); err != nil {
		return s, err
	}
	stop := watchCancellation(ctx, observer, key, pid)
	drv, err := migratepgx.WithInstance(db, &migratepgx.Config{MigrationsTable: migrationsTable})
	if err != nil {
		stop()
		// The driver can return an error with its sql.Conn still checked out.
		return s, errors.Join(fmt.Errorf("initialize migration driver: %w", err), physical.Close(context.Background()))
	}
	defer func() { err = errors.Join(err, drv.Close()) }()
	defer stop()
	if repairOnly || recoverDirty {
		if err := ctx.Err(); err != nil {
			return s, err
		}
		version, dirty, err := drv.Version()
		if err != nil {
			return s, err
		}
		if !dirty || version != s.Version {
			return s, errors.New("migration history changed before repair")
		}
		if err := resetHistory(drv, s.Version); err != nil {
			return s, fmt.Errorf("restore migration history: %w", err)
		}
		o.logf("repaired interrupted migration %d", s.Version)
		s, err = ReadStatus(ctx, observer)
		if err != nil || repairOnly {
			return s, err
		}
	}
	err = m.apply(ctx, observer, drv, s, target, o)
	if ctx.Err() != nil {
		return Status{}, errors.Join(ctx.Err(), err)
	}
	result, statusErr := ReadStatus(ctx, observer)
	return result, errors.Join(err, statusErr)
}

func configureRunner(ctx context.Context, c *sql.Conn, release string) (int, error) {
	if release == "" {
		release = "devel"
	}
	var pid, version int
	var application string
	err := c.QueryRowContext(ctx, `SELECT pg_backend_pid(),current_setting('server_version_num')::int,
 set_config('application_name',$1,false)`, "results-admin/"+release).Scan(&pid, &version, &application)
	if err != nil {
		return 0, err
	}
	// Reap orphaned sessions so an idle backend cannot hold the migration
	// lock indefinitely. Active SQL (including lock waits) is unaffected.
	// Keep pauses between statements below five minutes. A longer pause,
	// even while doing work on the observer, can cost this session its lock.
	if version < 140000 {
		_, err = c.ExecContext(ctx, "SET idle_in_transaction_session_timeout = '5min'")
		return pid, err
	}
	if _, err := c.ExecContext(ctx, "SET idle_session_timeout = '5min'; SET idle_in_transaction_session_timeout = '5min'"); err != nil {
		return 0, err
	}
	// Servers without kernel support reject any nonzero interval. Keep
	// this optional SET separate so rejection cannot roll back idle limits.
	_, err = c.ExecContext(ctx, "SET client_connection_check_interval = '10s'")
	if pgCode(err) == pgerrcode.InvalidParameterValue {
		return pid, nil
	}
	return pid, err
}

func acquire(ctx context.Context, c *sql.Conn, observer *sql.DB, key string, budget time.Duration, immediate bool) error {
	if budget <= 0 {
		budget = defaultLockWait
	}
	wait, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var err error
	if immediate {
		var ok bool
		err = c.QueryRowContext(wait, "SELECT pg_try_advisory_lock($1::bigint)", key).Scan(&ok)
		if err == nil && !ok {
			err = errors.New("migration lock is busy")
		}
	} else {
		_, err = c.ExecContext(wait, "SELECT pg_advisory_lock($1::bigint)", key)
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	lookup, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	r, lookupErr := holder(lookup, observer, key)
	if r != nil {
		reason := "timed out waiting for the migration lock"
		if immediate {
			reason = "cannot repair while the migration lock is held"
		}
		return fmt.Errorf("%s by PID %d, run results-admin status: %w", reason, r.PID, err)
	}
	return fmt.Errorf("acquire migration lock: %w", errors.Join(err, lookupErr))
}

func (m migrationSet) apply(ctx context.Context, observer *sql.DB, drv database.Driver, s Status, target uint, o Options) (err error) {
	latest, err := m.latest()
	if err != nil {
		return err
	}
	switch {
	case target == 0:
		if s.Effective() > latest {
			o.logf("schema version %d is newer than version %d of this release; nothing to apply", s.Version, latest)
			return nil
		}
		target = latest
	case target < s.Effective():
		return fmt.Errorf("target version %d is below current version %d; downgrades are not supported", target, s.Version)
	case target > latest:
		return fmt.Errorf("target version %d exceeds latest migration %d", target, latest)
	}
	if !s.Initialized {
		if err := adopt(ctx, observer, drv); err != nil {
			return err
		}
		s, err = ReadStatus(ctx, observer)
		if err != nil {
			return err
		}
	}
	if s.Effective() == target {
		return nil
	}
	src, err := iofs.New(m.source, ".")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	engine, err := migrate.NewWithInstance("iofs", src, "pgx5", heldLock{
		Driver: drv, indexes: m.indexes,
		checkIndex: func(spec indexSpec, dirty bool) error {
			if dirty {
				_, err := spec.inspect(ctx, observer)
				return err
			}
			return spec.verify(ctx, observer)
		},
	})
	if err != nil {
		return err
	}
	for v := s.Effective() + 1; v <= target; v++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := time.Now()
		o.logf("applying migration %d of %d", v, target)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := engine.Steps(1); err != nil {
			return fmt.Errorf("migration %d failed after %s: %w", v, time.Since(started), m.migrationError(ctx, observer, err))
		}
		o.logf("completed migration %d in %s", v, time.Since(started))
	}
	return ctx.Err()
}
