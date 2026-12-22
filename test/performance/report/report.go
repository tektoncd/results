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

// Package report defines the machine-readable benchmark report schema emitted by
// the benchmark and consumed by the compare tool (Story 02). It converts a
// metrics.Snapshot into a stable, versioned JSON document annotated with run
// metadata (git commit, dataset version, tier, backend).
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/tektoncd/results/test/performance/metrics"
)

// SchemaVersion identifies the report format; bump on any breaking field change.
const SchemaVersion = "1"

// Report is the top-level benchmark artifact.
type Report struct {
	SchemaVersion string  `json:"schema_version"`
	Meta          Meta    `json:"meta"`
	Config        Config  `json:"config"`
	Metrics       Metrics `json:"metrics"`
}

// Meta captures the provenance needed to compare two runs meaningfully.
type Meta struct {
	GitCommit      string `json:"git_commit"`
	GitDirty       bool   `json:"git_dirty"`
	DatasetVersion string `json:"dataset_version"`
	DatasetHash    string `json:"dataset_hash"`
	Tier           string `json:"tier"`
	Mode           string `json:"mode"`
	StartedAt      string `json:"started_at"`
	DurationMS     int64  `json:"duration_ms"`
	APIServerAddr  string `json:"api_server_addr"`
	DBBackend      string `json:"db_type"`
	ServerImage    string `json:"server_image"`
}

// Config records the knobs that shaped the run so results are reproducible.
type Config struct {
	Count       int    `json:"count"`
	Concurrency int    `json:"concurrency"`
	DurationSec int    `json:"duration_sec"`
	Transport   string `json:"transport"`
	ReadRatio   int    `json:"read_ratio"`
	WriteRatio  int    `json:"write_ratio"`
	Dataset     string `json:"dataset"`
	Seed        int64  `json:"seed"`
}

// Metrics is the aggregate performance result.
type Metrics struct {
	ThroughputPerSec float64             `json:"throughput_per_sec"`
	TotalOps         int64               `json:"total_ops"`
	TotalErrors      int64               `json:"total_errors"`
	ByOp             map[string]OpReport `json:"by_op"`
	SeedLoad         *SeedLoadMetrics    `json:"seed_load,omitempty"`
}

// SeedLoadMetrics summarizes write errors across attempted seed instances.
// Each instance counts once if any write for it failed.
type SeedLoadMetrics struct {
	TotalInstances   int     `json:"total_instances"`
	FailedInstances  int     `json:"failed_instances"`
	ErrorRatePercent float64 `json:"error_rate_percent"`
}

// OpReport is the per-operation summary in report units (milliseconds).
type OpReport struct {
	Count     int64            `json:"count"`
	Errors    int64            `json:"errors"`
	ExitCodes map[string]int64 `json:"exit_codes"`
	P50MS     float64          `json:"p50_ms"`
	P90MS     float64          `json:"p90_ms"`
	P99MS     float64          `json:"p99_ms"`
	MinMS     float64          `json:"min_ms"`
	MaxMS     float64          `json:"max_ms"`
	MeanMS    float64          `json:"mean_ms"`
}

// New assembles a Report from run metadata, config, and a metrics snapshot.
func New(meta Meta, cfg Config, snap metrics.Snapshot) *Report {
	meta.DurationMS = snap.Duration.Milliseconds()
	if meta.StartedAt == "" && !snap.Start.IsZero() {
		meta.StartedAt = snap.Start.UTC().Format(time.RFC3339)
	}
	return &Report{
		SchemaVersion: SchemaVersion,
		Meta:          meta,
		Config:        cfg,
		Metrics:       buildMetrics(snap),
	}
}

// buildMetrics converts the metrics snapshot into report units.
func buildMetrics(snap metrics.Snapshot) Metrics {
	m := Metrics{
		TotalOps:    snap.TotalOps,
		TotalErrors: snap.TotalError,
		ByOp:        make(map[string]OpReport, len(snap.Ops)),
	}
	if secs := snap.Duration.Seconds(); secs > 0 {
		m.ThroughputPerSec = float64(snap.TotalOps) / secs
	}
	for _, op := range snap.Ops {
		m.ByOp[op.Name] = OpReport{
			Count:     op.Total,
			Errors:    op.ErrorTotal,
			ExitCodes: op.Errors,
			P50MS:     ms(op.Latency.P50),
			P90MS:     ms(op.Latency.P90),
			P99MS:     ms(op.Latency.P99),
			MinMS:     ms(op.Latency.Min),
			MaxMS:     ms(op.Latency.Max),
			MeanMS:    ms(op.Latency.Mean),
		}
	}
	return m
}

// ms converts a duration to fractional milliseconds.
func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// Write emits the report as indented JSON with a trailing newline.
func Write(w io.Writer, r *Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// Read decodes a report from JSON.
func Read(r io.Reader) (*Report, error) {
	rep := &Report{}
	decoder := json.NewDecoder(r)
	if err := decoder.Decode(rep); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("report contains more than one JSON value")
		}
		return nil, fmt.Errorf("reading trailing report data: %w", err)
	}
	return rep, nil
}

// Validate checks the fields required to use a benchmark report as acceptance
// evidence. Non-OK results must exactly match expectedErrorCodes, including
// duplicate entries for repeated failures; callers that omit it remain
// fail-closed.
func Validate(rep *Report, expectedErrorCodes ...string) error {
	if rep.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported schema version %q, want %q", rep.SchemaVersion, SchemaVersion)
	}
	switch rep.Meta.Mode {
	case "load", "store", "query", "mixed":
	default:
		return fmt.Errorf("unsupported benchmark mode %q", rep.Meta.Mode)
	}
	if rep.Meta.GitCommit == "" || rep.Meta.DatasetVersion == "" || rep.Meta.DatasetHash == "" || rep.Meta.Tier == "" {
		return fmt.Errorf("git commit, dataset version, dataset hash, and tier are required")
	}
	if _, err := time.Parse(time.RFC3339, rep.Meta.StartedAt); err != nil {
		return fmt.Errorf("invalid benchmark start time %q: %w", rep.Meta.StartedAt, err)
	}
	if rep.Config.Count <= 0 || rep.Config.Concurrency <= 0 {
		return fmt.Errorf("count and concurrency must be positive")
	}
	if len(rep.Metrics.ByOp) == 0 {
		return fmt.Errorf("at least one operation metric is required")
	}
	if rep.Metrics.TotalOps <= 0 {
		return fmt.Errorf("at least one benchmark operation is required")
	}
	expectedErrors := make(map[string]int64, len(expectedErrorCodes))
	for _, code := range expectedErrorCodes {
		if code == "" || code == "OK" {
			return fmt.Errorf("expected error code %q is invalid", code)
		}
		expectedErrors[code]++
	}
	var totalOps, totalErrors int64
	actualErrors := make(map[string]int64, len(expectedErrors))
	for name, operation := range rep.Metrics.ByOp {
		if operation.Count <= 0 || operation.Errors < 0 {
			return fmt.Errorf("benchmark operation %q has invalid counts", name)
		}
		var operationTotal, operationErrors int64
		for code, count := range operation.ExitCodes {
			if count < 0 {
				return fmt.Errorf("benchmark operation %q has a negative %s response count", name, code)
			}
			operationTotal += count
			if code != "OK" {
				operationErrors += count
				actualErrors[code] += count
			}
		}
		if operationTotal != operation.Count || operationErrors != operation.Errors {
			return fmt.Errorf("benchmark operation %q has inconsistent result counts", name)
		}
		totalOps += operation.Count
		totalErrors += operation.Errors
	}
	if totalOps != rep.Metrics.TotalOps || totalErrors != rep.Metrics.TotalErrors {
		return fmt.Errorf("benchmark aggregate operation counts are inconsistent")
	}
	if totalErrors != int64(len(expectedErrorCodes)) {
		return fmt.Errorf("benchmark contains %d failed operations, expected %d", totalErrors, len(expectedErrorCodes))
	}
	for code, expected := range expectedErrors {
		if actual := actualErrors[code]; actual != expected {
			return fmt.Errorf("benchmark contains %d %s responses, expected %d", actual, code, expected)
		}
	}
	for code, actual := range actualErrors {
		if _, ok := expectedErrors[code]; !ok && actual > 0 {
			return fmt.Errorf("benchmark contains %d unexpected %s responses", actual, code)
		}
	}
	return nil
}
