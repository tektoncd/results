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

// Package queryspec defines the benchmark queries whose expected answers are
// verified by the compliance suite.
package queryspec

import "time"

const (
	// ComponentLabelKey is the label key used by the standard label query.
	ComponentLabelKey = "appstudio.openshift.io/component"
	// ComponentLabelValue is the label value used by the standard label query.
	ComponentLabelValue = "frontend"
	// PipelineRunsByLabelFilter selects PipelineRun Records carrying the standard label.
	PipelineRunsByLabelFilter = `data_type == PIPELINE_RUN && data.metadata.labels["appstudio.openshift.io/component"] == "frontend"`
	// RecentResultsFilter selects Results after the standard fixed threshold.
	RecentResultsFilter = `summary.end_time > timestamp("2026-01-20T00:00:00Z")`
)

// RecentResultsAfter is the parsed threshold used to calculate golden answers.
var RecentResultsAfter = time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
