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

// Package main provides results-admin, which manages the Tekton Results
// database schema.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/tektoncd/results/pkg/api/server/config"
	"github.com/tektoncd/results/pkg/api/server/db/migrations"
)

const usage = `Usage: results-admin [flags] <command> [args]

Manages the Tekton Results database schema. Database settings are read from
the same configuration as the API server (DB_HOST, DB_PORT, DB_NAME, DB_USER,
DB_PASSWORD, DB_SSLMODE, DB_SSLROOTCERT).

Commands:
  status                          Report schema, runner, indexes and next step as JSON.
  check                           Exit non-zero unless the API server and
                                  retention policy agent can start against
                                  the database, applying
                                  DB_SCHEMA_REQUIRED_VERSION_OVERRIDE like
                                  they do.
  migrate-up [--repair-interrupted]
                                  Recover first if requested and interrupted.
                                  Apply all pending migrations. A database
                                  created by a release without versioned
                                  migrations is adopted first if its tables
                                  match the baseline definition.
  repair [--dry-run]              Repair an interrupted migration or preview changes.
  repair --index <name> [--dry-run]
                                  Rebuild one missing or invalid managed index.
  cancel-migration                Cancel an active migration or named index repair.
  migrate-to <version>            Apply migrations up to <version>.

Flags:
`

type exitError struct {
	code int
	err  error
}

func (e exitError) Error() string { return e.err.Error() }

func usageError(format string, args ...any) error {
	return exitError{2, fmt.Errorf(format, args...)}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, func() settings {
		c := config.Get()
		return settings{dsn: dsn(c), release: os.Getenv("RESULTS_RELEASE"), requiredOverride: c.DB_SCHEMA_REQUIRED_VERSION_OVERRIDE}
	})
	if err == nil {
		return
	}
	code := 1
	var e exitError
	if errors.As(err, &e) {
		code = e.code
	}
	if advice := migrations.Diagnostic(err); advice != "" {
		_, _ = fmt.Fprintln(os.Stderr, "results-admin:", advice)
	}
	_, _ = fmt.Fprintln(os.Stderr, "results-admin:", err)
	stop()
	os.Exit(code) //nolint:gocritic // stop already called

}

// settings is the part of the configuration results-admin uses.
type settings struct {
	dsn     string
	release string
	// requiredOverride is DB_SCHEMA_REQUIRED_VERSION_OVERRIDE, which check and
	// status apply like the API server and retention policy agent do.
	requiredOverride uint
}

// run executes a command. get is called only once the arguments are valid,
// so usage errors do not require database configuration.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, get func() settings) error {
	fs := pflag.NewFlagSet("results-admin", pflag.ContinueOnError)
	// Global flags must precede the command.
	fs.SetInterspersed(false)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	var o migrations.Options
	fs.DurationVar(&o.ConnectTimeout, "connect-timeout", 10*time.Second, "timeout for establishing a database connection")
	fs.DurationVar(&o.LockTimeout, "lock-timeout", 30*time.Second, "advisory and metadata lock wait limit (0 allows 30s for advisory locks and unlimited metadata waits). Concurrent index operations always have unlimited lock waits")
	fs.DurationVar(&o.StatementTimeout, "statement-timeout", 0, "timeout for each SQL statement (0 means no timeout)")
	fs.DurationVar(&o.WaitTimeout, "wait-for-database", 0, "keep retrying for this long while the database is not reachable yet, re-reading the configuration before each retry")
	o.Logf = func(format string, args ...any) { _, _ = fmt.Fprintf(stderr, "results-admin: "+format+"\n", args...) }
	// Re-read the mounted configuration while waiting, so that database
	// settings changed after the Job started are picked up. The whole
	// configuration is kept, so that check and status apply the required
	// version override read together with the settings they connected with.
	var current settings
	o.Reload = func() (string, error) {
		current = get()
		return current.dsn, nil
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return nil
		}
		return exitError{2, err}
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return usageError("missing command")
	}
	cmd := fs.Arg(0)
	sub := pflag.NewFlagSet("results-admin "+cmd, pflag.ContinueOnError)
	sub.SetOutput(stderr)
	var dryRun bool
	var index string
	wantArgs := 0
	switch cmd {
	case "status", "check", "cancel-migration":
	case "migrate-up":
		sub.BoolVar(&o.RepairInterrupted, "repair-interrupted", false, "repair an interrupted migration before applying migrations")
	case "repair":
		sub.StringVar(&index, "index", "", "repair one applied concurrent index by name")
		sub.BoolVar(&dryRun, "dry-run", false, "preview repair without changing the database")
	case "migrate-to":
		wantArgs = 1
	default:
		return usageError("unknown command %q", cmd)
	}

	if err := sub.Parse(fs.Args()[1:]); err != nil {
		return exitError{2, err}
	}
	if sub.NArg() != wantArgs {
		return usageError("%s takes %d argument(s), got %d", cmd, wantArgs, sub.NArg())
	}

	if sub.Changed("index") && index == "" {
		return usageError("--index requires a non-empty index name")
	}
	var target uint64
	if cmd == "migrate-to" {
		var err error
		target, err = strconv.ParseUint(sub.Arg(0), 10, 32)
		if err != nil || target == 0 {
			return usageError("invalid version %q", sub.Arg(0))
		}
	}
	current = get()
	o.Release = current.release
	switch cmd {
	case "status":
		return status(ctx, stdout, &current, o)
	case "check":
		return check(ctx, stdout, &current, o)
	case "repair", "cancel-migration":
		if index != "" {
			msg, err := migrations.RepairIndex(ctx, current.dsn, o, index, dryRun)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(stdout, msg)
			return err
		}
		if cmd == "repair" && !dryRun {
			_, err := migrations.Repair(ctx, current.dsn, o)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(stdout, "Repaired migration history. Run results-admin migrate-up.")
			return err
		}
		db, err := migrations.Connect(ctx, current.dsn, o)
		if err != nil {
			return err
		}
		defer db.Close() //nolint:errcheck // no pending writes
		if dryRun {
			preview, err := migrations.PreviewRepair(ctx, db)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(stdout, preview)
			return err
		}
		if err := migrations.CancelMigration(ctx, db); err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, "Cancellation confirmed. Run results-admin status for the next recovery step.")
		return err
	case "migrate-up":
		s, err := migrations.MigrateUp(ctx, current.dsn, o)
		return report(stdout, cmd, s, err)
	case "migrate-to":
		s, err := migrations.MigrateTo(ctx, current.dsn, o, uint(target))
		return report(stdout, cmd, s, err)
	}
	return nil
}

type statusOutput struct {
	migrations.Report
	Effective uint `json:"effective"`
	// Required is the version this release requires.
	Required uint `json:"required"`
	// EffectiveRequired is the version the API server and retention policy
	// agent require: Required, unless DB_SCHEMA_REQUIRED_VERSION_OVERRIDE
	// replaces it.
	EffectiveRequired uint `json:"effectiveRequired"`
}

// status and check take cfg by pointer because Connect may reload it while
// waiting for the database; the required version is read only after
// connecting, so it matches the settings that were connected with.
func status(ctx context.Context, w io.Writer, cfg *settings, o migrations.Options) (err error) {
	db, err := migrations.Connect(ctx, cfg.dsn, o)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	required := migrations.RequiredVersion(cfg.requiredOverride, o.Logf)
	s, err := migrations.Observe(ctx, db)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(statusOutput{
		Report:            s,
		Effective:         s.Effective(),
		Required:          migrations.RequiredSchemaVersion,
		EffectiveRequired: required,
	})
}

// check predicts whether the API server and retention policy agent can start,
// so it applies the same override they do.
func check(ctx context.Context, w io.Writer, cfg *settings, o migrations.Options) (err error) {
	db, err := migrations.Connect(ctx, cfg.dsn, o)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	required := migrations.RequiredVersion(cfg.requiredOverride, o.Logf)
	source := ""
	if required != migrations.RequiredSchemaVersion {
		source = fmt.Sprintf(" (set by DB_SCHEMA_REQUIRED_VERSION_OVERRIDE; this release requires version %d)", migrations.RequiredSchemaVersion)
	}
	s, err := migrations.Check(ctx, db, required)
	if err != nil {
		return fmt.Errorf("%w%s", err, source)
	}
	_, err = fmt.Fprintf(w, "schema version %d (dirty=%t) satisfies required version %d%s\n", s.Version, s.Dirty, required, source)
	return err
}

func report(w io.Writer, op string, s migrations.Status, err error) error {
	if err != nil {
		if s.Initialized {
			return fmt.Errorf("%w (schema version %d, dirty=%t)", err, s.Version, s.Dirty)
		}
		return err
	}
	_, err = fmt.Fprintf(w, "%s: schema version %d\n", op, s.Version)
	return err
}

// dsn builds a PostgreSQL keyword/value connection string from the Results
// configuration, quoting every value.
func dsn(c *config.Config) string {
	var parts []string
	add := func(k, v string) {
		if v != "" {
			v = strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `'`, `\'`)
			parts = append(parts, k+"='"+v+"'")
		}
	}
	add("host", c.DB_HOST)
	add("port", c.DB_PORT)
	add("dbname", c.DB_NAME)
	add("user", c.DB_USER)
	add("password", c.DB_PASSWORD)
	add("sslmode", c.DB_SSLMODE)
	add("sslrootcert", c.DB_SSLROOTCERT)
	return strings.Join(parts, " ")
}
