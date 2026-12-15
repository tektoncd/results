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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"github.com/tektoncd/results/test/performance/generator"
	"github.com/tektoncd/results/test/performance/manifest"
	"github.com/tektoncd/results/test/performance/report"
)

func loadBenchmarkEvidence(path string, definitions []*generator.DatasetDefinition, tier string, expectedCodes []string) (*report.Report, string, error) {
	value, err := os.ReadFile(path) // #nosec G304 -- report path is an explicit CLI input
	if err != nil {
		return nil, "", fmt.Errorf("reading benchmark report %q: %w", path, err)
	}
	rep, err := report.Read(bytes.NewReader(value))
	if err != nil {
		return nil, "", fmt.Errorf("decoding benchmark report %q: %w", path, err)
	}
	if err := report.Validate(rep, expectedCodes...); err != nil {
		return nil, "", fmt.Errorf("validating benchmark report %q: %w", path, err)
	}
	if len(definitions) == 0 {
		return nil, "", fmt.Errorf("at least one golden definition is required")
	}
	if rep.Meta.DatasetVersion != definitions[0].Version {
		return nil, "", fmt.Errorf("benchmark dataset version %q does not match golden version", rep.Meta.DatasetVersion)
	}
	definition := definitions[0]
	if rep.Meta.Mode == "store" {
		if len(definitions) < 2 {
			return nil, "", fmt.Errorf("benchmark mode %q requires a live golden definition", rep.Meta.Mode)
		}
		definition = definitions[1]
	}
	if rep.Meta.DatasetHash != definition.ContentHash {
		return nil, "", fmt.Errorf("benchmark dataset hash %q does not match the %s golden definition", rep.Meta.DatasetHash, rep.Meta.Mode)
	}
	if rep.Config.Count != definition.Count {
		return nil, "", fmt.Errorf("benchmark count %d does not match golden count %d", rep.Config.Count, definition.Count)
	}
	if rep.Meta.Tier != tier {
		return nil, "", fmt.Errorf("benchmark tier %q does not match requested tier %q", rep.Meta.Tier, tier)
	}
	sum := sha256.Sum256(value)
	return rep, hex.EncodeToString(sum[:]), nil
}

func validateSendLogCoverage(mode string, definitions []*generator.DatasetDefinition, entries []manifest.Entry) error {
	if len(entries) == 0 {
		return fmt.Errorf("send log is empty")
	}
	if len(definitions) == 0 {
		return fmt.Errorf("at least one golden definition is required")
	}
	definition := definitions[0]
	switch mode {
	case "load", "query":
	case "store", "mixed":
		if len(definitions) < 2 {
			return fmt.Errorf("benchmark mode %q requires a live golden definition", mode)
		}
		definition = definitions[1]
	default:
		return fmt.Errorf("unsupported benchmark mode %q", mode)
	}
	seen := make(map[string]struct{}, len(entries))
	allowed := make(map[string]struct{}, len(definition.Instances))
	for _, instance := range definition.Instances {
		allowed[instance.UID] = struct{}{}
	}
	for _, entry := range entries {
		if _, ok := allowed[entry.UID]; !ok {
			return fmt.Errorf("send log contains UID %q outside the %s golden definition", entry.UID, mode)
		}
		seen[entry.UID] = struct{}{}
	}
	if mode == "mixed" {
		return nil
	}
	var missing int
	for _, instance := range definition.Instances {
		if _, ok := seen[instance.UID]; !ok {
			missing++
		}
	}
	if missing != 0 {
		return fmt.Errorf("send log is missing %d of %d required %s instances", missing, len(definition.Instances), mode)
	}
	return nil
}
