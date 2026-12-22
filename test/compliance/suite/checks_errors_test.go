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
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	client "github.com/tektoncd/results/test/e2e/client"
)

type invalidArgumentRESTClient struct{}

type staleEtagClient struct {
	cancel             context.CancelFunc
	resultParent       string
	recordParent       string
	updateCalls        int
	cleanupWasCanceled bool
}

func (c *staleEtagClient) GetResult(context.Context, *pb.GetResultRequest, ...grpc.CallOption) (*pb.Result, error) {
	return nil, status.Error(codes.NotFound, "not found")
}

func (c *staleEtagClient) CreateResult(_ context.Context, request *pb.CreateResultRequest, _ ...grpc.CallOption) (*pb.Result, error) {
	c.resultParent = request.GetParent()
	return request.GetResult(), nil
}

func (c *staleEtagClient) DeleteResult(ctx context.Context, _ *pb.DeleteResultRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	c.cleanupWasCanceled = c.cleanupWasCanceled || ctx.Err() != nil
	return &emptypb.Empty{}, nil
}

func (c *staleEtagClient) GetRecord(context.Context, *pb.GetRecordRequest, ...grpc.CallOption) (*pb.Record, error) {
	return nil, status.Error(codes.NotFound, "not found")
}

func (c *staleEtagClient) CreateRecord(_ context.Context, request *pb.CreateRecordRequest, _ ...grpc.CallOption) (*pb.Record, error) {
	c.recordParent = request.GetParent()
	record := request.GetRecord()
	record.Etag = "etag-1"
	return record, nil
}

func (c *staleEtagClient) UpdateRecord(_ context.Context, request *pb.UpdateRecordRequest, _ ...grpc.CallOption) (*pb.Record, error) {
	c.updateCalls++
	if c.updateCalls == 1 {
		c.cancel()
		record := request.GetRecord()
		record.Etag = "etag-2"
		return record, nil
	}
	return nil, status.Error(codes.FailedPrecondition, "stale etag")
}

func (c *staleEtagClient) DeleteRecord(ctx context.Context, _ *pb.DeleteRecordRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	c.cleanupWasCanceled = c.cleanupWasCanceled || ctx.Err() != nil
	return &emptypb.Empty{}, nil
}

func (*staleEtagClient) ListRecords(context.Context, *pb.ListRecordsRequest, ...grpc.CallOption) (*pb.ListRecordsResponse, error) {
	return &pb.ListRecordsResponse{}, nil
}

func (invalidArgumentRESTClient) GetResult(context.Context, *pb.GetResultRequest) (*pb.Result, error) {
	return nil, nil
}

func (invalidArgumentRESTClient) GetRecord(context.Context, *pb.GetRecordRequest) (*pb.Record, error) {
	return nil, nil
}

func (invalidArgumentRESTClient) ListRecords(context.Context, *pb.ListRecordsRequest) (*pb.ListRecordsResponse, error) {
	return nil, &client.HTTPError{StatusCode: http.StatusBadRequest, Status: "Bad Request"}
}

func TestAppendStatusDifference(t *testing.T) {
	if got := appendStatusDifference(nil, "resource", codes.NotFound, status.Error(codes.NotFound, "missing")); len(got) != 0 {
		t.Fatalf("matching status produced differences: %+v", got)
	}
	got := appendStatusDifference(nil, "resource", codes.NotFound, status.Error(codes.Internal, "failed"))
	if len(got) != 1 || got[0].Expected != codes.NotFound.String() {
		t.Fatalf("wrong status differences = %+v", got)
	}
}

func TestAppendHTTPStatusDifference(t *testing.T) {
	err := &client.HTTPError{StatusCode: http.StatusNotFound, Status: "Not Found"}
	if got := appendHTTPStatusDifference(nil, "resource", http.StatusNotFound, err); len(got) != 0 {
		t.Fatalf("matching HTTP status produced differences: %+v", got)
	}
	got := appendHTTPStatusDifference(nil, "resource", http.StatusNotFound, &client.HTTPError{StatusCode: http.StatusInternalServerError})
	if len(got) != 1 || got[0].Expected != "404" {
		t.Fatalf("wrong HTTP status differences = %+v", got)
	}
}

func TestCheckRESTInvalidArguments(t *testing.T) {
	got := checkRESTInvalidArguments(context.Background(), invalidArgumentRESTClient{}, &expectedDataset{})
	if !got.Passed {
		t.Fatalf("checkRESTInvalidArguments() = %+v, want pass", got)
	}
}

func TestCheckStaleEtagUsesScratchNamespaceAndUncancelledCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := &staleEtagClient{cancel: cancel}

	got := checkStaleEtag(ctx, client, &expectedDataset{})
	if !got.Passed {
		t.Fatalf("checkStaleEtag() = %+v, want pass", got)
	}
	if client.resultParent != complianceScratchNamespace || !strings.HasPrefix(client.recordParent, complianceScratchNamespace+"/results/") {
		t.Fatalf("scratch parents = %q/%q, want namespace %q", client.resultParent, client.recordParent, complianceScratchNamespace)
	}
	if client.cleanupWasCanceled {
		t.Fatal("cleanup used the canceled operation context")
	}
}
