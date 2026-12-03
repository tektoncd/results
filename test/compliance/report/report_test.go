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

package report

import (
	"testing"

	performancereport "github.com/tektoncd/results/test/performance/report"
)

func TestNewDerivesPassedFromChecks(t *testing.T) {
	if !New(performancereport.Meta{}, "digest", Config{}, []Check{{Name: "pass", Passed: true}}).Passed {
		t.Fatal("New() marked passing checks as failed")
	}
	if New(performancereport.Meta{}, "digest", Config{}, []Check{{Name: "fail", Passed: false}}).Passed {
		t.Fatal("New() hid a failed check")
	}
}

func TestRequiredChecksReturnsCopy(t *testing.T) {
	checks := RequiredChecks()
	checks[0] = "changed"
	if RequiredChecks()[0] == "changed" {
		t.Fatal("RequiredChecks() exposed mutable package state")
	}
}
