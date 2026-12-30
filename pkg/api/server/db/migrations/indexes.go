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
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Only standalone, non-unique concurrent builds can be replayed independently.
// The suffix is PostgreSQL's canonical USING clause, including any predicate.
type indexSpec struct {
	version                      int
	name, table, definition, sql string
}

var (
	indexStatement = regexp.MustCompile(`^CREATE INDEX CONCURRENTLY IF NOT EXISTS ([a-z_][a-z0-9_]{0,62}) ON ([a-z_][a-z0-9_]{0,62}) (USING (?:btree|gin) [a-zA-Z0-9_ (),]+);$`)
	concurrentWord = regexp.MustCompile(`(?i)\bCONCURRENTLY\b`)
	tableStatement = regexp.MustCompile(`(?im)(?:^|;)\s*CREATE\s+(?:UNLOGGED\s+)?TABLE\s+IF\s+NOT\s+EXISTS\s+([a-z_][a-z_0-9]*)\s*\(`)
)

// Read declarations from the same immutable files the driver executes.
// A concurrent migration outside the supported convention must never be
// silently omitted. Whitespace folding is safe only for this restricted
// syntax, which excludes quoted identifiers, literals and inline comments.
func loadSet(source fs.FS) migrationSet {
	m := migrationSet{source: source}
	paths, err := fs.Glob(source, "*.up.sql")
	if err != nil {
		m.err = err
		return m
	}
	for _, path := range paths {
		body, err := fs.ReadFile(source, path)
		if err != nil {
			m.err = err
			return m
		}
		version, _, _ := strings.Cut(path, "_")
		v, err := strconv.Atoi(version)
		if err != nil || v < 1 {
			m.err = fmt.Errorf("invalid migration filename %s", path)
			return m
		}
		if err := m.describe(v, string(body)); err != nil {
			m.err = fmt.Errorf("%s: %w", path, err)
			return m
		}
	}
	slices.SortFunc(m.indexes, func(a, b indexSpec) int { return a.version - b.version })
	return m
}

func (m *migrationSet) describe(version int, body string) error {
	stmt := strings.TrimSpace(body)
	for strings.HasPrefix(stmt, "--") {
		_, rest, _ := strings.Cut(stmt, "\n")
		stmt = strings.TrimSpace(rest)
	}
	for _, match := range tableStatement.FindAllStringSubmatch(stmt, -1) {
		m.tables = append(m.tables, strings.ToLower(match[1]))
	}
	if !concurrentWord.MatchString(stmt) {
		return nil
	}
	match := indexStatement.FindStringSubmatch(strings.Join(strings.Fields(stmt), " "))
	if match == nil {
		return errors.New("expected one CREATE INDEX CONCURRENTLY IF NOT EXISTS <name> ON <table> USING ...; in canonical form")
	}
	if !strings.HasPrefix(match[1], "tekton_results_") {
		return fmt.Errorf("managed index %q must use the tekton_results_ prefix", match[1])
	}
	for _, spec := range m.indexes {
		if spec.name == match[1] {
			return fmt.Errorf("duplicate concurrent index %q", spec.name)
		}
	}
	m.indexes = append(m.indexes, indexSpec{version: version, name: match[1], table: match[2], definition: match[3], sql: stmt})
	return nil
}

var errIndexMismatch = errors.New("index definition mismatch")

// A missing table must not cause unqualified CREATE INDEX to resolve
// against a different schema further down the search path.
func (s indexSpec) checkTable(ctx context.Context, q Queryer) error {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM pg_class t JOIN pg_namespace n ON n.oid=t.relnamespace
 WHERE n.nspname=current_schema() AND t.relname=$1 AND t.relkind='r'
 AND pg_table_is_visible(t.oid))`, s.table).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: table %q is unavailable in the current schema, contact Tekton Results support", errIndexMismatch, s.table)
	}
	return nil
}

type indexInspection struct {
	qualified string
	valid     bool
}

// inspect returns a zero value for an absent index. A name collision with
// another object, even a valid index on the wrong table, is never repairable.
func (s indexSpec) inspect(ctx context.Context, q Queryer) (indexInspection, error) {
	i, err := s.lookup(ctx, q)
	if err == nil && i.qualified == "" {
		err = s.checkTable(ctx, q)
	}
	return i, err
}

// A pending migration may not have created its table yet. We can still
// identify an existing object that would collide with the proposed name.
func (s indexSpec) lookup(ctx context.Context, q Queryer) (indexInspection, error) {
	var schema string
	var matches, valid bool
	err := q.QueryRowContext(ctx, `SELECT n.nspname,
 coalesce(i.relkind='i' AND t.relname=$2 AND t.relnamespace=n.oid
 AND NOT (x.indisunique OR x.indisprimary OR x.indisexclusion)
 AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conindid=i.oid)
 AND pg_get_indexdef(i.oid)=format('CREATE INDEX %I ON %I.%I %s',i.relname,n.nspname,t.relname,$3::text),false),
 coalesce(x.indisvalid AND x.indisready AND x.indislive,false)
 FROM pg_class i JOIN pg_namespace n ON n.oid=i.relnamespace
 LEFT JOIN pg_index x ON x.indexrelid=i.oid
 LEFT JOIN pg_class t ON t.oid=x.indrelid
 WHERE n.nspname=current_schema() AND i.relname=$1`, s.name, s.table, s.definition).Scan(&schema, &matches, &valid)
	if errors.Is(err, sql.ErrNoRows) {
		return indexInspection{}, nil
	}
	if err != nil {
		return indexInspection{}, fmt.Errorf("inspect index %q: %w", s.name, err)
	}
	if !matches {
		return indexInspection{}, fmt.Errorf("%w: index %q does not match migration %d, retain the Job logs and contact Tekton Results support", errIndexMismatch, s.name, s.version)
	}
	return indexInspection{qualified: pgx.Identifier{schema, s.name}.Sanitize(), valid: valid}, nil
}

func (s indexSpec) verify(ctx context.Context, q Queryer) error {
	i, err := s.inspect(ctx, q)
	if err != nil {
		return err
	}
	if !i.valid {
		return fmt.Errorf("index %q is missing or invalid after migration %d, run results-admin status", s.name, s.version)
	}
	return nil
}

// Concurrent CREATE and DROP may wait for transactions throughout a build.
// Run SET separately because concurrent DDL cannot share a transaction.
const unlimitedIndexWait = "SET lock_timeout = 0"

// Tag only the two cancellable statements. PostgreSQL can truncate the
// query in pg_stat_activity, so keep the identity at the beginning.
func (s indexSpec) repairTag() string {
	return "/* results-admin repair --index " + s.name + " */ "
}

// RepairIndex rebuilds one applied concurrent index without changing history.
func RepairIndex(ctx context.Context, dsn string, o Options, name string, dryRun bool) (string, error) {
	return embedded.repairIndex(ctx, dsn, o, name, dryRun)
}

func (m migrationSet) repairIndex(ctx context.Context, dsn string, o Options, name string, dryRun bool) (string, error) {
	n := slices.IndexFunc(m.indexes, func(s indexSpec) bool { return s.name == name })
	if n < 0 {
		return "", fmt.Errorf("unknown managed index %q, run results-admin status", name)
	}
	spec := m.indexes[n]
	db, err := Connect(ctx, dsn, o)
	if err != nil {
		return "", err
	}
	defer db.Close() //nolint:errcheck // private pool releases session lock on close
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close() //nolint:errcheck // returned to private pool
	var q Queryer = conn
	var pid int
	if dryRun {
		tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return "", err
		}
		defer tx.Rollback() //nolint:errcheck // read-only
		q = tx
	} else {
		key, err := lockKey(ctx, conn)
		if err != nil {
			return "", err
		}
		pid, err = configureRunner(ctx, conn, o.Release)
		if err != nil {
			return "", err
		}
		if err := acquire(ctx, conn, db, key, o.LockTimeout, true); err != nil {
			return "", err
		}
	}
	r, err := m.observe(ctx, q, pid)
	if err != nil {
		return "", err
	}
	switch {
	case r.Runner != nil || len(r.Builds) > 0:
		return "", errors.New("a migration or index build is running, run results-admin status")
	case r.Dirty:
		return "", errors.New("migration history is dirty, run results-admin status before index repair")
	case !r.Initialized || r.Version < spec.version || uint(r.Version) > r.Latest:
		return "", errors.New("index repair requires an applied migration and a compatible release, run results-admin status")
	}
	i, err := spec.inspect(ctx, q)
	if err != nil {
		return "", err
	}
	if i.valid {
		return "", fmt.Errorf("index %q is already valid", name)
	}
	if dryRun {
		var drop string
		if i.qualified != "" {
			drop = "Would drop invalid index " + i.qualified + ".\n"
		}
		return drop + "Would create and verify index " + name + " without changing migration history.", nil
	}
	if _, err := conn.ExecContext(ctx, unlimitedIndexWait); err != nil {
		return "", err
	}
	if i.qualified != "" {
		if _, err := conn.ExecContext(ctx, spec.repairTag()+"DROP INDEX CONCURRENTLY "+i.qualified); err != nil {
			return "", fmt.Errorf("drop invalid index %s: %w", name, err)
		}
	}
	if _, err := conn.ExecContext(ctx, spec.repairTag()+spec.sql); err != nil {
		return "", fmt.Errorf("rebuild index %s: %w", name, err)
	}
	if err := spec.verify(ctx, conn); err != nil {
		return "", err
	}
	return "Repaired index " + name + ". Run results-admin status.", nil
}
