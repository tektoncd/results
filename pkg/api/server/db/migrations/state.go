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
	"time"

	"github.com/golang-migrate/migrate/v4/database"
)

// Report adds live observations to the recorded schema version.
type Report struct {
	Status
	Latest       uint          `json:"latest"`
	State        string        `json:"state"`
	Message      string        `json:"message"`
	Next         string        `json:"next"`
	Runner       *Runner       `json:"runner"`
	IndexesReady bool          `json:"indexesReady"`
	Indexes      []IndexStatus `json:"indexes"`
	Builds       []Build       `json:"builds"`
}

// Runner identifies the session holding the migration lock. Activity
// details may be hidden from an observer running under another role.
type Runner struct {
	PID                   int    `json:"pid"`
	RepairIndex           string `json:"repairIndex,omitempty"`
	Activity              string `json:"activity,omitempty"`
	Application           string `json:"application"`
	ElapsedSeconds        *int64 `json:"elapsedSeconds"`
	WaitEvent             string `json:"waitEvent,omitempty"`
	started, queryStarted *time.Time
}

// Build reports the progress of a CREATE INDEX or REINDEX operation.
type Build struct {
	PID         int    `json:"pid"`
	Table       string `json:"table"`
	Index       string `json:"index,omitempty"`
	Phase       string `json:"phase"`
	BlocksDone  int64  `json:"blocksDone"`
	BlocksTotal int64  `json:"blocksTotal"`
}

// IndexStatus describes an observed index or a missing required index.
type IndexStatus struct {
	Table string `json:"table"`
	Name  string `json:"name"`
	State string `json:"state"`
	Next  string `json:"next,omitempty"`
}

func lockKey(ctx context.Context, q Queryer) (string, error) {
	var name, schema string
	if err := q.QueryRowContext(ctx, "SELECT current_database(), current_schema()").Scan(&name, &schema); err != nil {
		return "", err
	}
	return database.GenerateAdvisoryLockId(name, schema, migrationsTable)
}

// GenerateAdvisoryLockId returns a uint32 passed to pg_advisory_lock(bigint).
// Match the one-argument form, the current database and granted locks only.
const holderSQL = `
 FROM pg_locks l LEFT JOIN pg_stat_activity a ON a.pid=l.pid
 WHERE l.locktype='advisory' AND l.granted AND l.mode='ExclusiveLock'
   AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())
   AND l.classid=0 AND l.objsubid=1 AND l.objid::bigint=$1::bigint`

func holder(ctx context.Context, q Queryer, key string) (*Runner, error) {
	var r Runner
	err := q.QueryRowContext(ctx, `SELECT l.pid, coalesce(a.application_name,''),coalesce(a.state,''),
 floor(extract(epoch FROM clock_timestamp()-a.query_start))::bigint,
 coalesce(a.wait_event,''),a.backend_start,a.query_start,
 coalesce(substring(a.query from
  '^/\* results-admin repair --index (tekton_results_[a-z0-9_]+) \*/ (?:CREATE|DROP)\s+INDEX\s+CONCURRENTLY\s'),'')`+holderSQL, key).
		Scan(&r.PID, &r.Application, &r.Activity, &r.ElapsedSeconds, &r.WaitEvent, &r.started, &r.queryStarted, &r.RepairIndex)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect migration lock: %w", err)
	}
	return &r, nil
}

// PostgreSQL hides relid and progress counters for other roles. A backend
// listed in the progress view still has visible relation locks. Conservatively
// block repair if that builder is locking a Results table.
const progressSQL = `
 SELECT p.pid,c.relname,coalesce(i.relname,''),coalesce(p.phase,''),
        coalesce(p.blocks_done,0),coalesce(p.blocks_total,0)
 FROM pg_stat_progress_create_index p
 JOIN pg_class c ON c.oid=p.relid OR (p.relid IS NULL AND EXISTS (
     SELECT 1 FROM pg_locks l WHERE l.pid=p.pid AND l.database=p.datid
     AND l.locktype='relation' AND l.relation=c.oid
 ))
 LEFT JOIN pg_class i ON i.oid=p.index_relid
 WHERE p.datid=(SELECT oid FROM pg_database WHERE datname=current_database())
 AND c.relnamespace=(SELECT oid FROM pg_namespace WHERE nspname=current_schema()) AND c.relname = ANY($1)
 ORDER BY p.pid`

const indexSQL = `
 SELECT t.relname, i.relname, x.indisvalid AND x.indisready AND x.indislive
 FROM pg_index x JOIN pg_class i ON i.oid=x.indexrelid JOIN pg_class t ON t.oid=x.indrelid
 WHERE t.relnamespace=(SELECT oid FROM pg_namespace WHERE nspname=current_schema()) AND t.relname = ANY($1)
 ORDER BY t.relname,i.relname`

func (r *Report) catalog(ctx context.Context, q Queryer, m migrationSet) error {
	r.Builds = []Build{}
	err := eachRow(ctx, q, m.tables, progressSQL, func(rows *sql.Rows) error {
		var b Build
		if err := rows.Scan(&b.PID, &b.Table, &b.Index, &b.Phase, &b.BlocksDone, &b.BlocksTotal); err != nil {
			return err
		}
		r.Builds = append(r.Builds, b)
		return nil
	})
	if err != nil {
		return fmt.Errorf("inspect index builds: %w", err)
	}
	r.Indexes = []IndexStatus{}
	err = eachRow(ctx, q, m.tables, indexSQL, func(rows *sql.Rows) error {
		var i IndexStatus
		var valid bool
		if err := rows.Scan(&i.Table, &i.Name, &valid); err != nil {
			return err
		}
		switch {
		case slices.ContainsFunc(r.Builds, func(b Build) bool { return b.Table == i.Table && b.Index == i.Name }):
			i.State = "building"
		case valid:
			i.State = "present"
		default:
			i.State = "invalid"
		}
		r.Indexes = append(r.Indexes, i)
		return nil
	})
	if err != nil {
		return fmt.Errorf("inspect Results indexes: %w", err)
	}
	for _, spec := range m.indexes {
		if !slices.ContainsFunc(r.Indexes, func(i IndexStatus) bool { return i.Table == spec.table && i.Name == spec.name }) {
			r.Indexes = append(r.Indexes, IndexStatus{Table: spec.table, Name: spec.name, State: "missing"})
		}
	}
	return nil
}

func (r *Report) advise(legacy bool) {
	r.Next = "results-admin migrate-up"
	switch {
	case !r.Initialized && legacy:
		r.State, r.Message = "uninitialized-legacy", "Existing Results tables need validation and adoption."
	case !r.Initialized:
		r.State, r.Message = "uninitialized-empty", "The Results schema has not been installed."
	case r.Dirty && r.Runner != nil:
		r.State, r.Next = "migrating", "results-admin status"
		r.Message = fmt.Sprintf("Migration %d is running (PID %d). Check progress again.", r.Version, r.Runner.PID)
	case r.Dirty:
		r.State, r.Next = "interrupted", "results-admin repair"
		r.Message = fmt.Sprintf("Migration %d was interrupted. Repair before retrying.", r.Version)
	case r.Effective() > r.Latest:
		r.State, r.Next, r.Message = "ahead", "results-admin check", "The database is newer than this release."
	case r.Effective() == r.Latest:
		r.State, r.Next, r.Message = "clean", "results-admin check", "All migrations for this release are complete."
	default:
		r.State, r.Message = "clean", "More migrations are available."
	}
	if r.Runner != nil && !r.Dirty {
		r.Next, r.Message = "results-admin status", fmt.Sprintf("The migration lock is held by PID %d. Check progress again.", r.Runner.PID)
	}
	if r.Runner != nil && !r.Dirty && r.Runner.RepairIndex != "" {
		r.Message = fmt.Sprintf("Repairing index %q (PID %d). Check progress again.", r.Runner.RepairIndex, r.Runner.PID)
	}
	if r.Dirty && r.Runner == nil && r.Version > 0 && uint(r.Version) > r.Latest {
		r.Next = "results-admin status"
		r.Message = fmt.Sprintf("Use the upgrading release's results-admin image with migration %d or later.", r.Version)
	}
}

// Observe reads the schema and live activity without initializing a driver.
// Use a pool from Open or Connect. Index comparison requires the session's
// quote_all_identifiers setting to be off for canonical pg_get_indexdef output.
func Observe(ctx context.Context, q Queryer) (Report, error) {
	return embedded.report(ctx, q)
}

func (m migrationSet) report(ctx context.Context, q Queryer) (Report, error) {
	r, err := m.observe(ctx, q, 0)
	if errors.Is(err, errInvalidHistory) {
		r.State = "invalid-history"
		r.Message = err.Error() + ". Save this report and the Job logs for Tekton Results support."
		r.Indexes, r.Builds = []IndexStatus{}, []Build{}
		return r, nil
	}
	if err == nil && r.State == "interrupted" {
		if _, refusal := m.plan(ctx, q, r); refusal != nil {
			r.Message, r.Next = refusal.Error(), "results-admin status"
			if errors.Is(refusal, errIndexMismatch) {
				r.Next = ""
			}
		}
	}
	return r, err
}

func (m migrationSet) observe(ctx context.Context, q Queryer, self int) (Report, error) {
	var r Report
	latest, err := m.latest()
	if err != nil {
		return r, err
	}
	r.Latest = latest
	key, err := lockKey(ctx, q)
	if err != nil {
		return r, err
	}
	// The catalog and lock manager have different snapshot semantics. Retry
	// if history changes while reading activity. Repair always checks under lock.
	for range 3 {
		s, err := ReadStatus(ctx, q)
		r.Status = s
		if err != nil {
			return r, err
		}
		legacy := false
		if !s.Initialized {
			legacy, err = hasResultsTables(ctx, q)
			if err != nil {
				return r, err
			}
		}
		if err := r.catalog(ctx, q, m); err != nil {
			return r, err
		}
		r.Runner, err = holder(ctx, q, key)
		if err != nil {
			return r, err
		}
		if r.Runner != nil && r.Runner.PID == self {
			r.Runner = nil
		}
		after, err := ReadStatus(ctx, q)
		if err != nil {
			r.Status = after
			return r, err
		}
		if after != s {
			continue
		}
		r.advise(legacy)
		if r.Runner == nil && r.Initialized && !r.Dirty && r.State != "ahead" {
			if err := r.adviseIndexes(ctx, q, m.indexes); err != nil {
				return r, err
			}
		}
		return r, nil
	}
	return r, errors.New("migration state changed during inspection, retry results-admin status")
}

// Check declared indexes independently of history. Never reconstruct a
// definition while a migration holds the lock and may be waiting on DDL.
func (r *Report) adviseIndexes(ctx context.Context, q Queryer, specs []indexSpec) error {
	r.IndexesReady = true
	var next string
	for _, spec := range specs {
		n := slices.IndexFunc(r.Indexes, func(i IndexStatus) bool { return i.Table == spec.table && i.Name == spec.name })
		if n < 0 {
			return fmt.Errorf("catalog omitted managed index %q", spec.name)
		}
		idx := &r.Indexes[n]
		if idx.State == "building" {
			r.IndexesReady = false
			continue
		}
		inspect := spec.inspect
		if spec.version > r.Version {
			r.IndexesReady = false
			inspect = spec.lookup
		}
		found, err := inspect(ctx, q)
		if errors.Is(err, errIndexMismatch) {
			r.IndexesReady = false
			r.Next = ""
			idx.State = "mismatched"
			r.Message += " " + err.Error() + "."
			continue
		}
		if err != nil {
			return err
		}
		if spec.version > r.Version || found.valid {
			continue
		}
		r.IndexesReady = false
		if len(r.Builds) == 0 {
			idx.Next = "results-admin repair --index " + spec.name
			if next == "" {
				next = idx.Next
			}
		}
		r.Message += fmt.Sprintf(" Index %q is %s.", idx.Name, idx.State)
	}
	for _, idx := range r.Indexes {
		if idx.State == "invalid" && !slices.ContainsFunc(specs, func(s indexSpec) bool { return s.name == idx.Name && s.table == idx.Table }) {
			r.Message += fmt.Sprintf(" Index %q is invalid and outside managed index repair. Contact its creator or Tekton Results support.", idx.Name)
		}
	}
	if len(r.Builds) > 0 {
		r.Next = "results-admin status"
		r.Message += " An index build is running. Check progress again."
	} else if next != "" && r.Next != "" {
		r.Next = next
	}
	return nil
}
