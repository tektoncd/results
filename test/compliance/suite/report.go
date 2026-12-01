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
	"sort"

	compliancereport "github.com/tektoncd/results/test/compliance/report"
)

type difference = compliancereport.Difference
type checkResult = compliancereport.Check

func newCheckResult(name string, differences []difference) checkResult {
	sort.Slice(differences, func(i, j int) bool {
		if differences[i].Kind != differences[j].Kind {
			return differences[i].Kind < differences[j].Kind
		}
		return differences[i].Resource < differences[j].Resource
	})
	return checkResult{Name: name, Passed: len(differences) == 0, Differences: differences}
}
