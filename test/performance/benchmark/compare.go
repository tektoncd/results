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
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"

	"github.com/tektoncd/results/test/performance/report"
)

// defaultThreshold is the relative change that flags a regression: ±10% on p99
// latency and throughput, per the tier-1 guideline. The tier-2 threshold is
// documented as TBD until the first ephemeral-cluster runs establish variance.
const defaultThreshold = 0.10

// metricDelta is the change in one scalar metric from baseline to candidate.
// PctChange is the raw fractional change (candidate-baseline)/baseline; its sign
// is literal, not "better/worse" — Regression already encodes the direction.
type metricDelta struct {
	Name           string
	Baseline       float64
	Candidate      float64
	PctChange      float64
	HigherIsBetter bool
	Regression     bool
}

// comparison is the full result of comparing two reports.
type comparison struct {
	Deltas []metricDelta
}

// regressions returns the deltas that breached the threshold.
func (c comparison) regressions() []metricDelta {
	var out []metricDelta
	for _, d := range c.Deltas {
		if d.Regression {
			out = append(out, d)
		}
	}
	return out
}

// compareReports checks that both runs are usable and exercise the same workload
// before evaluating throughput and per-operation p99 latency.
func compareReports(baseline, candidate *report.Report, threshold float64) (comparison, error) {
	if threshold < 0 || math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		return comparison{}, fmt.Errorf("threshold must be finite and non-negative")
	}
	if err := validateReport(baseline); err != nil {
		return comparison{}, fmt.Errorf("invalid baseline: %w", err)
	}
	if err := validateReport(candidate); err != nil {
		return comparison{}, fmt.Errorf("invalid candidate: %w", err)
	}
	if baseline.Meta.Mode != candidate.Meta.Mode {
		return comparison{}, fmt.Errorf("mode differs: baseline %q vs candidate %q", baseline.Meta.Mode, candidate.Meta.Mode)
	}
	if baseline.Meta.Tier != candidate.Meta.Tier {
		return comparison{}, fmt.Errorf("tier differs: baseline %q vs candidate %q", baseline.Meta.Tier, candidate.Meta.Tier)
	}
	if baseline.Meta.DatasetVersion != candidate.Meta.DatasetVersion || baseline.Meta.DatasetHash != candidate.Meta.DatasetHash {
		return comparison{}, fmt.Errorf("dataset differs: baseline %s (%s) vs candidate %s (%s)",
			baseline.Meta.DatasetVersion, baseline.Meta.DatasetHash, candidate.Meta.DatasetVersion, candidate.Meta.DatasetHash)
	}
	if baseline.Config != candidate.Config {
		return comparison{}, fmt.Errorf("workload configuration differs: baseline %+v vs candidate %+v", baseline.Config, candidate.Config)
	}

	if len(baseline.Metrics.ByOp) != len(candidate.Metrics.ByOp) {
		return comparison{}, fmt.Errorf("operation sets differ: baseline %v vs candidate %v",
			slices.Sorted(maps.Keys(baseline.Metrics.ByOp)), slices.Sorted(maps.Keys(candidate.Metrics.ByOp)))
	}
	c := comparison{Deltas: []metricDelta{
		newDelta("throughput_per_sec", baseline.Metrics.ThroughputPerSec, candidate.Metrics.ThroughputPerSec, threshold, true),
	}}
	for _, op := range slices.Sorted(maps.Keys(baseline.Metrics.ByOp)) {
		cand, ok := candidate.Metrics.ByOp[op]
		if !ok {
			return comparison{}, fmt.Errorf("candidate is missing operation %q", op)
		}
		c.Deltas = append(c.Deltas, newDelta(op+".p99_ms", baseline.Metrics.ByOp[op].P99MS, cand.P99MS, threshold, false))
	}
	return c, nil
}

func validateReport(rep *report.Report) error {
	if rep.SchemaVersion != report.SchemaVersion {
		return fmt.Errorf("unsupported report schema version %q", rep.SchemaVersion)
	}
	if rep.Meta.Mode == "" || rep.Meta.Tier == "" || rep.Meta.DatasetVersion == "" || rep.Meta.DatasetHash == "" {
		return fmt.Errorf("missing mode, tier, dataset version, or dataset hash")
	}
	m := rep.Metrics
	if m.TotalOps <= 0 || len(m.ByOp) == 0 || !(m.ThroughputPerSec > 0) || math.IsInf(m.ThroughputPerSec, 0) {
		return fmt.Errorf("no usable operation samples or throughput")
	}
	if m.TotalErrors != 0 {
		return fmt.Errorf("recorded %d operation errors in %d attempts", m.TotalErrors, m.TotalOps)
	}
	var count int64
	for op, samples := range m.ByOp {
		if samples.Count <= 0 || samples.Errors != 0 || samples.P99MS < 0 || math.IsNaN(samples.P99MS) || math.IsInf(samples.P99MS, 0) {
			return fmt.Errorf("operation %q has invalid or failed samples", op)
		}
		count += samples.Count
	}
	if count != m.TotalOps {
		return fmt.Errorf("operation counts total %d, expected %d", count, m.TotalOps)
	}
	return nil
}

// newDelta computes one metric delta and decides whether it is a regression.
func newDelta(name string, baseline, candidate, threshold float64, higherIsBetter bool) metricDelta {
	d := metricDelta{Name: name, Baseline: baseline, Candidate: candidate, HigherIsBetter: higherIsBetter}
	if baseline == 0 {
		// No baseline to measure against; report the raw values without flagging.
		return d
	}
	d.PctChange = (candidate - baseline) / baseline
	if higherIsBetter {
		d.Regression = d.PctChange < -threshold
	} else {
		d.Regression = d.PctChange > threshold
	}
	return d
}

// writeComparison renders the comparison as a human-readable table.
func writeComparison(w io.Writer, c comparison) {
	_, _ = fmt.Fprintf(w, "%-40s %14s %14s %10s  %s\n", "METRIC", "BASELINE", "CANDIDATE", "CHANGE", "VERDICT")
	for _, d := range c.Deltas {
		_, _ = fmt.Fprintf(w, "%-40s %14.2f %14.2f %+9.1f%%  %s\n", d.Name, d.Baseline, d.Candidate, d.PctChange*100, verdict(d))
	}
}

// verdict labels a delta for the human-readable table.
func verdict(d metricDelta) string {
	switch {
	case d.Regression:
		return "REGRESSION"
	case d.Baseline == 0:
		return "n/a"
	case d.HigherIsBetter && d.PctChange > 0, !d.HigherIsBetter && d.PctChange < 0:
		return "improved"
	default:
		return "ok"
	}
}

// readReport reads and decodes a report from path.
func readReport(path string) (*report.Report, error) {
	f, err := os.Open(path) //nolint:gosec // operator-provided report path
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	rep, err := report.Read(f)
	if err != nil {
		return nil, fmt.Errorf("decoding report %q: %w", path, err)
	}
	return rep, nil
}
