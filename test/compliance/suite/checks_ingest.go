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
	"slices"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	compliancereport "github.com/tektoncd/results/test/compliance/report"
	"github.com/tektoncd/results/test/performance/generator"
)

type recordLister interface {
	ListRecords(context.Context, *pb.ListRecordsRequest, ...grpc.CallOption) (*pb.ListRecordsResponse, error)
}

func checkIngest(ctx context.Context, client recordLister, expected *expectedDataset) checkResult {
	var differences []difference
	actual := map[string]*pb.Record{}

	for _, namespace := range expected.namespaces() {
		records, err := listAllRecords(ctx, client, namespace+"/results/-", "", 1000)
		if err != nil {
			differences = append(differences, difference{
				Kind:     "api_error",
				Resource: namespace,
				Actual:   err.Error(),
			})
			continue
		}
		for _, record := range records {
			if _, duplicate := actual[record.GetName()]; duplicate {
				differences = append(differences, difference{Kind: "duplicate", Resource: record.GetName()})
				continue
			}
			actual[record.GetName()] = record
		}
	}

	for name, want := range expected.Records {
		got, ok := actual[name]
		if !ok {
			differences = append(differences, difference{Kind: "missing", Resource: name})
			continue
		}
		hash, err := generator.HashJSON(got.GetData().GetValue())
		if err != nil {
			differences = append(differences, difference{
				Kind:     "invalid_json",
				Resource: name,
				Actual:   err.Error(),
			})
		} else if hash != want.ContentHash {
			differences = append(differences, difference{
				Kind:     "stale_or_corrupt",
				Resource: name,
				Expected: want.ContentHash,
				Actual:   hash,
			})
		}
	}

	for name := range actual {
		if _, ok := expected.Records[name]; !ok {
			differences = append(differences, difference{Kind: "unexpected", Resource: name})
		}
	}
	differences = append(differences, checkRecordGrouping(ctx, client, expected)...)

	return newCheckResult(compliancereport.CheckIngestCompleteness, differences)
}

func checkRecordGrouping(ctx context.Context, client recordLister, expected *expectedDataset) []difference {
	resultNames := make([]string, 0, len(expected.Results))
	for name := range expected.Results {
		resultNames = append(resultNames, name)
	}
	slices.Sort(resultNames)

	var differences []difference
	for _, resultName := range resultNames {
		records, err := listAllRecords(ctx, client, resultName, "", 1000)
		if err != nil {
			differences = append(differences, difference{Kind: "api_error", Resource: resultName, Actual: err.Error()})
			continue
		}
		got := make([]string, 0, len(records))
		want := map[string]struct{}{}
		for name, record := range expected.Records {
			if record.ResultName == resultName {
				want[name] = struct{}{}
			}
		}
		for _, record := range records {
			got = append(got, record.GetName())
		}
		for _, diff := range compareNames(resultName, want, got) {
			diff.Kind = "wrong_grouping"
			differences = append(differences, diff)
		}
	}
	return differences
}

func checkSendLog(expected *expectedDataset, expectedCodes []string) checkResult {
	var differences []difference
	var actualCodes []string
	seen := make(map[string]struct{}, len(expected.SendLog))
	seedLogPresent := false
	for _, entry := range expected.SendLog {
		seen[entry.UID] = struct{}{}
		if _, ok := expected.SeedUIDs[entry.UID]; ok {
			seedLogPresent = true
		}
		instance, ok := expected.Instances[entry.UID]
		if !ok {
			differences = append(differences, difference{Kind: "unknown_uid", Resource: entry.UID})
			continue
		}
		if entry.Index != instance.Index {
			differences = append(differences, difference{
				Kind:     "wrong_index",
				Resource: entry.UID,
				Expected: fmt.Sprint(instance.Index),
				Actual:   fmt.Sprint(entry.Index),
			})
		}
		if entry.ResultName != instance.ResultName {
			differences = append(differences, difference{
				Kind:     "wrong_result_name",
				Resource: entry.UID,
				Expected: instance.ResultName,
				Actual:   entry.ResultName,
			})
		}
		if entry.RecordName != instance.RecordName {
			differences = append(differences, difference{
				Kind:     "wrong_record_name",
				Resource: entry.UID,
				Expected: instance.RecordName,
				Actual:   entry.RecordName,
			})
		}
		wantChildren := slices.Clone(instance.ChildRecords)
		gotChildren := slices.Clone(entry.ChildRecords)
		slices.Sort(wantChildren)
		slices.Sort(gotChildren)
		if !slices.Equal(wantChildren, gotChildren) {
			differences = append(differences, difference{
				Kind:     "wrong_child_records",
				Resource: entry.UID,
				Expected: fmt.Sprint(wantChildren),
				Actual:   fmt.Sprint(gotChildren),
			})
		}
		wantUpdateCount := instance.UpdateCount
		if entry.UpdateCount != wantUpdateCount {
			differences = append(differences, difference{
				Kind:     "wrong_update_count",
				Resource: entry.UID,
				Expected: fmt.Sprint(wantUpdateCount),
				Actual:   fmt.Sprint(entry.UpdateCount),
			})
		}
		wantCodeCount := 3 + len(instance.ChildRecords)
		// CreateRecord is the second RPC. If it fails, storeInstance has no
		// record (or etag) to update, so the declared update RPCs are skipped.
		if len(entry.Codes) < 2 || entry.Codes[1] == codes.OK.String() {
			wantCodeCount += wantUpdateCount
		}
		if len(entry.Codes) != wantCodeCount {
			differences = append(differences, difference{
				Kind:     "wrong_rpc_count",
				Resource: entry.UID,
				Expected: fmt.Sprint(wantCodeCount),
				Actual:   fmt.Sprint(len(entry.Codes)),
			})
		}
		for _, code := range entry.Codes {
			if code != codes.OK.String() {
				actualCodes = append(actualCodes, code)
			}
		}
	}
	if seedLogPresent {
		for uid := range expected.SeedUIDs {
			if _, ok := seen[uid]; !ok {
				differences = append(differences, difference{Kind: "missing_send_log", Resource: uid})
			}
		}
	}
	slices.Sort(actualCodes)
	wantCodes := slices.Clone(expectedCodes)
	slices.Sort(wantCodes)
	if !slices.Equal(actualCodes, wantCodes) {
		differences = append(differences, difference{
			Kind:     "wrong_rpc_error_budget",
			Expected: fmt.Sprint(wantCodes),
			Actual:   fmt.Sprint(actualCodes),
		})
	}
	return newCheckResult(compliancereport.CheckIngestSendLogErrors, differences)
}

func listAllRecords(ctx context.Context, client recordLister, parent, filter string, pageSize int32) ([]*pb.Record, error) {
	const maxPages = 100000
	var records []*pb.Record
	token := ""
	seenTokens := map[string]struct{}{}
	for page := 0; page < maxPages; page++ {
		response, err := client.ListRecords(ctx, &pb.ListRecordsRequest{
			Parent:    parent,
			Filter:    filter,
			PageSize:  pageSize,
			PageToken: token,
		})
		if err != nil {
			return nil, err
		}
		records = append(records, response.GetRecords()...)
		next := response.GetNextPageToken()
		if next == "" {
			return records, nil
		}
		if next == token {
			return nil, fmt.Errorf("pagination returned the same token %q", next)
		}
		if _, ok := seenTokens[next]; ok {
			return nil, fmt.Errorf("pagination repeated token %q", next)
		}
		seenTokens[next] = struct{}{}
		token = next
	}
	return nil, fmt.Errorf("pagination did not terminate after %d pages", maxPages)
}
