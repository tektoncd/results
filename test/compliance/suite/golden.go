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
	"fmt"
	"os"
	"sort"

	"github.com/tektoncd/results/test/performance/generator"
	"github.com/tektoncd/results/test/performance/manifest"
)

type expectedRecord struct {
	Name        string
	Namespace   string
	ResultName  string
	ContentHash string
}

type expectedResult struct {
	Name      string
	Namespace string
	Outcome   string
	EndTime   string
}

type expectedDataset struct {
	Version   string
	Hash      string
	Instances map[string]generator.InstanceRecord
	SeedUIDs  map[string]struct{}
	Records   map[string]expectedRecord
	Results   map[string]expectedResult
	SendLog   []manifest.Entry
}

func loadDefinitions(paths []string) ([]*generator.DatasetDefinition, error) {
	definitions := make([]*generator.DatasetDefinition, 0, len(paths))
	for _, path := range paths {
		f, err := os.Open(path) // #nosec G304 -- golden paths are explicit CLI inputs
		if err != nil {
			return nil, fmt.Errorf("opening golden definition %q: %w", path, err)
		}
		definition, decodeErr := generator.LoadDefinition(f)
		closeErr := f.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("reading golden definition %q: %w", path, decodeErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("closing golden definition %q: %w", path, closeErr)
		}
		if err := definition.Validate(); err != nil {
			return nil, fmt.Errorf("validating golden definition %q: %w", path, err)
		}
		definitions = append(definitions, definition)
	}
	return definitions, nil
}

func loadSendLogs(paths []string) ([]manifest.Entry, error) {
	var entries []manifest.Entry
	seen := map[string]struct{}{}
	for _, path := range paths {
		f, err := os.Open(path) // #nosec G304 -- send-log paths are explicit CLI inputs
		if err != nil {
			return nil, fmt.Errorf("opening send log %q: %w", path, err)
		}
		logEntries, decodeErr := manifest.Read(f)
		closeErr := f.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("reading send log %q: %w", path, decodeErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("closing send log %q: %w", path, closeErr)
		}
		for _, entry := range logEntries {
			if _, ok := seen[entry.UID]; ok {
				return nil, fmt.Errorf("UID %q appears in more than one send-log entry", entry.UID)
			}
			seen[entry.UID] = struct{}{}
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

func buildExpected(definitions []*generator.DatasetDefinition, sendLog []manifest.Entry) (*expectedDataset, error) {
	if len(definitions) == 0 {
		return nil, fmt.Errorf("at least one golden definition is required")
	}

	version := definitions[0].Version
	logUIDs := make(map[string]struct{}, len(sendLog))
	for _, entry := range sendLog {
		logUIDs[entry.UID] = struct{}{}
	}

	expected := &expectedDataset{
		Version:   version,
		Instances: map[string]generator.InstanceRecord{},
		SeedUIDs:  map[string]struct{}{},
		Records:   map[string]expectedRecord{},
		Results:   map[string]expectedResult{},
		SendLog:   sendLog,
	}
	knownUIDs := map[string]struct{}{}
	expected.Hash = definitions[0].ContentHash

	for definitionIndex, definition := range definitions {
		if definition.Version != version {
			return nil, fmt.Errorf("golden dataset versions differ: %q and %q", version, definition.Version)
		}

		for _, instance := range definition.Instances {
			knownUIDs[instance.UID] = struct{}{}
			if definitionIndex == 0 {
				expected.SeedUIDs[instance.UID] = struct{}{}
			}
			// The first definition is the complete seed dataset. Later
			// definitions are live write ranges and include only instances the
			// timed writer actually attempted, as recorded in the send log.
			if definitionIndex > 0 {
				if _, ok := logUIDs[instance.UID]; !ok {
					continue
				}
			}
			if err := expected.addInstance(instance); err != nil {
				return nil, err
			}
		}
	}

	for uid := range logUIDs {
		if _, ok := knownUIDs[uid]; !ok {
			return nil, fmt.Errorf("send-log UID %q is absent from all golden definitions", uid)
		}
	}

	return expected, nil
}

func (e *expectedDataset) addInstance(instance generator.InstanceRecord) error {
	if instance.RecordContentHash == "" {
		return fmt.Errorf("golden instance %q is missing its record content hash", instance.UID)
	}
	if _, ok := e.Instances[instance.UID]; ok {
		return fmt.Errorf("duplicate golden UID %q", instance.UID)
	}
	if _, ok := e.Results[instance.ResultName]; ok {
		return fmt.Errorf("duplicate golden Result %q", instance.ResultName)
	}
	if _, ok := e.Records[instance.RecordName]; ok {
		return fmt.Errorf("duplicate golden Record %q", instance.RecordName)
	}

	e.Instances[instance.UID] = instance
	e.Results[instance.ResultName] = expectedResult{
		Name:      instance.ResultName,
		Namespace: instance.Namespace,
		Outcome:   instance.Outcome,
		EndTime:   instance.EndTime,
	}
	e.Records[instance.RecordName] = expectedRecord{
		Name:        instance.RecordName,
		Namespace:   instance.Namespace,
		ResultName:  instance.ResultName,
		ContentHash: instance.RecordContentHash,
	}
	for _, name := range instance.ChildRecords {
		hash := instance.ChildContentHash[name]
		if hash == "" {
			return fmt.Errorf("golden child Record %q is missing its content hash", name)
		}
		if _, ok := e.Records[name]; ok {
			return fmt.Errorf("duplicate golden Record %q", name)
		}
		e.Records[name] = expectedRecord{
			Name:        name,
			Namespace:   instance.Namespace,
			ResultName:  instance.ResultName,
			ContentHash: hash,
		}
	}
	return nil
}

func (e *expectedDataset) namespaces() []string {
	set := map[string]struct{}{}
	for _, result := range e.Results {
		set[result.Namespace] = struct{}{}
	}
	namespaces := make([]string, 0, len(set))
	for namespace := range set {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	return namespaces
}
