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
	"strings"

	"github.com/golang-migrate/migrate/v4/database"
)

type repairPlan struct {
	version int
	drop    []string
}

func (m migrationSet) plan(ctx context.Context, q Queryer, r Report) (repairPlan, error) {
	var p repairPlan
	switch {
	case r.Runner != nil:
		return p, fmt.Errorf("migration lock held by PID %d, check results-admin status", r.Runner.PID)
	case !r.Initialized || !r.Dirty:
		return p, errors.New("there is no interrupted migration to repair")
	case r.Version < 1:
		return p, fmt.Errorf("invalid migration version %d", r.Version)
	case uint(r.Version) > r.Latest:
		return p, fmt.Errorf("use the upgrading release's results-admin image with migration %d or later", r.Version)
	case len(r.Builds) > 0:
		return p, fmt.Errorf("an index build is running on %s (PID %d), wait for it to finish", r.Builds[0].Table, r.Builds[0].PID)
	}
	p.version = r.Version
	for _, spec := range m.indexes {
		if spec.version != r.Version {
			continue
		}
		i, err := spec.inspect(ctx, q)
		if err != nil {
			return p, err
		}
		if i.qualified != "" && !i.valid {
			p.drop = append(p.drop, i.qualified)
		}
	}
	if p.version == 1 {
		exists, err := hasResultsTables(ctx, q)
		if err != nil {
			return p, err
		}
		if exists {
			if err := ValidateStructure(ctx, q); err != nil {
				return p, fmt.Errorf("cannot replay the baseline: %w", err)
			}
		}
	}
	return p, nil
}

func (p repairPlan) String() string {
	var b strings.Builder
	for _, name := range p.drop {
		fmt.Fprintf(&b, "Would drop invalid index %s.\n", name)
	}
	if p.version == 1 {
		b.WriteString("Would remove the migration history row for version 1.\n")
	} else {
		fmt.Fprintf(&b, "Would restore clean schema version %d.\n", p.version-1)
	}
	return b.String() + "After repair, run results-admin migrate-up."
}

func (m migrationSet) inspectRepair(ctx context.Context, q Queryer, pid int) (repairPlan, error) {
	r, err := m.observe(ctx, q, pid)
	if err != nil {
		return repairPlan{}, err
	}
	return m.plan(ctx, q, r)
}

// PreviewRepair describes recovery without taking a lock or opening the driver.
func PreviewRepair(ctx context.Context, db *sql.DB) (string, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	p, err := embedded.inspectRepair(ctx, tx, 0)
	if err != nil {
		return "", err
	}
	return p.String(), nil
}

// Repair restores the previous history row for an interrupted migration.
// The next migrate-up replays the migration or adopts a completed baseline.
func Repair(ctx context.Context, dsn string, o Options) (Status, error) {
	return embedded.run(ctx, dsn, o, 0, true)
}

// Run each DROP outside a transaction, before handing the locked session
// to the driver. An interrupted cleanup must leave dirty history intact.
func (m migrationSet) cleanup(ctx context.Context, conn *sql.Conn, pid int, o Options) error {
	p, err := m.inspectRepair(ctx, conn, pid)
	if err != nil {
		return err
	}
	if len(p.drop) == 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, unlimitedIndexWait); err != nil {
		return err
	}
	for _, qualified := range p.drop {
		o.logf("dropping invalid index %s", qualified)
		if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+qualified); err != nil {
			return fmt.Errorf("remove invalid index %s: %w", qualified, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "RESET lock_timeout"); err != nil {
		return err
	}
	after, err := m.inspectRepair(ctx, conn, pid)
	if err != nil {
		return err
	}
	if after.version != p.version || len(after.drop) != 0 {
		return errors.New("migration history or invalid indexes changed during repair")
	}
	return nil
}

func resetHistory(drv database.Driver, version int) error {
	previous := version - 1
	if previous == 0 {
		previous = database.NilVersion
	}
	return drv.SetVersion(previous, false)
}
