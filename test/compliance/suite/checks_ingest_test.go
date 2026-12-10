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

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	"github.com/tektoncd/results/test/performance/generator"
	"github.com/tektoncd/results/test/performance/manifest"
)

type staticRecordLister struct {
	records         []*pb.Record
	recordsByParent map[string][]*pb.Record
}

func TestCheckSendLogRequiresEveryExpectedOperation(t *testing.T) {
	instance := testInstance("seed-0", "ns/results/seed-0", "ns/results/seed-0/records/seed-0")
	instance.ChildRecords = []string{"ns/results/seed-0/records/child"}
	expected := &expectedDataset{
		Instances: map[string]generator.InstanceRecord{instance.UID: instance},
		SeedUIDs:  map[string]struct{}{instance.UID: {}},
		SendLog: []manifest.Entry{{
			UID:          instance.UID,
			ResultName:   instance.ResultName,
			RecordName:   instance.RecordName,
			ChildRecords: instance.ChildRecords,
			UpdateCount:  1,
			Codes:        []string{codes.OK.String()},
		}},
	}

	got := checkSendLog(expected, nil)
	if got.Passed || len(got.Differences) != 1 || got.Differences[0].Kind != "wrong_rpc_count" {
		t.Fatalf("checkSendLog() = %+v, want wrong_rpc_count", got)
	}
}

func TestCheckSendLogAcceptsExpectedErrorBudget(t *testing.T) {
	instance := testInstance("live-0", "ns/results/live-0", "ns/results/live-0/records/live-0")
	expected := &expectedDataset{
		Instances: map[string]generator.InstanceRecord{instance.UID: instance},
		SeedUIDs:  map[string]struct{}{},
		SendLog: []manifest.Entry{{
			UID:         instance.UID,
			ResultName:  instance.ResultName,
			RecordName:  instance.RecordName,
			UpdateCount: 1,
			Codes:       []string{codes.PermissionDenied.String(), codes.OK.String(), codes.OK.String(), codes.OK.String()},
		}},
	}

	got := checkSendLog(expected, []string{codes.PermissionDenied.String()})
	if !got.Passed {
		t.Fatalf("checkSendLog() = %+v, want expected fault-injection error to pass", got)
	}
}

func TestCheckSendLogAcceptsSkippedUpdatesAfterCreateFailure(t *testing.T) {
	instance := testInstance("live-1", "ns/results/live-1", "ns/results/live-1/records/live-1")
	instance.Index = 1
	instance.UpdateCount = 2
	expected := &expectedDataset{
		Instances: map[string]generator.InstanceRecord{instance.UID: instance},
		SeedUIDs:  map[string]struct{}{},
		SendLog: []manifest.Entry{{
			Index:       instance.Index,
			UID:         instance.UID,
			ResultName:  instance.ResultName,
			RecordName:  instance.RecordName,
			UpdateCount: 2,
			Codes:       []string{codes.OK.String(), codes.PermissionDenied.String(), codes.OK.String()},
		}},
	}

	got := checkSendLog(expected, []string{codes.PermissionDenied.String()})
	if !got.Passed {
		t.Fatalf("checkSendLog() = %+v, want skipped updates after CreateRecord failure to pass", got)
	}
}

func TestCheckSendLogDoesNotTrustReportedUpdateCount(t *testing.T) {
	instance := testInstance("live-1", "ns/results/live-1", "ns/results/live-1/records/live-1")
	instance.Index = 1
	instance.UpdateCount = 2
	expected := &expectedDataset{
		Instances: map[string]generator.InstanceRecord{instance.UID: instance},
		SeedUIDs:  map[string]struct{}{},
		SendLog: []manifest.Entry{{
			Index:       instance.Index,
			UID:         instance.UID,
			ResultName:  instance.ResultName,
			RecordName:  instance.RecordName,
			UpdateCount: 1,
			Codes:       []string{codes.OK.String(), codes.OK.String(), codes.OK.String(), codes.OK.String()},
		}},
	}

	got := checkSendLog(expected, nil)
	if got.Passed {
		t.Fatal("checkSendLog() trusted a self-consistent but incorrect update count")
	}
	kinds := map[string]bool{}
	for _, diff := range got.Differences {
		kinds[diff.Kind] = true
	}
	if !kinds["wrong_update_count"] || !kinds["wrong_rpc_count"] {
		t.Fatalf("checkSendLog() differences = %+v, want update and RPC count failures", got.Differences)
	}
}

func (s staticRecordLister) ListRecords(_ context.Context, request *pb.ListRecordsRequest, _ ...grpc.CallOption) (*pb.ListRecordsResponse, error) {
	if s.recordsByParent != nil {
		return &pb.ListRecordsResponse{Records: s.recordsByParent[request.GetParent()]}, nil
	}
	return &pb.ListRecordsResponse{Records: s.records}, nil
}

func TestCheckIngest(t *testing.T) {
	value := []byte(`{"metadata":{"name":"run"}}`)
	hash, err := generator.HashJSON(value)
	if err != nil {
		t.Fatalf("HashJSON() = %v", err)
	}
	name := "ns/results/result/records/run"
	expected := &expectedDataset{
		Records: map[string]expectedRecord{
			name: {Name: name, Namespace: "ns", ResultName: "ns/results/result", ContentHash: hash},
		},
		Results: map[string]expectedResult{
			"ns/results/result": {Name: "ns/results/result", Namespace: "ns"},
		},
	}

	correct := checkIngest(context.Background(), staticRecordLister{records: []*pb.Record{{
		Name: name,
		Data: &pb.Any{Value: value},
	}}}, expected)
	if !correct.Passed {
		t.Fatalf("correct ingest failed: %+v", correct.Differences)
	}

	broken := checkIngest(context.Background(), staticRecordLister{records: []*pb.Record{
		{Name: name, Data: &pb.Any{Value: []byte(`{"metadata":{"name":"stale"}}`)}},
		{Name: "ns/results/result/records/extra", Data: &pb.Any{Value: value}},
	}}, expected)
	if broken.Passed {
		t.Fatal("stale and unexpected records passed ingest compliance")
	}
	kinds := map[string]bool{}
	for _, diff := range broken.Differences {
		kinds[diff.Kind] = true
	}
	if !kinds["stale_or_corrupt"] || !kinds["unexpected"] {
		t.Fatalf("differences = %+v, want stale_or_corrupt and unexpected", broken.Differences)
	}
}

func TestCheckIngestVerifiesResultGroupingIndependently(t *testing.T) {
	value := []byte(`{"metadata":{"name":"run"}}`)
	hash, err := generator.HashJSON(value)
	if err != nil {
		t.Fatalf("HashJSON() = %v", err)
	}
	resultName := "ns/results/result"
	recordName := resultName + "/records/run"
	expected := &expectedDataset{
		Records: map[string]expectedRecord{
			recordName: {Name: recordName, Namespace: "ns", ResultName: resultName, ContentHash: hash},
		},
		Results: map[string]expectedResult{
			resultName: {Name: resultName, Namespace: "ns"},
		},
	}
	lister := staticRecordLister{recordsByParent: map[string][]*pb.Record{
		"ns/results/-": {{Name: recordName, Data: &pb.Any{Value: value}}},
		resultName:     nil,
	}}

	got := checkIngest(context.Background(), lister, expected)
	if got.Passed {
		t.Fatal("checkIngest() accepted a record missing from its Result-scoped list")
	}
	for _, diff := range got.Differences {
		if diff.Kind == "wrong_grouping" && diff.Resource == recordName {
			return
		}
	}
	t.Fatalf("checkIngest() differences = %+v, want wrong_grouping for %q", got.Differences, recordName)
}
