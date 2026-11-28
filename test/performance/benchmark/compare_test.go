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

package main

import (
	"math"
	"strings"
	"testing"

	"github.com/tektoncd/results/test/performance/report"
)

// mkReport builds a minimal report for comparison tests.
func mkReport(mode, hash string, throughput float64, p99 map[string]float64) *report.Report {
	byOp := make(map[string]report.OpReport, len(p99))
	for k, v := range p99 {
		byOp[k] = report.OpReport{Count: 10, P99MS: v}
	}
	return &report.Report{
		SchemaVersion: report.SchemaVersion,
		Meta:          report.Meta{Mode: mode, DatasetVersion: "seed-large-v1", DatasetHash: hash, Tier: "tier2"},
		Metrics:       report.Metrics{ThroughputPerSec: throughput, ByOp: byOp, TotalOps: int64(10 * len(byOp))},
	}
}

func TestCompareReportsRegressions(t *testing.T) {
	tests := []struct {
		name           string
		baseline       *report.Report
		candidate      *report.Report
		threshold      float64
		wantRegression bool
	}{
		{
			name:           "identical",
			baseline:       mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			candidate:      mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			threshold:      0.10,
			wantRegression: false,
		},
		{
			name:           "latency regression beyond threshold",
			baseline:       mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			candidate:      mkReport("query", "h1", 100, map[string]float64{"list": 60}), // +20%
			threshold:      0.10,
			wantRegression: true,
		},
		{
			name:           "latency regression within threshold is ok",
			baseline:       mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			candidate:      mkReport("query", "h1", 100, map[string]float64{"list": 54}), // +8%
			threshold:      0.10,
			wantRegression: false,
		},
		{
			name:           "latency improvement is not a regression",
			baseline:       mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			candidate:      mkReport("query", "h1", 100, map[string]float64{"list": 40}), // -20%
			threshold:      0.10,
			wantRegression: false,
		},
		{
			name:           "throughput regression beyond threshold",
			baseline:       mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			candidate:      mkReport("query", "h1", 80, map[string]float64{"list": 50}), // -20%
			threshold:      0.10,
			wantRegression: true,
		},
		{
			name:           "throughput improvement is not a regression",
			baseline:       mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			candidate:      mkReport("query", "h1", 130, map[string]float64{"list": 50}), // +30%
			threshold:      0.10,
			wantRegression: false,
		},
		{
			name:           "zero baseline latency is not flagged",
			baseline:       mkReport("query", "h1", 100, map[string]float64{"list": 0}),
			candidate:      mkReport("query", "h1", 100, map[string]float64{"list": 99}),
			threshold:      0.10,
			wantRegression: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := compareReports(tc.baseline, tc.candidate, tc.threshold)
			if err != nil {
				t.Fatal(err)
			}
			got := len(c.regressions()) > 0
			if got != tc.wantRegression {
				t.Errorf("compareReports() regression = %v, want %v (deltas: %+v)", got, tc.wantRegression, c.Deltas)
			}
		})
	}
}

func TestCompareRejectsIncomparableReports(t *testing.T) {
	tests := []struct {
		name      string
		baseline  *report.Report
		candidate *report.Report
		wantError string
	}{
		{
			name:      "mode mismatch",
			baseline:  mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			candidate: mkReport("mixed", "h1", 100, map[string]float64{"list": 50}),
			wantError: "mode differs",
		},
		{
			name:      "dataset hash mismatch",
			baseline:  mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			candidate: mkReport("query", "h2", 100, map[string]float64{"list": 50}),
			wantError: "dataset differs",
		},
		{
			name:      "op only in candidate",
			baseline:  mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			candidate: mkReport("query", "h1", 100, map[string]float64{"list": 50, "get": 5}),
			wantError: "operation sets differ",
		},
		{
			name:      "op only in baseline",
			baseline:  mkReport("query", "h1", 100, map[string]float64{"list": 50, "get": 5}),
			candidate: mkReport("query", "h1", 100, map[string]float64{"list": 50}),
			wantError: "operation sets differ",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := compareReports(tc.baseline, tc.candidate, 0.10); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("compareReports() error = %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestCompareRejectsFailedOrInvalidRuns(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*report.Report)
	}{
		{"failed operations at double throughput", func(rep *report.Report) {
			rep.Metrics.TotalErrors = rep.Metrics.TotalOps
			rep.Metrics.ThroughputPerSec *= 2
		}},
		{"no operation samples", func(rep *report.Report) { rep.Metrics.ByOp = nil }},
		{"no dataset hash", func(rep *report.Report) { rep.Meta.DatasetHash = "" }},
		{"different tier", func(rep *report.Report) { rep.Meta.Tier = "tier1" }},
		{"different query schedule", func(rep *report.Report) { rep.Config.QueryHash = "different" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline := mkReport("query", "h1", 100, map[string]float64{"list": 50})
			candidate := mkReport("query", "h1", 100, map[string]float64{"list": 50})
			tc.change(candidate)
			if _, err := compareReports(baseline, candidate, 0.10); err == nil {
				t.Fatal("invalid comparison accepted")
			}
		})
	}
}

func TestCompareRejectsInvalidThreshold(t *testing.T) {
	rep := mkReport("query", "h1", 100, map[string]float64{"list": 50})
	for _, threshold := range []float64{-1, math.NaN(), math.Inf(1)} {
		if _, err := compareReports(rep, rep, threshold); err == nil {
			t.Errorf("accepted threshold %v", threshold)
		}
	}
}

func TestWriteComparison(t *testing.T) {
	baseline := mkReport("query", "h1", 100, map[string]float64{"list": 50})
	candidate := mkReport("query", "h1", 80, map[string]float64{"list": 60})
	c, err := compareReports(baseline, candidate, 0.10)
	if err != nil {
		t.Fatal(err)
	}

	var sb strings.Builder
	writeComparison(&sb, c)
	out := sb.String()
	for _, want := range []string{"throughput_per_sec", "list.p99_ms", "REGRESSION"} {
		if !strings.Contains(out, want) {
			t.Errorf("writeComparison() output missing %q:\n%s", want, out)
		}
	}
}
