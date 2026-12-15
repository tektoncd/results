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
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
)

type blockingMixedClient struct {
	pb.ResultsClient
	started    chan struct{}
	release    chan struct{}
	contextErr chan error
	once       sync.Once
}

type blockingMixedReadClient struct {
	pb.ResultsClient
	started    chan struct{}
	release    chan struct{}
	contextErr chan error
	once       sync.Once
}

func (c *blockingMixedClient) CreateResult(ctx context.Context, request *pb.CreateResultRequest, _ ...grpc.CallOption) (*pb.Result, error) {
	c.once.Do(func() { close(c.started) })
	<-c.release
	c.contextErr <- ctx.Err()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return request.GetResult(), nil
}

func (*blockingMixedClient) CreateRecord(_ context.Context, request *pb.CreateRecordRequest, _ ...grpc.CallOption) (*pb.Record, error) {
	record := request.GetRecord()
	record.Etag = "etag"
	return record, nil
}

func (*blockingMixedClient) UpdateRecord(_ context.Context, request *pb.UpdateRecordRequest, _ ...grpc.CallOption) (*pb.Record, error) {
	return request.GetRecord(), nil
}

func (*blockingMixedClient) UpdateResult(_ context.Context, request *pb.UpdateResultRequest, _ ...grpc.CallOption) (*pb.Result, error) {
	return request.GetResult(), nil
}

func (*blockingMixedClient) ListRecords(_ context.Context, _ *pb.ListRecordsRequest, _ ...grpc.CallOption) (*pb.ListRecordsResponse, error) {
	return &pb.ListRecordsResponse{}, nil
}

func (*blockingMixedClient) ListResults(_ context.Context, _ *pb.ListResultsRequest, _ ...grpc.CallOption) (*pb.ListResultsResponse, error) {
	return &pb.ListResultsResponse{}, nil
}

func (*blockingMixedReadClient) CreateResult(_ context.Context, request *pb.CreateResultRequest, _ ...grpc.CallOption) (*pb.Result, error) {
	return request.GetResult(), nil
}

func (*blockingMixedReadClient) CreateRecord(_ context.Context, request *pb.CreateRecordRequest, _ ...grpc.CallOption) (*pb.Record, error) {
	record := request.GetRecord()
	record.Etag = "etag"
	return record, nil
}

func (*blockingMixedReadClient) UpdateRecord(_ context.Context, request *pb.UpdateRecordRequest, _ ...grpc.CallOption) (*pb.Record, error) {
	return request.GetRecord(), nil
}

func (*blockingMixedReadClient) UpdateResult(_ context.Context, request *pb.UpdateResultRequest, _ ...grpc.CallOption) (*pb.Result, error) {
	return request.GetResult(), nil
}

func (*blockingMixedReadClient) ListRecords(_ context.Context, _ *pb.ListRecordsRequest, _ ...grpc.CallOption) (*pb.ListRecordsResponse, error) {
	return &pb.ListRecordsResponse{}, nil
}

func (c *blockingMixedReadClient) ListResults(ctx context.Context, _ *pb.ListResultsRequest, _ ...grpc.CallOption) (*pb.ListResultsResponse, error) {
	c.once.Do(func() { close(c.started) })
	<-c.release
	c.contextErr <- ctx.Err()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &pb.ListResultsResponse{}, nil
}

func TestMixedDeadlineDoesNotCancelInFlightWrite(t *testing.T) {
	cfg := testRunConfig()
	cfg.Count = 1
	live, err := newGenerator(cfg, true)
	if err != nil {
		t.Fatalf("newGenerator(live) = %v", err)
	}
	seed, err := newGenerator(cfg, false)
	if err != nil {
		t.Fatalf("newGenerator(seed) = %v", err)
	}

	client := &blockingMixedClient{
		started:    make(chan struct{}),
		release:    make(chan struct{}),
		contextErr: make(chan error, 1),
	}
	done := make(chan struct{})
	go func() {
		runMixed(context.Background(), client, live, seed, mixedParams{
			Concurrency: 2,
			Duration:    20 * time.Millisecond,
			ReadRatio:   1,
			WriteRatio:  1,
			PageSize:    100,
		})
		close(done)
	}()

	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("mixed writer did not start")
	}
	time.Sleep(40 * time.Millisecond)
	close(client.release)

	select {
	case err := <-client.contextErr:
		if err != nil {
			t.Fatalf("in-flight write context was canceled at the mixed deadline: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("mixed writer did not finish")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("mixed run did not finish")
	}
}

func TestMixedDeadlineDoesNotCancelInFlightRead(t *testing.T) {
	cfg := testRunConfig()
	cfg.Count = 1
	live, err := newGenerator(cfg, true)
	if err != nil {
		t.Fatalf("newGenerator(live) = %v", err)
	}
	seed, err := newGenerator(cfg, false)
	if err != nil {
		t.Fatalf("newGenerator(seed) = %v", err)
	}

	client := &blockingMixedReadClient{
		started:    make(chan struct{}),
		release:    make(chan struct{}),
		contextErr: make(chan error, 1),
	}
	done := make(chan struct{})
	go func() {
		runMixed(context.Background(), client, live, seed, mixedParams{
			Concurrency: 2,
			Duration:    20 * time.Millisecond,
			ReadRatio:   1,
			WriteRatio:  1,
			PageSize:    100,
		})
		close(done)
	}()

	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("mixed reader did not start")
	}
	time.Sleep(40 * time.Millisecond)
	close(client.release)

	select {
	case err := <-client.contextErr:
		if err != nil {
			t.Fatalf("in-flight read context was canceled at the mixed deadline: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("mixed reader did not finish")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("mixed run did not finish")
	}
}
