/*
Copyright 2026 The Tekton Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package report defines the machine-readable compliance report shared by the
// compliance suite and the benchmark acceptance gate.
package report

import (
	"encoding/json"
	"io"

	performancereport "github.com/tektoncd/results/test/performance/report"
)

// SchemaVersion is the current compliance report schema.
const SchemaVersion = "2"

// Compliance check names are shared by report producers and consumers.
const (
	CheckIngestSendLogErrors       = "ingest.send-log-errors"
	CheckIngestCompleteness        = "ingest.completeness"
	CheckQueryRecordContent        = "query.record-counts-and-content"
	CheckQueryResultContent        = "query.result-counts-and-content"
	CheckQueryPagination           = "query.pagination"
	CheckErrorsNotFound            = "errors.not-found"
	CheckErrorsRESTNotFound        = "errors.rest-not-found"
	CheckErrorsAlreadyExists       = "errors.already-exists"
	CheckErrorsStaleEtag           = "errors.stale-etag"
	CheckErrorsInvalidArgument     = "errors.invalid-argument"
	CheckErrorsRESTInvalidArgument = "errors.rest-invalid-argument"
)

// RequiredChecks returns the complete set of checks required for acceptance.
func RequiredChecks() []string {
	return []string{
		CheckIngestSendLogErrors,
		CheckIngestCompleteness,
		CheckQueryRecordContent,
		CheckQueryResultContent,
		CheckQueryPagination,
		CheckErrorsNotFound,
		CheckErrorsRESTNotFound,
		CheckErrorsAlreadyExists,
		CheckErrorsStaleEtag,
		CheckErrorsInvalidArgument,
		CheckErrorsRESTInvalidArgument,
	}
}

// Difference describes one mismatch found by a compliance check.
type Difference struct {
	Kind     string `json:"kind"`
	Resource string `json:"resource,omitempty"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
}

// Check is the result of one compliance check.
type Check struct {
	Name        string       `json:"name"`
	Passed      bool         `json:"passed"`
	Differences []Difference `json:"differences,omitempty"`
}

// Config records the inputs used by a compliance run.
type Config struct {
	GoldenFiles            []string `json:"golden_files"`
	SendLogs               []string `json:"send_logs,omitempty"`
	BenchmarkExpectedCodes []string `json:"expected_benchmark_rpc_codes,omitempty"`
	WriteExpectedCodes     []string `json:"expected_write_rpc_codes,omitempty"`
	PageSizes              []int32  `json:"page_sizes"`
}

// Report binds compliance results to an exact benchmark report.
type Report struct {
	SchemaVersion         string                 `json:"schema_version"`
	Meta                  performancereport.Meta `json:"meta"`
	BenchmarkReportSHA256 string                 `json:"benchmark_report_sha256"`
	Config                Config                 `json:"config"`
	Passed                bool                   `json:"passed"`
	Checks                []Check                `json:"checks"`
}

// New builds a report and derives its overall result from every check.
func New(meta performancereport.Meta, benchmarkDigest string, config Config, checks []Check) *Report {
	passed := true
	for _, check := range checks {
		if !check.Passed {
			passed = false
			break
		}
	}
	return &Report{
		SchemaVersion:         SchemaVersion,
		Meta:                  meta,
		BenchmarkReportSHA256: benchmarkDigest,
		Config:                config,
		Passed:                passed,
		Checks:                checks,
	}
}

// Write encodes a report as indented JSON.
func Write(w io.Writer, report *Report) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(report)
}
