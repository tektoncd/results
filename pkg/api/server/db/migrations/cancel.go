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
	"slices"
	"strings"
	"time"
)

// The engine runs statements on a background context. Cancel from another
// connection while the original PID still owns the migration lock. A signal
// can reach a short setup statement just before the driver starts the build.
// Keep trying until the driver returns, bounding each attempt independently.
func watchCancellation(ctx context.Context, db *sql.DB, key string, pid int) func() {
	watch, finish := context.WithCancel(context.WithoutCancel(ctx))
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for watch.Err() == nil {
			attempt, cancel := context.WithTimeout(watch, 5*time.Second)
			_, _ = db.ExecContext(attempt, "SELECT pg_cancel_backend(l.pid)"+holderSQL+
				" AND l.pid=$2 AND a.state='active'", key, pid)
			cancel()
			select {
			case <-ticker.C:
			case <-watch.Done():
				return
			}
		}
	})
	return func() {
		finish()
		if !stop() {
			<-stopped
		}
	}
}

// CancelMigration only targets the observed active statement of a Results
// runner. A sent cancellation signal alone does not establish interruption.
func CancelMigration(ctx context.Context, db *sql.DB) error {
	return embedded.cancelMigration(ctx, db)
}

func (m migrationSet) cancelMigration(ctx context.Context, db *sql.DB) error {
	report, err := m.observe(ctx, db, 0)
	if err != nil {
		return err
	}
	r := report.Runner
	if r == nil {
		return errors.New("no running migration or index repair to cancel")
	}
	// Clean history is cancellable only during a tagged DROP or CREATE
	// for an applied index known to this release.
	var repair *indexSpec
	var tag string
	if report.State != "migrating" {
		n := slices.IndexFunc(m.indexes, func(s indexSpec) bool {
			return s.name == r.RepairIndex && s.version <= report.Version
		})
		if report.State != "clean" || n < 0 {
			return errors.New("no verified migration or managed index repair to cancel")
		}
		repair = &m.indexes[n]
		tag = repair.repairTag()
	}
	if r.started == nil || r.queryStarted == nil || !strings.HasPrefix(r.Application, "results-admin/") {
		return fmt.Errorf("cannot verify migration PID %d, use the migration role", r.PID)
	}
	key, err := lockKey(ctx, db)
	if err != nil {
		return err
	}
	var sent bool
	err = db.QueryRowContext(ctx, `SELECT pg_cancel_backend(l.pid)`+holderSQL+`
 AND l.pid=$2 AND a.backend_start=$3 AND a.query_start=$4 AND a.state='active'
 AND a.application_name=$5 AND ($7 OR starts_with(a.query,$8))
 AND EXISTS (SELECT 1 FROM `+migrationsTable+` WHERE version=$6 AND dirty=$7)`,
		key, r.PID, r.started, r.queryStarted, r.Application, report.Version, report.Dirty, tag).Scan(&sent)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !sent {
		return errors.New("migration or repair changed or is no longer active, run results-admin status")
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		current, err := holder(wait, db, key)
		if err != nil {
			return err
		}
		if current == nil {
			s, err := ReadStatus(wait, db)
			if err != nil {
				return err
			}
			if s != report.Status {
				return errors.New("migration history changed during cancellation, run results-admin status")
			}
			if repair != nil {
				i, err := repair.inspect(wait, db)
				if err != nil {
					return err
				}
				if i.valid {
					return errors.New("index repair finished during cancellation, run results-admin status")
				}
			}
			return nil
		}
		if current.PID != r.PID {
			return errors.New("another migration took the lock, run results-admin status")
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("PID %d still holds the lock, run results-admin status", r.PID)
		case <-time.After(100 * time.Millisecond):
		}
	}
}
