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
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	pb "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
)

func TestRESTClientPreservesHTTPStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "missing", http.StatusNotFound)
	}))
	defer server.Close()

	client, err := NewRESTClient(server.URL)
	if err != nil {
		t.Fatalf("NewRESTClient() = %v", err)
	}
	_, err = client.GetResult(context.Background(), &pb.GetResultRequest{Name: "default/results/missing"})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("GetResult() error = %T %v, want *HTTPError", err, err)
	}
	if httpErr.StatusCode != http.StatusNotFound {
		t.Fatalf("HTTP status = %d, want %d", httpErr.StatusCode, http.StatusNotFound)
	}
}
