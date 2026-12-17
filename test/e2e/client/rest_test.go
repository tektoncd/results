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

package client

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
)

func TestRESTListPagination(t *testing.T) {
	const filter = `annotations["component"] == "ui & api"`
	const token = "next+/=&"
	const order = "create_time desc"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.ContentLength != 0 || query.Get("filter") != filter ||
			query.Get("page_size") != "1" || query.Get("order_by") != order {
			t.Errorf("unexpected list request: %s %s (body length %d)", r.Method, r.URL, r.ContentLength)
		}
		var field string
		switch r.URL.Path {
		case "/apis/results.tekton.dev/v1alpha2/parents/ns/results":
			field = "results"
		case "/apis/results.tekton.dev/v1alpha2/parents/ns/results/-/records":
			field = "records"
		default:
			http.NotFound(w, r)
			return
		}
		switch query.Get("page_token") {
		case "":
			fmt.Fprintf(w, `{"%s":[{"name":"first"}],"next_page_token":%q}`, field, token)
		case token:
			fmt.Fprintf(w, `{"%s":[{"name":"second"}]}`, field)
		default:
			http.Error(w, "invalid page token", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	c, err := NewRESTClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseIdleConnections()

	results := &pb.ListResultsRequest{Parent: "ns", Filter: filter, PageSize: 1, OrderBy: order}
	records := &pb.ListRecordsRequest{Parent: "ns/results/-", Filter: filter, PageSize: 1, OrderBy: order}
	for _, want := range []string{"first", "second"} {
		rs, err := c.ListResults(t.Context(), results)
		if err != nil {
			t.Fatal(err)
		}
		if len(rs.Results) != 1 || rs.Results[0].Name != want {
			t.Fatalf("ListResults returned %v, want %s", rs.Results, want)
		}
		results.PageToken = rs.NextPageToken
		recs, err := c.ListRecords(t.Context(), records)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs.Records) != 1 || recs.Records[0].Name != want {
			t.Fatalf("ListRecords returned %v, want %s", recs.Records, want)
		}
		records.PageToken = recs.NextPageToken
	}
}
