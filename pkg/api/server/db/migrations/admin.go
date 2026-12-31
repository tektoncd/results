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
	"io"
	"io/fs"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// Options bounds an administrative operation.
type Options struct {
	// Release identifies the Job image in PostgreSQL activity.
	Release string
	// RepairInterrupted enables recovery before MigrateUp. Explicit targets stay strict.
	RepairInterrupted bool
	// ConnectTimeout bounds establishing each database connection.
	ConnectTimeout time.Duration
	// LockTimeout bounds advisory lock acquisition and metadata lock waits.
	// Ordinary DDL sets a local timeout. Concurrent index DDL waits indefinitely.
	LockTimeout time.Duration
	// StatementTimeout bounds each statement (PostgreSQL statement_timeout).
	StatementTimeout time.Duration
	// WaitTimeout is how long Connect keeps retrying while the database is
	// not reachable yet, for example while it is still starting.
	WaitTimeout time.Duration
	// Reload, if set, returns the current connection settings. Connect calls
	// it before each retry while waiting for the database.
	Reload func() (string, error)
	// Logf, if set, reports progress, including each failed attempt while
	// waiting for the database.
	Logf func(format string, args ...any)
}

// Open connects to PostgreSQL for administrative operations, applying the
// limits in o to every session.
func Open(dsn string, o Options) (*sql.DB, error) {
	return open(dsn, o)
}

func open(dsn string, o Options, hooks ...stdlib.OptionOpenDB) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		// pgx redacts the password in the connection string it includes in
		// the message only on a best-effort basis; a quoted password with an
		// escaped quote is partly shown. Leave the string out altogether.
		var pe *pgconn.ParseConfigError
		if errors.As(err, &pe) {
			redacted := *pe
			redacted.ConnString = "<redacted>"
			err = &redacted
		}
		return nil, fmt.Errorf("parse database connection settings: %w", err)
	}
	if o.ConnectTimeout > 0 {
		cfg.ConnectTimeout = o.ConnectTimeout
	}
	cfg.RuntimeParams["quote_all_identifiers"] = "off"
	cfg.RuntimeParams["lock_timeout"] = strconv.FormatInt(o.LockTimeout.Milliseconds(), 10)
	cfg.RuntimeParams["statement_timeout"] = strconv.FormatInt(o.StatementTimeout.Milliseconds(), 10)
	return stdlib.OpenDB(*cfg, hooks...), nil
}

// Connect opens the database like Open and waits until it accepts
// connections. Errors showing that the server is not reachable yet are
// retried for up to o.WaitTimeout; any other error is returned immediately.
// If o.Reload is set, the connection settings are reloaded before each retry,
// so a configuration change made while waiting takes effect.
func Connect(ctx context.Context, dsn string, o Options) (*sql.DB, error) {
	return connect(ctx, dsn, o)
}

func connect(ctx context.Context, dsn string, o Options, hooks ...stdlib.OptionOpenDB) (*sql.DB, error) {
	deadline := time.Now().Add(o.WaitTimeout)
	delay := time.Second
	for {
		db, err := open(dsn, o, hooks...)
		if err != nil {
			return nil, err
		}
		err = db.PingContext(ctx)
		if err == nil {
			return db, nil
		}
		if cerr := db.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
		if !notReachable(err) || ctx.Err() != nil {
			return nil, fmt.Errorf("connect to database: %w", err)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if o.WaitTimeout > 0 {
				return nil, fmt.Errorf("connect to database: still not reachable after %s: %w", o.WaitTimeout, err)
			}
			return nil, fmt.Errorf("connect to database: %w", err)
		}
		wait := min(delay, remaining)
		o.logf("database not reachable, retrying in %s: %v", wait, err)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connect to database: %w", err)
		case <-time.After(wait):
		}
		delay = min(2*delay, 10*time.Second)
		if o.Reload != nil {
			next, err := o.Reload()
			if err != nil {
				return nil, fmt.Errorf("reload database settings: %w", err)
			}
			if next != dsn {
				o.logf("database settings changed, using the new settings")
				dsn = next
			}
		}
	}
}

func (o Options) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

// notReachable reports whether err means the server could not be reached or
// is not accepting connections yet, as opposed to rejecting the request.
func notReachable(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == pgerrcode.CannotConnectNow || pgErr.Code == pgerrcode.TooManyConnections
	}
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

type migrationSet struct {
	source  fs.FS
	indexes []indexSpec
	tables  []string
	err     error
}

var embedded = loadSet(files)

// Latest returns the highest embedded migration version.
func Latest() (uint, error) { return embedded.latest() }

func (m migrationSet) latest() (latest uint, err error) {
	if m.err != nil {
		return 0, m.err
	}
	src, err := iofs.New(m.source, ".")
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	v, err := src.First()
	if err != nil {
		return 0, fmt.Errorf("read embedded migrations: %w", err)
	}
	for {
		next, err := src.Next(v)
		if errors.Is(err, fs.ErrNotExist) {
			return v, nil
		}
		if err != nil {
			return 0, fmt.Errorf("read embedded migrations: %w", err)
		}
		v = next
	}
}

// MigrateUp applies all pending embedded migrations.
func MigrateUp(ctx context.Context, dsn string, o Options) (Status, error) {
	return embedded.run(ctx, dsn, o, 0, false)
}

// MigrateTo applies embedded migrations up to target. It never downgrades.
func MigrateTo(ctx context.Context, dsn string, o Options, target uint) (Status, error) {
	if target == 0 {
		return Status{}, errors.New("target version must be at least 1")
	}
	return embedded.run(ctx, dsn, o, target, false)
}

// adopt records version 1 for a database created by a release that managed
// the schema with GORM AutoMigrate, provided its structure matches the
// baseline exactly. Existing data is not changed. API servers of such a
// release may keep running: their AutoMigrate finds the baseline complete and
// changes nothing, and later migrations leave baseline objects untouched.
func adopt(ctx context.Context, db *sql.DB, drv database.Driver) error {
	legacy, err := hasResultsTables(ctx, db)
	if err != nil || !legacy {
		return err
	}
	if err := ValidateStructure(ctx, db); err != nil {
		return fmt.Errorf("cannot adopt the existing Results tables: %w", err)
	}
	return drv.SetVersion(1, false)
}

func hasResultsTables(ctx context.Context, q Queryer) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, "SELECT to_regclass('results') IS NOT NULL OR to_regclass('records') IS NOT NULL").Scan(&exists)
	return exists, err
}

// heldLock lets migrate.Migrate run inside a lock its caller already holds, so
// the state checks and the migration form one critical section.
type heldLock struct {
	database.Driver
	indexes    []indexSpec
	checkIndex func(spec indexSpec, dirty bool) error
}

// Check for collisions before starting an index migration. IF NOT EXISTS
// can skip a conflicting or invalid index, so verify again before success.
func (d heldLock) SetVersion(version int, dirty bool) error {
	for _, spec := range d.indexes {
		if spec.version != version {
			continue
		}
		if !dirty {
			if err := d.Run(strings.NewReader("RESET lock_timeout")); err != nil {
				return err
			}
		}
		if err := d.checkIndex(spec, dirty); err != nil {
			return err
		}
		if err := d.Driver.SetVersion(version, dirty); err != nil {
			return err
		}
		if dirty {
			return d.Run(strings.NewReader(unlimitedIndexWait))
		}
		return nil
	}
	return d.Driver.SetVersion(version, dirty)
}

func (heldLock) Lock() error   { return nil }
func (heldLock) Unlock() error { return nil }
