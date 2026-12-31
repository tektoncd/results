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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/tektoncd/results/pkg/api/server/db/migrations"
)

// tempDSN returns the settings of a temporary database on the server in
// DB_URL, a URL or a key/value connection string, as the migrations tests do.
func tempDSN(t *testing.T) string {
	t.Helper()
	base := os.Getenv("DB_URL")
	if base == "" {
		t.Skip("DB_URL not set")
	}
	cfg, err := pgx.ParseConfig(base)
	if err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	name := fmt.Sprintf("results_admin_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})
	if u, err := url.Parse(base); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		u.Path = "/" + name
		return u.String()
	}
	return base + " dbname=" + name
}

// TestRequiredVersionOverride checks that check and status apply
// DB_SCHEMA_REQUIRED_VERSION_OVERRIDE like the API server and retention policy
// agent do, while status still reports the recorded version and this
// release's own requirement.
func TestRequiredVersionOverride(t *testing.T) {
	ctx := context.Background()
	dsn := tempDSN(t)
	latest, err := migrations.Latest()
	if err != nil {
		t.Fatal(err)
	}
	cmd := func(override uint, args ...string) (string, string, error) {
		var stdout, stderr bytes.Buffer
		err := run(ctx, args, &stdout, &stderr, func() settings {
			return settings{dsn: dsn, requiredOverride: override}
		})
		return stdout.String(), stderr.String(), err
	}
	if _, _, err := cmd(0, "migrate-up"); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := cmd(0, "check"); err != nil || stderr != "" {
		t.Fatalf("check without override: %v, stderr %q", err, stderr)
	}

	beyond := latest + 1
	_, stderr, err := cmd(beyond, "check")
	if err == nil || !strings.Contains(err.Error(), "DB_SCHEMA_REQUIRED_VERSION_OVERRIDE") {
		t.Fatalf("check with override %d = %v, want a failure naming the override", beyond, err)
	}
	if !strings.Contains(stderr, "DB_SCHEMA_REQUIRED_VERSION_OVERRIDE is set") {
		t.Errorf("check stderr = %q, want the override warning", stderr)
	}

	stdout, stderr, err := cmd(beyond, "status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "DB_SCHEMA_REQUIRED_VERSION_OVERRIDE is set") {
		t.Errorf("status stderr = %q, want the override warning", stderr)
	}
	var got statusOutput
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("status output %q: %v", stdout, err)
	}
	want := statusOutput{
		Status:            migrations.Status{Initialized: true, Version: int(latest)},
		Effective:         latest,
		Latest:            latest,
		Required:          migrations.RequiredSchemaVersion,
		EffectiveRequired: beyond,
	}
	if got != want {
		t.Fatalf("status = %+v, want %+v", got, want)
	}

	stdout, _, err = cmd(0, "status")
	if err != nil {
		t.Fatal(err)
	}
	got = statusOutput{}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("status output %q: %v", stdout, err)
	}
	if got.EffectiveRequired != migrations.RequiredSchemaVersion {
		t.Fatalf("effectiveRequired without override = %d, want %d", got.EffectiveRequired, migrations.RequiredSchemaVersion)
	}
}

// TestRequiredVersionOverrideReloaded checks that check and status apply the
// override read together with the settings they connected with, not the one
// read before waiting for the database.
func TestRequiredVersionOverrideReloaded(t *testing.T) {
	ctx := context.Background()
	dsn := tempDSN(t)
	if err := run(ctx, []string{"migrate-up"}, io.Discard, io.Discard, func() settings { return settings{dsn: dsn} }); err != nil {
		t.Fatal(err)
	}
	latest, err := migrations.Latest()
	if err != nil {
		t.Fatal(err)
	}
	beyond := latest + 1
	cmd := func(args ...string) (string, error) {
		calls := 0
		var stdout bytes.Buffer
		err := run(ctx, append([]string{"--wait-for-database=30s"}, args...), &stdout, io.Discard, func() settings {
			calls++
			if calls == 1 {
				// Nothing listens on port 1, so Connect waits and reloads.
				return settings{dsn: "host=127.0.0.1 port=1 sslmode=disable"}
			}
			return settings{dsn: dsn, requiredOverride: beyond}
		})
		if calls < 2 {
			t.Fatalf("%v read the settings %d time(s), want a reload", args, calls)
		}
		return stdout.String(), err
	}

	if _, err := cmd("check"); err == nil || !strings.Contains(err.Error(), "DB_SCHEMA_REQUIRED_VERSION_OVERRIDE") {
		t.Fatalf("check = %v, want a failure naming the reloaded override", err)
	}
	stdout, err := cmd("status")
	if err != nil {
		t.Fatal(err)
	}
	var got statusOutput
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("status output %q: %v", stdout, err)
	}
	if got.EffectiveRequired != beyond {
		t.Fatalf("effectiveRequired = %d, want the reloaded override %d", got.EffectiveRequired, beyond)
	}
}
