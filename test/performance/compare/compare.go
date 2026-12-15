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

// Package compare validates that a benchmark report has matching, passing
// compliance evidence before the benchmark is accepted for comparison.
package compare

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"time"

	compliancereport "github.com/tektoncd/results/test/compliance/report"
	"github.com/tektoncd/results/test/performance/report"
)

// Validate reads a benchmark and compliance report and enforces their shared
// commit, dataset, and tier identity.
func Validate(benchmarkReader, complianceReader io.Reader) error {
	benchmarkJSON, err := io.ReadAll(benchmarkReader)
	if err != nil {
		return fmt.Errorf("reading benchmark report bytes: %w", err)
	}
	benchmark, err := report.Read(bytes.NewReader(benchmarkJSON))
	if err != nil {
		return fmt.Errorf("reading benchmark report: %w", err)
	}
	compliance := &compliancereport.Report{}
	if err := decodeOne(complianceReader, compliance); err != nil {
		return fmt.Errorf("reading compliance report: %w", err)
	}
	if err := validateCompliance(compliance); err != nil {
		return err
	}
	if err := report.Validate(benchmark, compliance.Config.BenchmarkExpectedCodes...); err != nil {
		return fmt.Errorf("validating benchmark report: %w", err)
	}
	benchmarkSum := sha256.Sum256(benchmarkJSON)
	if compliance.BenchmarkReportSHA256 != fmt.Sprintf("%x", benchmarkSum) {
		return fmt.Errorf("compliance evidence does not reference the supplied benchmark report")
	}
	if benchmark.Meta.GitDirty || compliance.Meta.GitDirty {
		return fmt.Errorf("benchmark acceptance requires clean working trees")
	}
	if err := requireMatch("git commit", benchmark.Meta.GitCommit, compliance.Meta.GitCommit); err != nil {
		return err
	}
	if err := requireMatch("dataset version", benchmark.Meta.DatasetVersion, compliance.Meta.DatasetVersion); err != nil {
		return err
	}
	if err := requireMatch("dataset hash", benchmark.Meta.DatasetHash, compliance.Meta.DatasetHash); err != nil {
		return err
	}
	if err := requireMatch("tier", benchmark.Meta.Tier, compliance.Meta.Tier); err != nil {
		return err
	}
	if err := requireMatch("API server address", benchmark.Meta.APIServerAddr, compliance.Meta.APIServerAddr); err != nil {
		return err
	}
	return nil
}

func validateCompliance(compliance *compliancereport.Report) error {
	if compliance.SchemaVersion != compliancereport.SchemaVersion {
		return fmt.Errorf("unsupported compliance schema version %q, want %q", compliance.SchemaVersion, compliancereport.SchemaVersion)
	}
	if !compliance.Passed {
		return fmt.Errorf("compliance report did not pass")
	}
	if compliance.Meta.Mode != "compliance" {
		return fmt.Errorf("report mode is %q, want %q", compliance.Meta.Mode, "compliance")
	}
	if _, err := time.Parse(time.RFC3339, compliance.Meta.StartedAt); err != nil {
		return fmt.Errorf("invalid compliance start time %q: %w", compliance.Meta.StartedAt, err)
	}
	seen := make(map[string]bool, len(compliance.Checks))
	for _, check := range compliance.Checks {
		if check.Name == "" {
			return fmt.Errorf("compliance check name is required")
		}
		if _, duplicate := seen[check.Name]; duplicate {
			return fmt.Errorf("compliance check %q appears more than once", check.Name)
		}
		if !check.Passed {
			return fmt.Errorf("compliance check %q did not pass", check.Name)
		}
		seen[check.Name] = check.Passed
	}
	for _, name := range compliancereport.RequiredChecks() {
		passed, ok := seen[name]
		if !ok {
			return fmt.Errorf("required compliance check %q is missing", name)
		}
		if !passed {
			return fmt.Errorf("required compliance check %q did not pass", name)
		}
	}
	return nil
}

func requireMatch(field, benchmarkValue, complianceValue string) error {
	if benchmarkValue == "" || complianceValue == "" {
		return fmt.Errorf("%s must be present in both reports", field)
	}
	if benchmarkValue != complianceValue {
		return fmt.Errorf("%s mismatch: benchmark %q, compliance %q", field, benchmarkValue, complianceValue)
	}
	return nil
}

func decodeOne(r io.Reader, value any) error {
	decoder := json.NewDecoder(r)
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("input contains more than one JSON value")
		}
		return fmt.Errorf("reading trailing JSON data: %w", err)
	}
	return nil
}
