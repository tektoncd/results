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

package config

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestAuthCacheDefaults(t *testing.T) {
	v := newViper()

	if got := v.GetBool("AUTH_CACHE_ENABLED"); got {
		t.Fatalf("AUTH_CACHE_ENABLED default = %v, want false", got)
	}
	if got := v.GetString("AUTH_CACHE_POSITIVE_TTL"); got != "5m" {
		t.Fatalf("AUTH_CACHE_POSITIVE_TTL default = %q, want 5m", got)
	}
	if got := v.GetString("AUTH_CACHE_NEGATIVE_TTL"); got != "1m" {
		t.Fatalf("AUTH_CACHE_NEGATIVE_TTL default = %q, want 1m", got)
	}
}

// TestSchemaRequiredVersionOverrideFromEnv covers a configuration file that
// predates the setting, which an installation upgraded without replacing its
// ConfigMap has. The value must survive Unmarshal, not just Get.
func TestSchemaRequiredVersionOverrideFromEnv(t *testing.T) {
	t.Setenv("DB_SCHEMA_REQUIRED_VERSION_OVERRIDE", "7")

	v := newViper()
	v.AutomaticEnv()
	var c Config
	if err := v.Unmarshal(&c); err != nil {
		t.Fatal(err)
	}
	if c.DB_SCHEMA_REQUIRED_VERSION_OVERRIDE != 7 {
		t.Errorf("override = %d, want 7 from the environment", c.DB_SCHEMA_REQUIRED_VERSION_OVERRIDE)
	}

	// Why the default in newViper is load-bearing: Unmarshal fills only the
	// keys Viper has registered, and AutomaticEnv registers none. Without it
	// the setting is dropped silently, while Get still reports it — which is
	// what makes the omission easy to miss.
	bare := viper.New()
	bare.AutomaticEnv()
	var dropped Config
	if err := bare.Unmarshal(&dropped); err != nil {
		t.Fatal(err)
	}
	if dropped.DB_SCHEMA_REQUIRED_VERSION_OVERRIDE != 0 {
		t.Errorf("unregistered key unmarshalled to %d; the default in newViper may no longer be needed",
			dropped.DB_SCHEMA_REQUIRED_VERSION_OVERRIDE)
	}
	if got := bare.GetUint("DB_SCHEMA_REQUIRED_VERSION_OVERRIDE"); got != 7 {
		t.Errorf("Get on an unregistered key = %d, want 7", got)
	}
}

func TestSchemaRequiredVersionOverrideDefault(t *testing.T) {
	var c Config
	if err := newViper().Unmarshal(&c); err != nil {
		t.Fatal(err)
	}
	if c.DB_SCHEMA_REQUIRED_VERSION_OVERRIDE != 0 {
		t.Errorf("override default = %d, want 0 (the release's own required version)", c.DB_SCHEMA_REQUIRED_VERSION_OVERRIDE)
	}
}

func TestWarningsAutoMigration(t *testing.T) {
	v := newViper()
	if got := warnings(v); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
	v.Set("DB_ENABLE_AUTO_MIGRATION", "true")
	if got := warnings(v); len(got) != 1 || !strings.Contains(got[0], "DB_ENABLE_AUTO_MIGRATION") {
		t.Errorf("warnings = %q, want one about DB_ENABLE_AUTO_MIGRATION", got)
	}
}

func TestAuthCacheEnvOverride(t *testing.T) {
	v := newViper()
	v.AutomaticEnv()

	t.Setenv("AUTH_CACHE_ENABLED", "true")
	t.Setenv("AUTH_CACHE_POSITIVE_TTL", "1m")
	t.Setenv("AUTH_CACHE_NEGATIVE_TTL", "2m")

	if got := v.GetBool("AUTH_CACHE_ENABLED"); !got {
		t.Fatalf("AUTH_CACHE_ENABLED = %v, want true from env", got)
	}
	if got := v.GetString("AUTH_CACHE_POSITIVE_TTL"); got != "1m" {
		t.Fatalf("AUTH_CACHE_POSITIVE_TTL = %q, want 1m", got)
	}
	if got := v.GetString("AUTH_CACHE_NEGATIVE_TTL"); got != "2m" {
		t.Fatalf("AUTH_CACHE_NEGATIVE_TTL = %q, want 2m", got)
	}
}
