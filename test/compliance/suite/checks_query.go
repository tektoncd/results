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
	"time"

	"google.golang.org/grpc"

	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	compliancereport "github.com/tektoncd/results/test/compliance/report"
	"github.com/tektoncd/results/test/performance/queryspec"
)

type queryClient interface {
	recordLister
	ListResults(context.Context, *pb.ListResultsRequest, ...grpc.CallOption) (*pb.ListResultsResponse, error)
}

func checkQueries(ctx context.Context, client queryClient, expected *expectedDataset) []checkResult {
	return []checkResult{
		checkRecordQueries(ctx, client, expected),
		checkResultQueries(ctx, client, expected),
	}
}

func checkRecordQueries(ctx context.Context, client recordLister, expected *expectedDataset) checkResult {
	var differences []difference
	for _, namespace := range expected.namespaces() {
		queries := []struct {
			name   string
			filter string
			want   map[string]struct{}
		}{
			{
				name:   "pipelineruns",
				filter: "data_type == PIPELINE_RUN",
				want:   expectedRecordSet(expected, namespace, false),
			},
			{
				name:   "taskruns",
				filter: "data_type == TASK_RUN",
				want:   expectedRecordSet(expected, namespace, true),
			},
			{
				name:   "pipelineruns-by-label",
				filter: queryspec.PipelineRunsByLabelFilter,
				want:   expectedRecordSetByLabel(expected, namespace, queryspec.ComponentLabelKey, queryspec.ComponentLabelValue),
			},
		}
		for _, query := range queries {
			records, err := listAllRecords(ctx, client, namespace+"/results/-", query.filter, 1000)
			resource := namespace + "/" + query.name
			if err != nil {
				differences = append(differences, difference{Kind: "api_error", Resource: resource, Actual: err.Error()})
				continue
			}
			got := make([]string, 0, len(records))
			for _, record := range records {
				got = append(got, record.GetName())
			}
			differences = append(differences, compareNames(resource, query.want, got)...)
		}
	}
	return newCheckResult(compliancereport.CheckQueryRecordContent, differences)
}

func expectedRecordSetByLabel(expected *expectedDataset, namespace, key, value string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, instance := range expected.Instances {
		if instance.Namespace == namespace && instance.Labels[key] == value {
			set[instance.RecordName] = struct{}{}
		}
	}
	return set
}

func checkResultQueries(ctx context.Context, client queryClient, expected *expectedDataset) checkResult {
	var differences []difference
	for _, namespace := range expected.namespaces() {
		all := map[string]struct{}{}
		succeeded := map[string]struct{}{}
		recent := map[string]struct{}{}
		for name, result := range expected.Results {
			if result.Namespace != namespace {
				continue
			}
			all[name] = struct{}{}
			if result.Outcome == "succeeded" {
				succeeded[name] = struct{}{}
			}
			endTime, err := time.Parse(time.RFC3339, result.EndTime)
			if err == nil && endTime.After(queryspec.RecentResultsAfter) {
				recent[name] = struct{}{}
			}
		}

		queries := []struct {
			name   string
			filter string
			want   map[string]struct{}
		}{
			{name: "all", want: all},
			{name: "succeeded", filter: "summary.status == SUCCESS", want: succeeded},
			{name: "recent", filter: queryspec.RecentResultsFilter, want: recent},
		}
		for _, query := range queries {
			results, err := listAllResults(ctx, client, namespace, query.filter, 1000)
			resource := namespace + "/" + query.name
			if err != nil {
				differences = append(differences, difference{Kind: "api_error", Resource: resource, Actual: err.Error()})
				continue
			}
			got := make([]string, 0, len(results))
			for _, result := range results {
				got = append(got, result.GetName())
			}
			differences = append(differences, compareNames(resource, query.want, got)...)
		}
	}
	return newCheckResult(compliancereport.CheckQueryResultContent, differences)
}

func checkPagination(ctx context.Context, client recordLister, expected *expectedDataset, pageSizes []int32) checkResult {
	var differences []difference
	if len(expected.Records) == 0 {
		return newCheckResult(compliancereport.CheckQueryPagination, []difference{{Kind: "no_expected_records"}})
	}
	want := make(map[string]struct{}, len(expected.Records))
	for name := range expected.Records {
		want[name] = struct{}{}
	}
	for _, pageSize := range pageSizes {
		resource := fmt.Sprintf("all-namespaces/page-size-%d", pageSize)
		first, err := listAllRecords(ctx, client, "-/results/-", "", pageSize)
		if err != nil {
			differences = append(differences, difference{Kind: "api_error", Resource: resource, Actual: err.Error()})
			continue
		}
		second, err := listAllRecords(ctx, client, "-/results/-", "", pageSize)
		if err != nil {
			differences = append(differences, difference{Kind: "api_error", Resource: resource + "/repeat", Actual: err.Error()})
			continue
		}
		firstNames := recordNames(first)
		secondNames := recordNames(second)
		differences = append(differences, compareNames(resource, want, firstNames)...)
		if fmt.Sprint(firstNames) != fmt.Sprint(secondNames) {
			differences = append(differences, difference{
				Kind:     "unstable_order",
				Resource: resource,
				Expected: fmt.Sprint(firstNames),
				Actual:   fmt.Sprint(secondNames),
			})
		}
	}
	return newCheckResult(compliancereport.CheckQueryPagination, differences)
}

func expectedRecordSet(expected *expectedDataset, namespace string, children bool) map[string]struct{} {
	set := map[string]struct{}{}
	for _, instance := range expected.Instances {
		if instance.Namespace != namespace {
			continue
		}
		if children {
			for _, name := range instance.ChildRecords {
				set[name] = struct{}{}
			}
		} else {
			set[instance.RecordName] = struct{}{}
		}
	}
	return set
}

func compareNames(resource string, want map[string]struct{}, got []string) []difference {
	var differences []difference
	seen := map[string]int{}
	for _, name := range got {
		seen[name]++
		if seen[name] > 1 {
			differences = append(differences, difference{Kind: "duplicate", Resource: name})
		}
	}
	for name := range want {
		if seen[name] == 0 {
			differences = append(differences, difference{Kind: "missing", Resource: name})
		}
	}
	for name := range seen {
		if _, ok := want[name]; !ok {
			differences = append(differences, difference{Kind: "unexpected", Resource: name})
		}
	}
	if len(want) != len(got) {
		differences = append(differences, difference{
			Kind:     "wrong_count",
			Resource: resource,
			Expected: fmt.Sprint(len(want)),
			Actual:   fmt.Sprint(len(got)),
		})
	}
	return differences
}

func recordNames(records []*pb.Record) []string {
	names := make([]string, 0, len(records))
	for _, record := range records {
		names = append(names, record.GetName())
	}
	return names
}

func listAllResults(ctx context.Context, client queryClient, parent, filter string, pageSize int32) ([]*pb.Result, error) {
	const maxPages = 100000
	var results []*pb.Result
	token := ""
	seenTokens := map[string]struct{}{}
	for page := 0; page < maxPages; page++ {
		response, err := client.ListResults(ctx, &pb.ListResultsRequest{
			Parent:    parent,
			Filter:    filter,
			PageSize:  pageSize,
			PageToken: token,
		})
		if err != nil {
			return nil, err
		}
		results = append(results, response.GetResults()...)
		next := response.GetNextPageToken()
		if next == "" {
			return results, nil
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
