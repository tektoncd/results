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

	"github.com/tektoncd/results/test/performance/metrics"
)

func TestRunTimedDeadlineDoesNotCancelInFlightWork(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	contextErr := make(chan error, 1)
	done := make(chan struct{})
	var once sync.Once

	go func() {
		runTimed(context.Background(), 1, 20*time.Millisecond, func(ctx context.Context, _, _ int, _ *metrics.MetricSet) {
			once.Do(func() { close(started) })
			<-release
			contextErr <- ctx.Err()
		})
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed work did not start")
	}
	time.Sleep(40 * time.Millisecond)
	close(release)

	select {
	case err := <-contextErr:
		if err != nil {
			t.Fatalf("in-flight work context was canceled at the scheduling deadline: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed work did not finish")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed run did not finish")
	}
}
