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

package compare

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	compliancereport "github.com/tektoncd/results/test/compliance/report"
	"github.com/tektoncd/results/test/performance/report"
)

func TestValidate(t *testing.T) {
	meta := report.Meta{
		GitCommit:      "abc123",
		DatasetVersion: "seed-v1",
		DatasetHash:    "dataset-hash",
		Tier:           "tier1",
		Mode:           "load",
		APIServerAddr:  "https://results.example",
		StartedAt:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
	}
	benchmark := &report.Report{
		SchemaVersion: report.SchemaVersion,
		Meta:          meta,
		Config:        report.Config{Count: 1, Concurrency: 1},
		Metrics: report.Metrics{
			TotalOps: 1,
			ByOp:     map[string]report.OpReport{"create": {Count: 1, ExitCodes: map[string]int64{"OK": 1}}},
		},
	}
	var benchmarkJSON bytes.Buffer
	if err := report.Write(&benchmarkJSON, benchmark); err != nil {
		t.Fatalf("report.Write() = %v", err)
	}
	complianceJSON := validComplianceJSON(t, benchmarkJSON.Bytes(), meta)

	if err := Validate(bytes.NewReader(benchmarkJSON.Bytes()), strings.NewReader(complianceJSON)); err != nil {
		t.Fatalf("Validate() = %v", err)
	}

	for name, mutate := range map[string]func(map[string]any){
		"failed": func(value map[string]any) { value["passed"] = false },
		"wrong commit": func(value map[string]any) {
			value["meta"].(map[string]any)["git_commit"] = "other"
		},
		"wrong API server": func(value map[string]any) {
			value["meta"].(map[string]any)["api_server_addr"] = "https://other.example"
		},
		"missing check": func(value map[string]any) {
			value["checks"] = value["checks"].([]any)[1:]
		},
		"failed extra check": func(value map[string]any) {
			value["checks"] = append(value["checks"].([]any), map[string]any{"name": "optional.extra", "passed": false})
		},
		"wrong schema": func(value map[string]any) { value["schema_version"] = "0" },
	} {
		t.Run(name, func(t *testing.T) {
			var value map[string]any
			if err := json.Unmarshal([]byte(complianceJSON), &value); err != nil {
				t.Fatal(err)
			}
			mutate(value)
			compliance, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if err := Validate(bytes.NewReader(benchmarkJSON.Bytes()), bytes.NewReader(compliance)); err == nil {
				t.Fatal("Validate() succeeded, want error")
			}
		})
	}

	t.Run("different benchmark artifact", func(t *testing.T) {
		changed := *benchmark
		changed.Metrics.TotalOps = 2
		var changedJSON bytes.Buffer
		if err := report.Write(&changedJSON, &changed); err != nil {
			t.Fatal(err)
		}
		if err := Validate(bytes.NewReader(changedJSON.Bytes()), strings.NewReader(complianceJSON)); err == nil {
			t.Fatal("Validate() accepted evidence for a different benchmark artifact")
		}
	})

	t.Run("dirty benchmark", func(t *testing.T) {
		dirty := *benchmark
		dirty.Meta.GitDirty = true
		var dirtyJSON bytes.Buffer
		if err := report.Write(&dirtyJSON, &dirty); err != nil {
			t.Fatal(err)
		}
		dirtyCompliance := validComplianceJSON(t, dirtyJSON.Bytes(), dirty.Meta)
		if err := Validate(bytes.NewReader(dirtyJSON.Bytes()), strings.NewReader(dirtyCompliance)); err == nil {
			t.Fatal("Validate() accepted a dirty benchmark")
		}
	})

	t.Run("minimal benchmark", func(t *testing.T) {
		minimal := `{"schema_version":"1","meta":{"git_commit":"abc123"}}`
		if err := Validate(strings.NewReader(minimal), strings.NewReader(complianceJSON)); err == nil {
			t.Fatal("Validate() accepted a minimal benchmark report")
		}
	})

	t.Run("expected benchmark error", func(t *testing.T) {
		withError := *benchmark
		withError.Metrics = report.Metrics{
			TotalOps:    1,
			TotalErrors: 1,
			ByOp: map[string]report.OpReport{
				"create": {Count: 1, Errors: 1, ExitCodes: map[string]int64{"PermissionDenied": 1}},
			},
		}
		var withErrorJSON bytes.Buffer
		if err := report.Write(&withErrorJSON, &withError); err != nil {
			t.Fatal(err)
		}
		evidence := validComplianceJSON(t, withErrorJSON.Bytes(), meta, "PermissionDenied")
		if err := Validate(bytes.NewReader(withErrorJSON.Bytes()), strings.NewReader(evidence)); err != nil {
			t.Fatalf("Validate() rejected an expected benchmark error: %v", err)
		}
		unexpectedEvidence := validComplianceJSON(t, withErrorJSON.Bytes(), meta)
		if err := Validate(bytes.NewReader(withErrorJSON.Bytes()), strings.NewReader(unexpectedEvidence)); err == nil {
			t.Fatal("Validate() accepted an unexpected benchmark error")
		}
	})

	t.Run("exact expected error budget", func(t *testing.T) {
		withErrors := *benchmark
		withErrors.Metrics = report.Metrics{
			TotalOps:    2,
			TotalErrors: 2,
			ByOp: map[string]report.OpReport{
				"create": {Count: 2, Errors: 2, ExitCodes: map[string]int64{"PermissionDenied": 2}},
			},
		}
		var withErrorsJSON bytes.Buffer
		if err := report.Write(&withErrorsJSON, &withErrors); err != nil {
			t.Fatal(err)
		}
		insufficient := validComplianceJSON(t, withErrorsJSON.Bytes(), meta, "PermissionDenied")
		if err := Validate(bytes.NewReader(withErrorsJSON.Bytes()), strings.NewReader(insufficient)); err == nil {
			t.Fatal("Validate() accepted more errors than the compliance budget")
		}
		exact := validComplianceJSON(t, withErrorsJSON.Bytes(), meta, "PermissionDenied", "PermissionDenied")
		if err := Validate(bytes.NewReader(withErrorsJSON.Bytes()), strings.NewReader(exact)); err != nil {
			t.Fatalf("Validate() rejected the exact compliance error budget: %v", err)
		}
	})
}

func validComplianceJSON(t *testing.T, benchmark []byte, benchmarkMeta report.Meta, expectedCodes ...string) string {
	t.Helper()
	sum := sha256.Sum256(benchmark)
	requiredChecks := compliancereport.RequiredChecks()
	checks := make([]map[string]any, 0, len(requiredChecks))
	for _, name := range requiredChecks {
		checks = append(checks, map[string]any{"name": name, "passed": true})
	}
	value := map[string]any{
		"schema_version":          compliancereport.SchemaVersion,
		"benchmark_report_sha256": hex.EncodeToString(sum[:]),
		"meta": map[string]any{
			"git_commit":      benchmarkMeta.GitCommit,
			"dataset_version": benchmarkMeta.DatasetVersion,
			"dataset_hash":    benchmarkMeta.DatasetHash,
			"tier":            benchmarkMeta.Tier,
			"mode":            "compliance",
			"api_server_addr": benchmarkMeta.APIServerAddr,
			"started_at":      time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC).Format(time.RFC3339),
		},
		"passed": true,
		"checks": checks,
		"config": map[string]any{"expected_benchmark_rpc_codes": expectedCodes},
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
