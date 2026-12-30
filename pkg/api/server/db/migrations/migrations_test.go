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
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
)

var fileName = regexp.MustCompile(`^(\d+)_([a-z0-9_]+)\.(up|down)\.sql$`)

// TestEmbeddedMigrations enforces the layout golang-migrate relies on: every
// version has exactly one up and one down file and versions are contiguous
// from 1.
func TestEmbeddedMigrations(t *testing.T) {
	if embedded.err != nil {
		t.Fatal(embedded.err)
	}
	entries, err := files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	type pair struct{ name, up, down string }
	versions := map[uint64]*pair{}
	var highest uint64
	for _, e := range entries {
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil {
			t.Errorf("%s: name must match %s", e.Name(), fileName)
			continue
		}
		v, err := strconv.ParseUint(m[1], 10, 32)
		if err != nil || v == 0 {
			t.Errorf("%s: version must be a positive integer", e.Name())
			continue
		}
		p := versions[v]
		if p == nil {
			p = &pair{name: m[2]}
			versions[v] = p
		}
		if p.name != m[2] {
			t.Errorf("version %d has files with different names: %q and %q", v, p.name, m[2])
		}
		body, err := files.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(body)) == "" {
			t.Errorf("%s: empty migration", e.Name())
		}
		if m[3] == "up" {
			p.up = e.Name()
		} else {
			p.down = e.Name()
		}
		highest = max(highest, v)
	}
	for v := uint64(1); v <= highest; v++ {
		p := versions[v]
		switch {
		case p == nil:
			t.Errorf("version %d: missing migration (versions must be contiguous)", v)
		case p.up == "":
			t.Errorf("version %d: missing up migration", v)
		case p.down == "":
			t.Errorf("version %d: missing down migration", v)
		}
	}
	if len(versions) != int(highest) {
		t.Errorf("duplicate versions with different zero padding")
	}

	latest, err := Latest()
	if err != nil {
		t.Fatal(err)
	}
	if uint64(latest) != highest {
		t.Errorf("Latest() = %d, want %d", latest, highest)
	}
	if RequiredSchemaVersion < 1 || RequiredSchemaVersion > latest {
		t.Errorf("RequiredSchemaVersion = %d, must be between 1 and the latest migration %d", RequiredSchemaVersion, latest)
	}
}

func TestEffective(t *testing.T) {
	for _, tc := range []struct {
		s    Status
		want uint
	}{
		{Status{}, 0},
		{Status{Initialized: true, Version: -1}, 0},
		{Status{Initialized: true, Version: 1}, 1},
		{Status{Initialized: true, Version: 1, Dirty: true}, 0},
		{Status{Initialized: true, Version: 5}, 5},
		{Status{Initialized: true, Version: 5, Dirty: true}, 4},
	} {
		if got := tc.s.Effective(); got != tc.want {
			t.Errorf("%+v.Effective() = %d, want %d", tc.s, got, tc.want)
		}
	}
}

func TestCompatible(t *testing.T) {
	for _, tc := range []struct {
		name     string
		s        Status
		required uint
		wantErr  string
	}{
		{"equal", Status{Initialized: true, Version: 3}, 3, ""},
		{"newer schema", Status{Initialized: true, Version: 7}, 3, ""},
		{"older schema", Status{Initialized: true, Version: 2}, 3, "older than the required version 3"},
		{"dirty above required", Status{Initialized: true, Version: 4, Dirty: true}, 3, ""},
		{"dirty at required", Status{Initialized: true, Version: 3, Dirty: true}, 3, "is dirty"},
		{"dirty below required", Status{Initialized: true, Version: 2, Dirty: true}, 3, "is dirty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := compatible(tc.s, tc.required)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestRequiredVersion(t *testing.T) {
	for _, tc := range []struct {
		override, want uint
		warn           bool
	}{
		{0, RequiredSchemaVersion, false},
		{RequiredSchemaVersion, RequiredSchemaVersion, false},
		{42, 42, true},
	} {
		var warnings []string
		warnf := func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
		if got := RequiredVersion(tc.override, warnf); got != tc.want {
			t.Errorf("RequiredVersion(%d) = %d, want %d", tc.override, got, tc.want)
		}
		if warned := len(warnings) > 0; warned != tc.warn {
			t.Errorf("RequiredVersion(%d) warnings = %q, want warning %t", tc.override, warnings, tc.warn)
		}
	}
}

func TestNotReachable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{fmt.Errorf("wrapped: %w", &net.DNSError{Err: "no such host", IsNotFound: true}), true},
		{io.ErrUnexpectedEOF, true},
		{&pgconn.PgError{Code: pgerrcode.CannotConnectNow}, true},
		{&pgconn.PgError{Code: pgerrcode.TooManyConnections}, true},
		{&pgconn.PgError{Code: pgerrcode.InvalidPassword}, false},
		{&pgconn.PgError{Code: pgerrcode.InvalidCatalogName}, false},
		{errors.New("tls: failed to verify certificate"), false},
	} {
		if got := notReachable(tc.err); got != tc.want {
			t.Errorf("notReachable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestConnectWaitsForUnreachableDatabase(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().(*net.TCPAddr)
	l.Close() // nothing listens on the port any more

	var attempts int
	o := Options{
		ConnectTimeout: time.Second,
		WaitTimeout:    1500 * time.Millisecond,
		Logf:           func(string, ...any) { attempts++ },
	}
	dsn := fmt.Sprintf("host=127.0.0.1 port=%d user=u password=p dbname=d sslmode=disable", addr.Port)
	start := time.Now()
	_, err = Connect(context.Background(), dsn, o)
	if err == nil || !strings.Contains(err.Error(), "still not reachable after 1.5s") {
		t.Fatalf("Connect() error = %v, want timeout", err)
	}
	if elapsed := time.Since(start); elapsed < o.WaitTimeout {
		t.Errorf("Connect() returned after %s, want at least %s", elapsed, o.WaitTimeout)
	}
	if attempts == 0 {
		t.Error("Connect() did not report any retry")
	}

	o.WaitTimeout = 0
	if _, err := Connect(context.Background(), dsn, o); err == nil || strings.Contains(err.Error(), "still not reachable") {
		t.Errorf("Connect() without wait error = %v, want the connection error", err)
	}
}

func TestConnectReloadsSettings(t *testing.T) {
	// A server that rejects every startup message: reachable, but the login
	// fails, so Connect must stop retrying once it uses this address.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 8192)
			_, _ = c.Read(buf)
			msg := "SFATAL\x00C28P01\x00Mpassword authentication failed\x00\x00"
			b := []byte{'E', 0, 0, 0, 0}
			n := len(msg) + 4
			b[1], b[2], b[3], b[4] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)
			_, _ = c.Write(append(b, msg...))
			c.Close()
		}
	}()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := closed.Addr().(*net.TCPAddr).Port
	closed.Close()

	dsnFor := func(port int) string {
		return fmt.Sprintf("host=127.0.0.1 port=%d user=u password=p dbname=d sslmode=disable", port)
	}
	var reloads int
	var logs []string
	o := Options{
		ConnectTimeout: time.Second,
		WaitTimeout:    time.Minute,
		Logf:           func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
		Reload: func() (string, error) {
			reloads++
			return dsnFor(l.Addr().(*net.TCPAddr).Port), nil
		},
	}
	_, err = Connect(context.Background(), dsnFor(closedPort), o)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgerrcode.InvalidPassword {
		t.Fatalf("Connect() error = %v, want the login failure from the reloaded address", err)
	}
	if reloads != 1 {
		t.Errorf("Reload called %d times, want 1", reloads)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "database settings changed") {
		t.Errorf("logs = %q, want a settings change message", logs)
	}
}

var (
	sqlComment = regexp.MustCompile(`--[^\n]*`)
	sqlSpace   = regexp.MustCompile(`\s+`)
	// base matches the tables that releases without the migration know about,
	// optionally schema-qualified or quoted. The word boundary sits before the
	// closing quote: after it there is none, because a quote and the following
	// space are both non-word characters, and `ALTER TABLE "results" ...` would
	// slip past every rule below.
	// Any schema may qualify the name: installations can use a schema other
	// than public.
	base = `(?:(?:"[^"]*"|\w+)\.)?"?(?:results|records)\b"?`

	createIndexOnBase    = regexp.MustCompile(`(?i)^CREATE (UNIQUE )?INDEX (CONCURRENTLY )?(IF NOT EXISTS )?\S+ ON (?:ONLY )?` + base)
	createTriggerOnBase  = regexp.MustCompile(`(?i)^CREATE (?:OR REPLACE )?(?:CONSTRAINT )?TRIGGER .* ON ` + base)
	alterBase            = regexp.MustCompile(`(?i)^ALTER TABLE (?:IF EXISTS )?(?:ONLY )?` + base + ` (.*)$`)
	addColumnIfNotExists = regexp.MustCompile(`(?i)^ADD (?:COLUMN )?IF NOT EXISTS \S+ (.*)$`)
	notNull              = regexp.MustCompile(`(?i)\bNOT NULL\b`)
	hasDefault           = regexp.MustCompile(`(?i)\bDEFAULT\b`)
	nullDefault          = regexp.MustCompile(`(?i)\bDEFAULT\s*\(?\s*NULL\b`)
	dropOrRenameBase     = regexp.MustCompile(`(?i)^(?:DROP TABLE (?:IF EXISTS )?` + base + `|ALTER TABLE .*` + base + ` RENAME\b)`)
	referencesBase       = regexp.MustCompile(`(?i)\bREFERENCES ` + base + `(?: ?\([^)]*\))?((?: (?:MATCH \w+|ON (?:UPDATE|DELETE) (?:CASCADE|SET NULL|SET DEFAULT|RESTRICT|NO ACTION)))*)`)
	onDeleteSafe         = regexp.MustCompile(`(?i)ON DELETE (?:CASCADE|SET NULL)`)
	createTable          = regexp.MustCompile(`(?i)^CREATE (?:UNLOGGED )?TABLE (IF NOT EXISTS )?`)
	createIndex          = regexp.MustCompile(`(?i)^CREATE (?:UNIQUE )?INDEX (CONCURRENTLY )?(IF NOT EXISTS )?`)
	alterTable           = regexp.MustCompile(`(?i)^ALTER TABLE (?:IF EXISTS )?(?:ONLY )?(?:"[^"]*"|[^\s"])+ (.*)$`)
	addColumn            = regexp.MustCompile(`(?i)^ADD (?:COLUMN )?(IF NOT EXISTS )?(\w+)`)
	concurrently         = regexp.MustCompile(`(?i)\bCONCURRENTLY\b`)
	setLocalLockTimeout  = regexp.MustCompile(`(?i)^SET LOCAL lock_timeout (?:=|TO) '(\d+)\s*(us|ms|s|min|h|d)'$`)
	// columnConstraint matches inline constraints that rows written by an
	// earlier release, which leaves the new column at its default, can
	// violate. Quoted literals are removed before matching.
	columnConstraint = regexp.MustCompile(`(?i)\b(?:CHECK|UNIQUE|PRIMARY KEY|REFERENCES|EXCLUDE|CONSTRAINT)\b`)
	sqlLiteral       = regexp.MustCompile(`'(?:[^']|'')*'`)
)

// statements splits a migration into statements, ignoring comments. The
// splitter is naive: a migration whose body contains a semicolon inside a
// string or a dollar-quoted block cannot be linted this way, and the
// PostgreSQL tests are the authority in any case.
func statements(sql string) []string {
	sql = sqlComment.ReplaceAllString(sql, "")
	var stmts []string
	for _, s := range strings.Split(sql, ";") {
		if s = strings.TrimSpace(sqlSpace.ReplaceAllString(s, " ")); s != "" {
			stmts = append(stmts, s)
		}
	}
	return stmts
}

// alterActions splits the actions of an ALTER TABLE statement, such as
// "ADD COLUMN a int, DROP COLUMN b", at the commas that separate them, and
// not at commas inside parentheses or quotes, as in "numeric(10,2)" or
// "DEFAULT 'a,b'". Each action must be checked: the part after the first one
// is not a column definition.
func alterActions(s string) []string {
	var actions []string
	depth, start := 0, 0
	var quote rune
	for i, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '(':
			depth++
		case r == ')':
			depth--
		case r == ',' && depth == 0:
			actions = append(actions, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
	}
	return append(actions, strings.TrimSpace(s[start:]))
}

// hasConcurrently reports whether a migration builds an index CONCURRENTLY,
// ignoring comments, which may mention the word to explain a migration.
func hasConcurrently(sql string) bool {
	return concurrently.MatchString(strings.Join(statements(sql), ";"))
}

// lintLockPolicy checks that an up migration says how long it may block other
// sessions, which the runner's connection does not decide for it:
//
//   - A CREATE INDEX CONCURRENTLY build must wait for concurrent transactions
//     without a bound, or it aborts after hours of work and leaves an INVALID
//     index behind. It cannot set lock_timeout itself, because PostgreSQL
//     rejects CONCURRENTLY in the implicit transaction that a file with more
//     than one statement forms (SQLSTATE 25001). It therefore stands alone and
//     inherits the connection setting.
//   - Ordinary DDL takes ACCESS EXCLUSIVE and must give up quickly instead of
//     queueing every query on the table behind itself, so it opens with
//     SET LOCAL lock_timeout, which applies to the rest of the file.
//
// TestLockGuardIsEffective proves the mechanism against a real PostgreSQL;
// this check only keeps the declaration from being forgotten.
func lintLockPolicy(sql string) []string {
	stmts := statements(sql)
	if len(stmts) == 0 {
		return []string{"empty migration"}
	}
	if hasConcurrently(sql) {
		if len(stmts) != 1 {
			return []string{fmt.Sprintf("CONCURRENTLY must be the only statement in its migration, found %d", len(stmts))}
		}
		return nil
	}
	m := setLocalLockTimeout.FindStringSubmatch(stmts[0])
	if m == nil {
		return []string{"a migration that is not a single CONCURRENTLY statement must begin with SET LOCAL lock_timeout = '<duration>', found: " + stmts[0]}
	}
	// 0 disables the timeout, and a long one lets the DDL queue all traffic
	// on the table for that long.
	n, err := strconv.ParseInt(m[1], 10, 64)
	unit := map[string]time.Duration{"us": time.Microsecond, "ms": time.Millisecond, "s": time.Second, "min": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[strings.ToLower(m[2])]
	if d := time.Duration(n) * unit; err != nil || n > int64(maxLockTimeout/unit) || d <= 0 || d > maxLockTimeout {
		return []string{fmt.Sprintf("lock_timeout must be more than 0 and at most %s, found: %s", maxLockTimeout, stmts[0])}
	}
	return nil
}

// maxLockTimeout is the longest lock wait an ordinary migration may declare;
// README.md prescribes it.
const maxLockTimeout = 30 * time.Second

// lintMigration checks an up migration against the additive rules in
// README.md ("Adding a migration"): nothing an earlier
// release's writers or retention agent could violate is added to results or
// records, foreign keys to those tables cascade deletes, every statement is
// idempotent, and CONCURRENTLY statements are alone in their file.
func lintMigration(sql string) []string {
	var problems []string
	bad := func(stmt, format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...)+": "+stmt)
	}
	sql = sqlComment.ReplaceAllString(sql, "")
	stmts := statements(sql)
	if hasConcurrently(sql) && len(stmts) != 1 {
		problems = append(problems, fmt.Sprintf("CONCURRENTLY must be the only statement in its migration, found %d", len(stmts)))
	}
	for _, stmt := range stmts {
		short := stmt
		if len(short) > 80 {
			short = short[:77] + "..."
		}
		if m := createIndexOnBase.FindStringSubmatch(stmt); m != nil {
			if m[1] != "" {
				bad(short, "unique index on a baseline table")
			}
			if m[2] == "" {
				bad(short, "index on a baseline table must be created CONCURRENTLY")
			}
		}
		if createTriggerOnBase.MatchString(stmt) {
			bad(short, "trigger on a baseline table")
		}
		if dropOrRenameBase.MatchString(stmt) {
			bad(short, "baseline table dropped or renamed")
		}
		if m := alterBase.FindStringSubmatch(stmt); m != nil {
			for _, action := range alterActions(m[1]) {
				switch col := addColumnIfNotExists.FindStringSubmatch(action); {
				case col == nil:
					bad(short, "only ADD COLUMN IF NOT EXISTS is allowed on a baseline table")
				case notNull.MatchString(col[1]) && (!hasDefault.MatchString(col[1]) || nullDefault.MatchString(col[1])):
					bad(short, "NOT NULL column without DEFAULT on a baseline table")
				case columnConstraint.MatchString(sqlLiteral.ReplaceAllString(col[1], "''")):
					bad(short, "constraint on a new column of a baseline table")
				}
			}
		}
		for _, m := range referencesBase.FindAllStringSubmatch(stmt, -1) {
			if !onDeleteSafe.MatchString(m[1]) {
				bad(short, "foreign key to a baseline table must be ON DELETE CASCADE or SET NULL")
			}
		}
		if m := createTable.FindStringSubmatch(stmt); m != nil && m[1] == "" {
			bad(short, "CREATE TABLE without IF NOT EXISTS")
		}
		if m := createIndex.FindStringSubmatch(stmt); m != nil && m[2] == "" {
			bad(short, "CREATE INDEX without IF NOT EXISTS")
		}
		if m := alterTable.FindStringSubmatch(stmt); m != nil {
			for _, action := range alterActions(m[1]) {
				if a := addColumn.FindStringSubmatch(action); a != nil && a[1] == "" && !strings.EqualFold(a[2], "CONSTRAINT") {
					bad(short, "ADD COLUMN without IF NOT EXISTS")
				}
			}
		}
	}
	return problems
}

// TestLintMigration checks the linter against the rules it must enforce and
// against statements it must accept.
func TestLintMigration(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		want string // substring of a problem, or "" for no problem
	}{
		{"CREATE TABLE IF NOT EXISTS labels (k text NOT NULL)", ""},
		{"CREATE TABLE labels (k text)", "without IF NOT EXISTS"},
		{"CREATE INDEX CONCURRENTLY IF NOT EXISTS results_by_time ON results (created_time)", ""},
		{"CREATE INDEX CONCURRENTLY results_by_time ON results (created_time)", "without IF NOT EXISTS"},
		{"CREATE INDEX IF NOT EXISTS results_by_time ON results (created_time)", "must be created CONCURRENTLY"},
		{"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS u ON public.records (parent, name)", "unique index on a baseline table"},
		{"CREATE INDEX IF NOT EXISTS l ON labels (k)", ""},
		{"CREATE INDEX CONCURRENTLY IF NOT EXISTS a ON labels (k); CREATE INDEX CONCURRENTLY IF NOT EXISTS b ON labels (v)", "only statement"},
		{"CREATE TRIGGER t AFTER INSERT ON records FOR EACH ROW EXECUTE FUNCTION f()", "trigger on a baseline table"},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS metadata jsonb", ""},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS kind text NOT NULL DEFAULT ''", ""},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS kind text NOT NULL", "NOT NULL column without DEFAULT"},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS gate text NOT NULL DEFAULT NULL", "NOT NULL column without DEFAULT"},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS gate text NOT NULL DEFAULT NULL::text", "NOT NULL column without DEFAULT"},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS gate text DEFAULT NULL", ""},
		{"ALTER TABLE results ADD COLUMN metadata jsonb", "only ADD COLUMN IF NOT EXISTS"},
		{"ALTER TABLE records ADD CONSTRAINT c CHECK (etag <> '')", "only ADD COLUMN IF NOT EXISTS"},
		{"ALTER TABLE records ALTER COLUMN etag SET NOT NULL", "only ADD COLUMN IF NOT EXISTS"},
		{"ALTER TABLE records DROP COLUMN etag", "only ADD COLUMN IF NOT EXISTS"},
		// Every action of a multi-action ALTER TABLE is checked, not only the
		// first; commas inside a type or a default do not separate actions.
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS x text, DROP COLUMN etag", "only ADD COLUMN IF NOT EXISTS"},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS x text, ADD COLUMN IF NOT EXISTS y int NOT NULL", "NOT NULL column without DEFAULT"},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS x numeric(10,2), ADD COLUMN IF NOT EXISTS y text NOT NULL DEFAULT 'a,b'", ""},
		{"ALTER TABLE labels ADD COLUMN IF NOT EXISTS a int, ADD COLUMN b int", "ADD COLUMN without IF NOT EXISTS"},
		// Inline constraints on a new baseline column can reject rows that
		// earlier releases write with the column at its default.
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS gate boolean CHECK (gate IS TRUE)", "constraint on a new column"},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS k text NOT NULL DEFAULT 'a' UNIQUE", "constraint on a new column"},
		{"ALTER TABLE records ADD COLUMN IF NOT EXISTS l text REFERENCES labels (k)", "constraint on a new column"},
		{"ALTER TABLE records ADD COLUMN IF NOT EXISTS l text CONSTRAINT c NOT NULL DEFAULT ''", "constraint on a new column"},
		{"ALTER TABLE results ADD COLUMN IF NOT EXISTS k text NOT NULL DEFAULT 'unique check'", ""},
		{"ALTER TABLE labels ADD COLUMN IF NOT EXISTS k text UNIQUE", ""},
		// Quoting a baseline table must not get a statement past the rules.
		{`ALTER TABLE "results" ALTER COLUMN name SET NOT NULL`, "only ADD COLUMN IF NOT EXISTS"},
		{`ALTER TABLE "public"."records" DROP COLUMN etag`, "only ADD COLUMN IF NOT EXISTS"},
		{`ALTER TABLE public."records" DROP COLUMN etag`, "only ADD COLUMN IF NOT EXISTS"},
		// So must qualifying it with a schema other than public.
		{"ALTER TABLE tenant.results DROP COLUMN etag", "only ADD COLUMN IF NOT EXISTS"},
		{`ALTER TABLE "Tenant A".records DROP COLUMN etag`, "only ADD COLUMN IF NOT EXISTS"},
		{"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS u ON tenant.records (parent, name)", "unique index on a baseline table"},
		{"DROP TABLE IF EXISTS tenant.results", "dropped or renamed"},
		{"CREATE TABLE IF NOT EXISTS labels (parent text, result_id text, FOREIGN KEY (parent, result_id) REFERENCES tenant.results (parent, id))", "ON DELETE CASCADE"},
		{`ALTER TABLE "results" ADD COLUMN IF NOT EXISTS metadata jsonb`, ""},
		{`CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS u ON "records" (parent, name)`, "unique index on a baseline table"},
		{`DROP TABLE IF EXISTS "results"`, "dropped or renamed"},
		// Tables whose names merely start with a baseline name are not baseline
		// tables, quoted or not.
		{"ALTER TABLE results_archive ADD COLUMN IF NOT EXISTS x int NOT NULL", ""},
		{`ALTER TABLE "records_v2" DROP COLUMN etag`, ""},
		{"ALTER TABLE results RENAME TO results_old", "dropped or renamed"},
		{"DROP TABLE IF EXISTS records", "dropped or renamed"},
		{"CREATE TABLE IF NOT EXISTS labels (parent text, result_id text, FOREIGN KEY (parent, result_id) REFERENCES results (parent, id) ON UPDATE CASCADE ON DELETE CASCADE)", ""},
		{"CREATE TABLE IF NOT EXISTS labels (parent text, result_id text, FOREIGN KEY (parent, result_id) REFERENCES results (parent, id) ON DELETE SET NULL)", ""},
		{"CREATE TABLE IF NOT EXISTS labels (parent text, result_id text, FOREIGN KEY (parent, result_id) REFERENCES results (parent, id))", "ON DELETE CASCADE"},
		{"CREATE TABLE IF NOT EXISTS labels (parent text, result_id text, FOREIGN KEY (parent, result_id) REFERENCES results (parent, id) ON DELETE RESTRICT)", "ON DELETE CASCADE"},
		{"ALTER TABLE labels ADD CONSTRAINT fk FOREIGN KEY (parent, result_id) REFERENCES records (parent, result_id) NOT VALID", "ON DELETE CASCADE"},
		{"ALTER TABLE labels ADD CONSTRAINT fk FOREIGN KEY (k) REFERENCES label_keys (k) NOT VALID", ""},
		{"-- comment mentioning DROP TABLE results\nCREATE TABLE IF NOT EXISTS x (a int)", ""},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			got := lintMigration(tc.sql)
			switch {
			case tc.want == "" && len(got) > 0:
				t.Errorf("unexpected problems: %v", got)
			case tc.want != "" && !strings.Contains(strings.Join(got, "\n"), tc.want):
				t.Errorf("problems %v do not contain %q", got, tc.want)
			}
		})
	}
}

// TestMigrationsAreAdditive lints every embedded up migration after the
// baseline, which creates the tables and is exempt.
func TestMigrationsAreAdditive(t *testing.T) {
	forEachUpMigration(t, func(t *testing.T, name, body string) {
		if name == "001_baseline.up.sql" {
			return
		}
		for _, p := range lintMigration(body) {
			t.Errorf("%s: %s", name, p)
		}
	})
}

// TestMigrationsDeclareLockPolicy covers every up migration, the baseline
// included: it is the one rule a published file can never be fixed for.
func TestMigrationsDeclareLockPolicy(t *testing.T) {
	forEachUpMigration(t, func(t *testing.T, name, body string) {
		for _, p := range lintLockPolicy(body) {
			t.Errorf("%s: %s", name, p)
		}
	})
}

func TestLintLockPolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
		want string // substring of a problem, or "" for no problem
	}{
		{"guarded ddl", "SET LOCAL lock_timeout = '30s';\nALTER TABLE results ADD COLUMN IF NOT EXISTS a jsonb;", ""},
		{"guarded ddl with TO", "SET LOCAL lock_timeout TO '30s';\nCREATE TABLE IF NOT EXISTS t (a int);", ""},
		{"unguarded ddl", "ALTER TABLE results ADD COLUMN IF NOT EXISTS a jsonb;", "must begin with SET LOCAL lock_timeout"},
		{"guard not first", "CREATE TABLE IF NOT EXISTS t (a int);\nSET LOCAL lock_timeout = '30s';", "must begin with SET LOCAL lock_timeout"},
		{"session guard", "SET lock_timeout = '30s';\nCREATE TABLE IF NOT EXISTS t (a int);", "must begin with SET LOCAL lock_timeout"},
		{"lone concurrently", "CREATE INDEX CONCURRENTLY IF NOT EXISTS i ON results (created_time);", ""},
		{"guarded concurrently", "SET LOCAL lock_timeout = '30s';\nCREATE INDEX CONCURRENTLY IF NOT EXISTS i ON results (created_time);", "only statement"},
		{"comment before guard", "-- why\nSET LOCAL lock_timeout = '30s';\nCREATE TABLE IF NOT EXISTS t (a int);", ""},
		{"concurrently in comment, unguarded", "-- not CONCURRENTLY\nALTER TABLE results ADD COLUMN IF NOT EXISTS a jsonb;", "must begin with SET LOCAL lock_timeout"},
		{"concurrently in comment, guarded", "-- unlike CONCURRENTLY builds\nSET LOCAL lock_timeout = '30s';\nCREATE TABLE IF NOT EXISTS t (a int);", ""},
		{"empty", "-- nothing\n", "empty migration"},
		{"zero timeout", "SET LOCAL lock_timeout = '0s';\nCREATE TABLE IF NOT EXISTS t (a int);", "more than 0"},
		{"zero timeout without unit", "SET LOCAL lock_timeout = '0';\nCREATE TABLE IF NOT EXISTS t (a int);", "must begin with SET LOCAL lock_timeout"},
		{"timeout above the limit", "SET LOCAL lock_timeout = '5min';\nCREATE TABLE IF NOT EXISTS t (a int);", "at most 30s"},
		{"huge timeout", "SET LOCAL lock_timeout = '99999999999999d';\nCREATE TABLE IF NOT EXISTS t (a int);", "at most 30s"},
		{"shorter timeout", "SET LOCAL lock_timeout = '10s';\nCREATE TABLE IF NOT EXISTS t (a int);", ""},
		{"timeout in ms", "SET LOCAL lock_timeout = '500 ms';\nCREATE TABLE IF NOT EXISTS t (a int);", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := lintLockPolicy(tc.sql)
			switch {
			case tc.want == "" && len(got) > 0:
				t.Errorf("unexpected problems: %v", got)
			case tc.want != "" && !strings.Contains(strings.Join(got, "\n"), tc.want):
				t.Errorf("problems %v do not contain %q", got, tc.want)
			}
		})
	}
}

func forEachUpMigration(t *testing.T, check func(t *testing.T, name, body string)) {
	t.Helper()
	entries, err := files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil || m[3] != "up" {
			continue
		}
		body, err := files.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		t.Run(e.Name(), func(t *testing.T) { check(t, e.Name(), string(body)) })
	}
}

// TestOpenHidesConnString checks that a connection string that fails to parse
// is not part of the error, which the migration Job logs: pgx redacts the
// password only partly when it contains an escaped quote.
func TestOpenHidesConnString(t *testing.T) {
	_, err := Open(`host=db password='se\' cret`, Options{})
	if err == nil {
		t.Fatal("Open accepted an unterminated quoted password")
	}
	if strings.Contains(err.Error(), "cret") {
		t.Fatalf("error exposes the password: %v", err)
	}
	var pe *pgconn.ParseConfigError
	if !errors.As(err, &pe) {
		t.Fatalf("error %v does not wrap a *pgconn.ParseConfigError", err)
	}
}

func checkRunbook(t *testing.T, r Report) {
	t.Helper()
	doc, err := os.ReadFile("../../../../../docs/database-migrations.md")
	if err != nil {
		t.Fatal(err)
	}
	next := regexp.MustCompile(` --index [a-z_][a-z0-9_]*$`).ReplaceAllString(r.Next, " --index <name>")
	if next == "" {
		next = `""`
	}
	row := regexp.MustCompile("(?m)^\\| `" + regexp.QuoteMeta(r.State) + "` [^\\n]*\\| `" + regexp.QuoteMeta(next) + "` \\|$")
	if !row.Match(doc) {
		t.Errorf("runbook missing state %s and next command %s", r.State, r.Next)
	}
}

func TestMigrationAdvice(t *testing.T) {
	for _, tc := range []struct {
		s            Status
		legacy, held bool
		state, next  string
	}{
		{Status{}, false, false, "uninitialized-empty", "results-admin migrate-up"},
		{Status{}, true, false, "uninitialized-legacy", "results-admin migrate-up"},
		{Status{true, 1, false}, false, false, "clean", "results-admin migrate-up"},
		{Status{true, 2, false}, false, false, "clean", "results-admin check"},
		{Status{true, 3, false}, false, false, "ahead", "results-admin check"},
		{Status{}, false, true, "uninitialized-empty", "results-admin status"},
		{Status{}, true, true, "uninitialized-legacy", "results-admin status"},
		{Status{true, 1, false}, false, true, "clean", "results-admin status"},
		{Status{true, 3, false}, false, true, "ahead", "results-admin status"},
		{Status{true, 2, true}, false, true, "migrating", "results-admin status"},
		{Status{true, 2, true}, false, false, "interrupted", "results-admin repair"},
		{Status{true, 3, true}, false, false, "interrupted", "results-admin status"},
	} {
		r := Report{Status: tc.s, Latest: 2}
		if tc.held {
			r.Runner = &Runner{PID: 42}
		}
		r.advise(tc.legacy)
		checkRunbook(t, r)
		if r.State != tc.state || r.Next != tc.next || r.Message == "" {
			t.Errorf("got %+v, want %s, %s", r, tc.state, tc.next)
		}
	}
}

func TestRunnerDisconnectCheck(t *testing.T) {
	// Simulate a server without kernel support for client disconnect checks.
	invalid := &pgconn.PgError{Code: pgerrcode.InvalidParameterValue}
	denied := &pgconn.PgError{Code: pgerrcode.InsufficientPrivilege}
	for _, tc := range []struct {
		name                       string
		idleErr, intervalErr, want error
	}{
		{"unsupported interval", nil, invalid, nil},
		{"permission denied", nil, denied, denied},
		{"invalid idle timeout", invalid, nil, invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			mock.ExpectQuery("SELECT pg_backend_pid").WillReturnRows(
				sqlmock.NewRows([]string{"pid", "version", "app"}).AddRow(42, 170000, "results-admin/test"))
			idle := mock.ExpectExec("^SET idle_session_timeout = '5min'; SET idle_in_transaction_session_timeout = '5min'$")
			if tc.idleErr != nil {
				idle.WillReturnError(tc.idleErr)
			} else {
				idle.WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectExec("^SET client_connection_check_interval = '10s'$").WillReturnError(tc.intervalErr)
			}
			pid, err := configureRunner(t.Context(), conn, "test")
			if !errors.Is(err, tc.want) || (err == nil && pid != 42) {
				t.Fatalf("got pid %d, error %v, want %v", pid, err, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&pgconn.PgError{Code: pgerrcode.InsufficientPrivilege}, "ownership"},
		{&database.Error{OrigErr: &pgconn.PgError{Code: pgerrcode.DiskFull}}, "storage"},
		{database.Error{OrigErr: &pgconn.PgError{Code: pgerrcode.AdminShutdown}}, "connection"},
		{&pgconn.PgError{Code: pgerrcode.InvalidPassword}, "credentials"},
		{&tls.CertificateVerificationError{Err: errors.New("unknown authority")}, "TLS"},
		{syscall.ECONNRESET, "connection"},
		{database.Error{OrigErr: io.ErrUnexpectedEOF}, "connection"},
	} {
		if got := Diagnostic(fmt.Errorf("database: %w", tc.err)); !strings.Contains(got, tc.want) || strings.Contains(got, "\n") {
			t.Errorf("Diagnostic(%v)=%q, want one line containing %q", tc.err, got, tc.want)
		}
	}
}

func TestConcurrentIndexConvention(t *testing.T) {
	for _, stmt := range []string{
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS records_by_uid ON records USING btree (id);",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS tekton_results_idx ON records (id);",
		"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS tekton_results_idx ON records USING btree (id);",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS tekton_results_idx ON public.records USING btree (id);",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS tekton_results_idx ON records USING btree (id); SELECT 1;",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS tekton_results_idx ON records USING btree (id) WHERE (name = 'a  b');",
	} {
		var m migrationSet
		if err := m.describe(2, stmt); err == nil {
			t.Errorf("accepted %s", stmt)
		}
	}
}
