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
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tektoncd/results/test/performance/generator"
	"github.com/tektoncd/results/test/performance/manifest"
)

func TestGoldenDefinitionMatchesBruteForceTinyDataset(t *testing.T) {
	cfg := generator.Config{
		Seed:       7,
		Version:    "tiny-v1",
		Count:      7,
		Namespaces: []string{"ns-a", "ns-b"},
		LabelPool: generator.LabelPool{Keys: map[string]generator.LabelValues{
			"example.dev/component": {Values: []string{"api", "worker"}, HotCount: 1},
		}},
		Outcomes: generator.DefaultOutcomeRatios(),
		TimeWindow: generator.TimeWindow{
			Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		},
		UIDs: generator.UIDPartition{
			Space:  uuid.MustParse("33333333-3333-3333-3333-333333333333"),
			Offset: 0,
		},
		ChildTaskRuns: generator.IntRange{Min: 2, Max: 4},
	}
	g, err := generator.New(cfg, nil)
	if err != nil {
		t.Fatalf("generator.New() = %v", err)
	}
	definition, err := g.Definition()
	if err != nil {
		t.Fatalf("Definition() = %v", err)
	}

	type counts struct{ pipelineRuns, taskRuns int }
	bruteForce := map[string]counts{}
	for _, instance := range g.Stream() {
		count := bruteForce[instance.Namespace]
		count.pipelineRuns++
		count.taskRuns += len(instance.TaskRuns)
		bruteForce[instance.Namespace] = count
	}
	for namespace, want := range bruteForce {
		got := definition.PerNamespace[namespace]
		if got.PipelineRuns != want.pipelineRuns || got.TaskRuns != want.taskRuns {
			t.Errorf("namespace %q counts = %d/%d, want %d/%d", namespace, got.PipelineRuns, got.TaskRuns, want.pipelineRuns, want.taskRuns)
		}
	}
	for _, instance := range definition.Instances {
		if instance.RecordContentHash == "" {
			t.Errorf("instance %q has an empty PipelineRun hash", instance.UID)
		}
		if len(instance.ChildContentHash) != len(instance.ChildRecords) {
			t.Errorf("instance %q child hashes = %d, want %d", instance.UID, len(instance.ChildContentHash), len(instance.ChildRecords))
		}
	}
}

func TestBuildExpectedRestrictsWrittenDefinitionToSendLog(t *testing.T) {
	seed := &generator.DatasetDefinition{
		Version:     "v1",
		ContentHash: "seed-hash",
		Instances: []generator.InstanceRecord{
			testInstance("seed", "ns/results/seed", "ns/results/seed/records/seed"),
		},
	}
	live := &generator.DatasetDefinition{
		Version:     "v1",
		ContentHash: "live-hash",
		Instances: []generator.InstanceRecord{
			testInstance("live-0", "ns/results/live-0", "ns/results/live-0/records/live-0"),
			testInstance("live-1", "ns/results/live-1", "ns/results/live-1/records/live-1"),
		},
	}

	got, err := buildExpected([]*generator.DatasetDefinition{seed, live}, []manifest.Entry{{UID: "live-0"}})
	if err != nil {
		t.Fatalf("buildExpected() = %v", err)
	}
	if _, ok := got.Instances["seed"]; !ok {
		t.Error("complete seed definition was unexpectedly removed")
	}
	if _, ok := got.Instances["live-0"]; !ok {
		t.Error("written live instance was not selected")
	}
	if _, ok := got.Instances["live-1"]; ok {
		t.Error("unwritten live instance was selected")
	}
}

func TestBuildExpectedDoesNotRestrictSeedToSendLog(t *testing.T) {
	seed := &generator.DatasetDefinition{
		Version:     "v1",
		ContentHash: "seed-hash",
		Instances: []generator.InstanceRecord{
			testInstance("seed-0", "ns/results/seed-0", "ns/results/seed-0/records/seed-0"),
			testInstance("seed-1", "ns/results/seed-1", "ns/results/seed-1/records/seed-1"),
		},
	}

	got, err := buildExpected([]*generator.DatasetDefinition{seed}, []manifest.Entry{{UID: "seed-0"}})
	if err != nil {
		t.Fatalf("buildExpected() = %v", err)
	}
	if len(got.Instances) != 2 {
		t.Fatalf("seed instances = %d, want 2 despite partial send log", len(got.Instances))
	}
	if _, ok := got.Instances["seed-1"]; !ok {
		t.Error("unlogged seed instance was incorrectly removed")
	}
}

func TestLoadDefinitionsRejectsInconsistentGolden(t *testing.T) {
	path := t.TempDir() + "/invalid.json"
	definition := []byte(`{
  "version":"v1",
  "count":2,
  "content_hash":"content",
  "definition_hash":"invalid",
  "outcomes":{},
  "per_namespace":{},
  "per_label":{},
  "instances":[]
}`)
	if err := os.WriteFile(path, definition, 0o600); err != nil {
		t.Fatalf("WriteFile() = %v", err)
	}
	if _, err := loadDefinitions([]string{path}); err == nil {
		t.Fatal("loadDefinitions() accepted inconsistent count metadata")
	}
}

func TestCommittedGolden(t *testing.T) {
	definitions, err := loadDefinitions([]string{"../golden/seed-small-v5.json"})
	if err != nil {
		t.Fatalf("loadDefinitions() = %v", err)
	}
	expected, err := buildExpected(definitions, nil)
	if err != nil {
		t.Fatalf("buildExpected() = %v", err)
	}
	if expected.Version != "seed-small-v5" || len(expected.Instances) != 1000 || len(expected.Records) != 4028 {
		t.Fatalf("committed golden version/instances/records = %q/%d/%d, want seed-small-v5/1000/4028", expected.Version, len(expected.Instances), len(expected.Records))
	}
	cmd := exec.Command("go", "run", "../../performance/benchmark", "dataset", "--count", "1000", "--seed", "42", "--namespaces", "50", "--dataset-version", "seed-small-v5")
	generatedJSON, err := cmd.Output()
	if err != nil {
		t.Fatalf("regenerating committed golden: %v", err)
	}
	generated, err := generator.LoadDefinition(bytes.NewReader(generatedJSON))
	if err != nil {
		t.Fatalf("loading regenerated golden: %v", err)
	}
	committed := definitions[0]
	if generated.ContentHash != committed.ContentHash || generated.DefinitionHash != committed.DefinitionHash {
		t.Fatalf("committed golden is stale: generated hashes %s/%s, committed %s/%s", generated.ContentHash, generated.DefinitionHash, committed.ContentHash, committed.DefinitionHash)
	}
}

func testInstance(uid, resultName, recordName string) generator.InstanceRecord {
	return generator.InstanceRecord{
		Index:             0,
		UID:               uid,
		Namespace:         "ns",
		ResultName:        resultName,
		RecordName:        recordName,
		RecordContentHash: "hash-" + uid,
		ChildContentHash:  map[string]string{},
		UpdateCount:       1,
	}
}
