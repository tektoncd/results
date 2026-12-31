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
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	recordname "github.com/tektoncd/results/pkg/api/server/v1alpha2/record"
	resultname "github.com/tektoncd/results/pkg/api/server/v1alpha2/result"
	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	compliancereport "github.com/tektoncd/results/test/compliance/report"
	client "github.com/tektoncd/results/test/e2e/client"
)

const complianceScratchNamespace = "compliance-scratch"

type errorClient interface {
	GetResult(context.Context, *pb.GetResultRequest, ...grpc.CallOption) (*pb.Result, error)
	CreateResult(context.Context, *pb.CreateResultRequest, ...grpc.CallOption) (*pb.Result, error)
	DeleteResult(context.Context, *pb.DeleteResultRequest, ...grpc.CallOption) (*emptypb.Empty, error)
	GetRecord(context.Context, *pb.GetRecordRequest, ...grpc.CallOption) (*pb.Record, error)
	CreateRecord(context.Context, *pb.CreateRecordRequest, ...grpc.CallOption) (*pb.Record, error)
	UpdateRecord(context.Context, *pb.UpdateRecordRequest, ...grpc.CallOption) (*pb.Record, error)
	DeleteRecord(context.Context, *pb.DeleteRecordRequest, ...grpc.CallOption) (*emptypb.Empty, error)
	ListRecords(context.Context, *pb.ListRecordsRequest, ...grpc.CallOption) (*pb.ListRecordsResponse, error)
}

type restErrorClient interface {
	GetResult(context.Context, *pb.GetResultRequest) (*pb.Result, error)
	GetRecord(context.Context, *pb.GetRecordRequest) (*pb.Record, error)
	ListRecords(context.Context, *pb.ListRecordsRequest) (*pb.ListRecordsResponse, error)
}

func checkErrors(ctx context.Context, grpcClient errorClient, restClient restErrorClient, expected *expectedDataset) []checkResult {
	return []checkResult{
		checkNotFound(ctx, grpcClient, expected),
		checkRESTNotFound(ctx, restClient, expected),
		checkAlreadyExists(ctx, grpcClient, expected),
		checkStaleEtag(ctx, grpcClient, expected),
		checkInvalidArguments(ctx, grpcClient, expected),
		checkRESTInvalidArguments(ctx, restClient, expected),
	}
}

func checkRESTInvalidArguments(ctx context.Context, client restErrorClient, expected *expectedDataset) checkResult {
	parent := firstNamespace(expected) + "/results/-"
	var differences []difference

	_, filterErr := client.ListRecords(ctx, &pb.ListRecordsRequest{Parent: parent, Filter: "("})
	differences = appendHTTPStatusDifference(differences, "malformed-filter", http.StatusBadRequest, filterErr)
	_, tokenErr := client.ListRecords(ctx, &pb.ListRecordsRequest{Parent: parent, PageToken: "not-a-valid-page-token"})
	differences = appendHTTPStatusDifference(differences, "bad-page-token", http.StatusBadRequest, tokenErr)
	return newCheckResult(compliancereport.CheckErrorsRESTInvalidArgument, differences)
}

func checkNotFound(ctx context.Context, client errorClient, expected *expectedDataset) checkResult {
	namespace := firstNamespace(expected)
	resultName := resultname.FormatName(namespace, "compliance-not-found")
	recordName := recordname.FormatName(resultName, "compliance-not-found")
	var differences []difference

	_, resultErr := client.GetResult(ctx, &pb.GetResultRequest{Name: resultName})
	differences = appendStatusDifference(differences, "get-result", codes.NotFound, resultErr)
	_, recordErr := client.GetRecord(ctx, &pb.GetRecordRequest{Name: recordName})
	differences = appendStatusDifference(differences, "get-record", codes.NotFound, recordErr)
	return newCheckResult(compliancereport.CheckErrorsNotFound, differences)
}

func checkRESTNotFound(ctx context.Context, client restErrorClient, expected *expectedDataset) checkResult {
	namespace := firstNamespace(expected)
	resultName := resultname.FormatName(namespace, "compliance-not-found")
	recordName := recordname.FormatName(resultName, "compliance-not-found")
	var differences []difference

	_, resultErr := client.GetResult(ctx, &pb.GetResultRequest{Name: resultName})
	differences = appendHTTPStatusDifference(differences, "get-result", http.StatusNotFound, resultErr)
	_, recordErr := client.GetRecord(ctx, &pb.GetRecordRequest{Name: recordName})
	differences = appendHTTPStatusDifference(differences, "get-record", http.StatusNotFound, recordErr)
	return newCheckResult(compliancereport.CheckErrorsRESTNotFound, differences)
}

func checkAlreadyExists(ctx context.Context, client errorClient, expected *expectedDataset) checkResult {
	names := make([]string, 0, len(expected.Results))
	for name := range expected.Results {
		names = append(names, name)
	}
	if len(names) == 0 {
		return newCheckResult(compliancereport.CheckErrorsAlreadyExists, []difference{{Kind: "no_expected_results"}})
	}
	sort.Strings(names)
	existing := expected.Results[names[0]]
	_, resultErr := client.CreateResult(ctx, &pb.CreateResultRequest{
		Parent: existing.Namespace,
		Result: &pb.Result{Name: existing.Name},
	})
	differences := appendStatusDifference(nil, existing.Name, codes.AlreadyExists, resultErr)

	recordNames := make([]string, 0, len(expected.Records))
	for name := range expected.Records {
		recordNames = append(recordNames, name)
	}
	if len(recordNames) == 0 {
		differences = append(differences, difference{Kind: "no_expected_records"})
		return newCheckResult(compliancereport.CheckErrorsAlreadyExists, differences)
	}
	sort.Strings(recordNames)
	existingRecord := expected.Records[recordNames[0]]
	_, recordErr := client.CreateRecord(ctx, &pb.CreateRecordRequest{
		Parent: existingRecord.ResultName,
		Record: &pb.Record{
			Name: existingRecord.Name,
			Data: &pb.Any{Type: "tekton.dev/v1.PipelineRun", Value: []byte(`{"metadata":{"name":"duplicate"}}`)},
		},
	})
	differences = appendStatusDifference(differences, existingRecord.Name, codes.AlreadyExists, recordErr)
	return newCheckResult(compliancereport.CheckErrorsAlreadyExists, differences)
}

func checkStaleEtag(ctx context.Context, client errorClient, _ *expectedDataset) (result checkResult) {
	namespace := complianceScratchNamespace
	id := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	resultName := resultname.FormatName(namespace, "compliance-"+id)
	recordName := recordname.FormatName(resultName, "compliance-"+id)
	var differences []difference
	recordCreated := false

	_, err := client.CreateResult(ctx, &pb.CreateResultRequest{
		Parent: namespace,
		Result: &pb.Result{Name: resultName},
	})
	if err != nil {
		return newCheckResult(compliancereport.CheckErrorsStaleEtag, []difference{{Kind: "setup_error", Resource: resultName, Actual: err.Error()}})
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if recordCreated {
			if _, err := client.DeleteRecord(cleanupCtx, &pb.DeleteRecordRequest{Name: recordName}); err != nil {
				differences = append(differences, difference{Kind: "cleanup_error", Resource: recordName, Actual: err.Error()})
			}
		}
		differences = append(differences, cleanupResult(cleanupCtx, client, resultName)...)
		result = newCheckResult(compliancereport.CheckErrorsStaleEtag, differences)
	}()

	created, err := client.CreateRecord(ctx, &pb.CreateRecordRequest{
		Parent: resultName,
		Record: &pb.Record{
			Name: recordName,
			Data: &pb.Any{Type: "tekton.dev/v1.PipelineRun", Value: []byte(`{"metadata":{"name":"compliance"}}`)},
		},
	})
	if err != nil {
		differences = append(differences, difference{Kind: "setup_error", Resource: recordName, Actual: err.Error()})
		return newCheckResult(compliancereport.CheckErrorsStaleEtag, differences)
	}
	recordCreated = true

	firstUpdate := proto.Clone(created).(*pb.Record)
	firstUpdate.Data.Value = []byte(`{"metadata":{"name":"compliance-updated"}}`)
	updated, err := client.UpdateRecord(ctx, &pb.UpdateRecordRequest{Record: firstUpdate, Etag: created.GetEtag()})
	if err != nil {
		differences = append(differences, difference{Kind: "setup_error", Resource: recordName + "/first-update", Actual: err.Error()})
	} else {
		staleUpdate := proto.Clone(updated).(*pb.Record)
		staleUpdate.Data.Value = []byte(`{"metadata":{"name":"compliance-stale"}}`)
		_, staleErr := client.UpdateRecord(ctx, &pb.UpdateRecordRequest{Record: staleUpdate, Etag: created.GetEtag()})
		differences = appendStatusDifference(differences, recordName, codes.FailedPrecondition, staleErr)
	}

	return newCheckResult(compliancereport.CheckErrorsStaleEtag, differences)
}

func checkInvalidArguments(ctx context.Context, client errorClient, expected *expectedDataset) checkResult {
	namespace := firstNamespace(expected)
	parent := namespace + "/results/-"
	var differences []difference

	_, filterErr := client.ListRecords(ctx, &pb.ListRecordsRequest{Parent: parent, Filter: "("})
	differences = appendStatusDifference(differences, "malformed-filter", codes.InvalidArgument, filterErr)
	_, tokenErr := client.ListRecords(ctx, &pb.ListRecordsRequest{Parent: parent, PageToken: "not-a-valid-page-token"})
	differences = appendStatusDifference(differences, "bad-page-token", codes.InvalidArgument, tokenErr)
	return newCheckResult(compliancereport.CheckErrorsInvalidArgument, differences)
}

func cleanupResult(ctx context.Context, client errorClient, name string) []difference {
	if _, err := client.DeleteResult(ctx, &pb.DeleteResultRequest{Name: name}); err != nil {
		return []difference{{Kind: "cleanup_error", Resource: name, Actual: err.Error()}}
	}
	return nil
}

func appendStatusDifference(differences []difference, resource string, want codes.Code, err error) []difference {
	got := status.Code(err)
	if got == want {
		return differences
	}
	actual := got.String()
	if err != nil {
		actual = fmt.Sprintf("%s: %v", actual, err)
	}
	return append(differences, difference{
		Kind:     "wrong_status",
		Resource: resource,
		Expected: want.String(),
		Actual:   actual,
	})
}

func appendHTTPStatusDifference(differences []difference, resource string, want int, err error) []difference {
	var httpErr *client.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == want {
		return differences
	}
	actual := "no error"
	if err != nil {
		actual = err.Error()
		if errors.As(err, &httpErr) {
			actual = fmt.Sprintf("%d: %v", httpErr.StatusCode, err)
		}
	}
	return append(differences, difference{
		Kind:     "wrong_http_status",
		Resource: resource,
		Expected: fmt.Sprint(want),
		Actual:   actual,
	})
}

func firstNamespace(expected *expectedDataset) string {
	namespaces := expected.namespaces()
	if len(namespaces) == 0 {
		return "default"
	}
	return namespaces[0]
}
