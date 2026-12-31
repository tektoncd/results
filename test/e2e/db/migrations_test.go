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

package db_test

import (
	"context"
	"testing"

	"github.com/tektoncd/results/pkg/api/server/db/migrations"
)

// TestMigrations_DeployedSchema verifies that the release's migration Job
// brought the live database to a clean version the deployed API accepts, and
// that the migrated baseline tables match their expected definition.
// Migration behavior itself is covered against a dedicated Postgres database
// by the tests in pkg/api/server/db/migrations.
func TestMigrations_DeployedSchema(t *testing.T) {
	ctx := context.Background()
	sqlDB, err := rawDB.DB()
	if err != nil {
		t.Fatal(err)
	}
	s, err := migrations.Check(ctx, sqlDB, migrations.RequiredSchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	latest, err := migrations.Latest()
	if err != nil {
		t.Fatal(err)
	}
	if s.Dirty || s.Version != int(latest) {
		t.Errorf("schema status = %+v, want clean version %d", s, latest)
	}
	if err := migrations.ValidateStructure(ctx, sqlDB); err != nil {
		t.Error(err)
	}
}

// TestMigrations_MetadataColumns verifies the Kubernetes metadata projection
// columns on the schema the tekton-results-db-migrate Job produced, which is
// the only place that proves the migration reached a real cluster. The
// columns are nullable projections of records.data and nothing populates them
// yet, so only their presence and type are checked here.
func TestMigrations_MetadataColumns(t *testing.T) {
	// The expectations are deliberately duplicated from the migrations
	// package's own tests: its helpers are unexported and must stay that way.
	columns := []struct {
		name     string
		wantType string
	}{
		{"api_group", "text"},
		{"api_version", "text"},
		{"kind", "text"},
		{"namespace", "text"},
		{"object_name", "text"},
		{"object_uid", "text"},
		{"cluster_created_time", "timestamp with time zone"},
		{"cluster_updated_time", "timestamp with time zone"},
		{"cluster_deleted_time", "timestamp with time zone"},
		{"owner_uids", "text[]"},
	}

	for _, c := range columns {
		t.Run(c.name, func(t *testing.T) {
			var gotType string
			err := rawDB.Raw(`
				SELECT format_type(a.atttypid, a.atttypmod)
				FROM   pg_attribute a
				JOIN   pg_class c ON c.oid = a.attrelid
				JOIN   pg_namespace n ON n.oid = c.relnamespace
				WHERE  n.nspname = 'public'
				  AND  c.relname = 'records'
				  AND  a.attname = ?
				  AND  a.attnum > 0
				  AND  NOT a.attisdropped`,
				c.name,
			).Scan(&gotType).Error

			if err != nil {
				t.Fatalf("query failed: %v", err)
			}
			if gotType == "" {
				t.Fatalf("column records.%s not found in public schema", c.name)
			}
			if gotType != c.wantType {
				t.Errorf("column records.%s: want type %q, got %q", c.name, c.wantType, gotType)
			}
		})
	}
}
