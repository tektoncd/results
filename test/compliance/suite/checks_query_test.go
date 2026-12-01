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
	"fmt"
	"strconv"
	"testing"

	"google.golang.org/grpc"

	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	"github.com/tektoncd/results/test/performance/generator"
	"github.com/tektoncd/results/test/performance/queryspec"
)

type pagedRecordLister struct {
	records []*pb.Record
}

func (p pagedRecordLister) ListRecords(_ context.Context, request *pb.ListRecordsRequest, _ ...grpc.CallOption) (*pb.ListRecordsResponse, error) {
	start := 0
	if request.GetPageToken() != "" {
		var err error
		start, err = strconv.Atoi(request.GetPageToken())
		if err != nil {
			return nil, err
		}
	}
	end := start + int(request.GetPageSize())
	if end > len(p.records) {
		end = len(p.records)
	}
	next := ""
	if end < len(p.records) {
		next = strconv.Itoa(end)
	}
	return &pb.ListRecordsResponse{Records: p.records[start:end], NextPageToken: next}, nil
}

func TestPaginationIntegrityPageSizes(t *testing.T) {
	expected := &expectedDataset{
		Instances: map[string]generator.InstanceRecord{},
		Records:   map[string]expectedRecord{},
		Results:   map[string]expectedResult{},
	}
	lister := pagedRecordLister{}
	for i := 0; i < 15; i++ {
		uid := fmt.Sprintf("uid-%02d", i)
		resultName := fmt.Sprintf("ns/results/result-%02d", i)
		recordName := resultName + "/records/record"
		expected.Instances[uid] = generator.InstanceRecord{
			UID:        uid,
			Namespace:  "ns",
			ResultName: resultName,
			RecordName: recordName,
		}
		expected.Results[resultName] = expectedResult{Name: resultName, Namespace: "ns"}
		expected.Records[recordName] = expectedRecord{Name: recordName, Namespace: "ns", ResultName: resultName}
		lister.records = append(lister.records, &pb.Record{Name: recordName})
	}

	result := checkPagination(context.Background(), lister, expected, []int32{1, 7, 100})
	if !result.Passed {
		t.Fatalf("pagination check failed: %+v", result.Differences)
	}
}

func TestCompareNamesDetectsGapAndDuplicate(t *testing.T) {
	want := map[string]struct{}{"a": {}, "b": {}}
	differences := compareNames("records", want, []string{"a", "a"})
	kinds := map[string]bool{}
	for _, diff := range differences {
		kinds[diff.Kind] = true
	}
	if !kinds["duplicate"] || !kinds["missing"] {
		t.Fatalf("differences = %+v, want duplicate and missing", differences)
	}
}

func TestExpectedRecordSetByLabel(t *testing.T) {
	expected := &expectedDataset{Instances: map[string]generator.InstanceRecord{
		"frontend": {
			UID:        "frontend",
			Namespace:  "ns",
			RecordName: "ns/results/frontend/records/frontend",
			Labels:     map[string]string{queryspec.ComponentLabelKey: queryspec.ComponentLabelValue},
		},
		"backend": {
			UID:        "backend",
			Namespace:  "ns",
			RecordName: "ns/results/backend/records/backend",
			Labels:     map[string]string{queryspec.ComponentLabelKey: "backend"},
		},
		"other-namespace": {
			UID:        "other-namespace",
			Namespace:  "other",
			RecordName: "other/results/frontend/records/frontend",
			Labels:     map[string]string{queryspec.ComponentLabelKey: queryspec.ComponentLabelValue},
		},
	}}

	got := expectedRecordSetByLabel(expected, "ns", queryspec.ComponentLabelKey, queryspec.ComponentLabelValue)
	want := "ns/results/frontend/records/frontend"
	if len(got) != 1 {
		t.Fatalf("label-matched records = %v, want only %q", got, want)
	}
	if _, ok := got[want]; !ok {
		t.Fatalf("label-matched records = %v, missing %q", got, want)
	}
}
