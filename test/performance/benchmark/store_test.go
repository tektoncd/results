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
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tektoncd/results/test/performance/generator"
	"github.com/tektoncd/results/test/performance/metrics"
)

func TestStoreInstanceNormalizesToleratedErrors(t *testing.T) {
	inst := testStoreInstance(t)
	errs := make(map[string]error, len(inst.ChildRecords))
	for _, name := range inst.ChildRecords {
		errs[name] = status.Error(codes.AlreadyExists, "record already exists")
	}
	client := seedResultsClient{
		createResultErr:  status.Error(codes.AlreadyExists, "result already exists"),
		createRecordErrs: errs,
	}

	m := metrics.NewMetricSet()
	entry := storeInstance(context.Background(), client, inst, m)

	if got := sendLogErrorBudget(entry.Codes); len(got) != 0 {
		t.Errorf("send-log error budget = %v, want no errors", got)
	}
	if got := metricErrorBudget(m.Snapshot()); len(got) != 0 {
		t.Errorf("metric error budget = %v, want no errors", got)
	}
}

func TestStoreInstanceDoesNotRecordSyntheticErrors(t *testing.T) {
	inst := testStoreInstance(t)
	client := seedResultsClient{createRecordErrs: map[string]error{
		inst.RecordName: status.Error(codes.PermissionDenied, "record create denied"),
	}}

	m := metrics.NewMetricSet()
	inst.UpdateCount = 2
	entry := storeInstance(context.Background(), client, inst, m)
	want := map[string]int64{codes.PermissionDenied.String(): 1}

	if diff := cmp.Diff(want, sendLogErrorBudget(entry.Codes)); diff != "" {
		t.Errorf("send-log error budget mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(want, metricErrorBudget(m.Snapshot())); diff != "" {
		t.Errorf("metric error budget mismatch (-want +got):\n%s", diff)
	}
}

func testStoreInstance(t *testing.T) *generator.Instance {
	t.Helper()
	cfg := testRunConfig()
	cfg.Count = 1
	g, err := newGenerator(cfg, false)
	if err != nil {
		t.Fatalf("newGenerator: %v", err)
	}
	inst, err := g.At(0)
	if err != nil {
		t.Fatalf("At(0): %v", err)
	}
	return inst
}

func sendLogErrorBudget(codes []string) map[string]int64 {
	budget := make(map[string]int64)
	for _, code := range codes {
		if code != "OK" {
			budget[code]++
		}
	}
	return budget
}

func metricErrorBudget(snapshot metrics.Snapshot) map[string]int64 {
	budget := make(map[string]int64)
	for _, op := range snapshot.Ops {
		for code, count := range op.Errors {
			if code != "OK" {
				budget[code] += count
			}
		}
	}
	return budget
}
