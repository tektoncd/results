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
	"database/sql"
	"errors"
	"fmt"
	"io"
	"syscall"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
)

// pgx/v5's migration driver returns both value and pointer database.Error
// wrappers without an Unwrap method.
func driverCause(err error) error {
	var value database.Error
	var ptr *database.Error
	switch {
	case errors.As(err, &ptr):
		err = ptr.OrigErr
	case errors.As(err, &value):
		err = value.OrigErr
	}
	return err
}

func pgCode(err error) string {
	err = driverCause(err)
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code
	}
	return ""
}

func (m migrationSet) migrationError(ctx context.Context, q Queryer, err error) error {
	if pgCode(err) != pgerrcode.LockNotAvailable {
		return err
	}
	var r Report
	if e := r.catalog(ctx, q, m); e != nil {
		return fmt.Errorf("lock wait expired, index health is unknown, run results-admin status: %w", errors.Join(err, e))
	}
	for _, i := range r.Indexes {
		if i.State == "invalid" {
			return fmt.Errorf("lock wait expired and index %q is invalid, run results-admin status before repair: %w", i.Name, err)
		}
	}
	return fmt.Errorf("lock wait expired with no invalid Results index, run results-admin status before repair: %w", err)
}

// Diagnostic returns a short operator-facing action. The original error
// remains available separately for troubleshooting.
func Diagnostic(err error) string {
	switch pgCode(err) {
	case pgerrcode.InsufficientPrivilege:
		return "Check the migration role's grants and object ownership."
	case pgerrcode.DiskFull:
		return "Free database storage before retrying."
	case pgerrcode.InvalidPassword, pgerrcode.InvalidAuthorizationSpecification:
		return "Check the database credentials in the Job's Secret."
	case pgerrcode.AdminShutdown, pgerrcode.CrashShutdown, pgerrcode.ConnectionFailure:
		return "The database connection was lost. Reconnect and run results-admin status."
	}
	err = driverCause(err)
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	switch {
	case errors.As(err, &cert) || errors.As(err, &record):
		return "Check the database TLS settings, CA certificate and hostname."
	case errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, sql.ErrConnDone):
		return "The database connection was lost. Reconnect and run results-admin status."
	}
	return ""
}
