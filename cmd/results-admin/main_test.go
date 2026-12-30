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

package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/tektoncd/results/pkg/api/server/config"
)

func TestRunUsageErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "missing command"},
		{[]string{"nope"}, "unknown command"},
		{[]string{"status", "extra"}, "takes 0 argument(s)"},
		{[]string{"migrate-to"}, "takes 1 argument(s)"},
		{[]string{"migrate-to", "0"}, "invalid version"},
		{[]string{"migrate-to", "x"}, "invalid version"},
		{[]string{"check", "--structural"}, "unknown flag: --structural"},
		{[]string{"force", "0", "--repaired"}, "unknown command"},
		{[]string{"force", "1", "--repaired"}, "unknown command"},
		{[]string{"adopt-existing"}, "unknown command"},
		{[]string{"migrate-up", "--repaired"}, "unknown flag: --repaired"},
		{[]string{"repair", "--yes"}, "unknown flag"},
		{[]string{"repair", "1"}, "takes 0 argument"},
		{[]string{"repair", "--index="}, "non-empty"},
		{[]string{"migrate-up", "--dry-run"}, "unknown flag"},
		{[]string{"migrate-to", "1", "--repair-interrupted"}, "unknown flag"},
		{[]string{"cancel-migration", "42"}, "takes 0 argument"},
		{[]string{"cancel-migration", "--yes"}, "unknown flag"},
		{[]string{"status", "--yes"}, "unknown flag"},
		{[]string{"--bogus", "status"}, "unknown flag: --bogus"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			get := func() settings {
				t.Fatal("database configuration read for an invalid invocation")
				return settings{}
			}
			err := run(context.Background(), tc.args, io.Discard, io.Discard, get)
			var e exitError
			if !errors.As(err, &e) || e.code != 2 || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want usage error containing %q", err, tc.want)
			}
		})
	}
}

func TestDSN(t *testing.T) {
	c := &config.Config{
		DB_HOST:     "db.example",
		DB_PORT:     "5433",
		DB_NAME:     "tekton results",
		DB_USER:     "admin",
		DB_PASSWORD: `p a's\s=`,
		DB_SSLMODE:  "disable",
	}
	cfg, err := pgx.ParseConfig(dsn(c))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != c.DB_HOST || cfg.Port != 5433 || cfg.Database != c.DB_NAME || cfg.User != c.DB_USER || cfg.Password != c.DB_PASSWORD {
		t.Fatalf("parsed %s@%s:%d/%s password %q", cfg.User, cfg.Host, cfg.Port, cfg.Database, cfg.Password)
	}
}
