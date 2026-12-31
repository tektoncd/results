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

package generator

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DatasetDefinition is the machine-readable "golden" description of a generated
// dataset: what should exist after loading it through the API. It is the
// contract the compare tool (Story 02) and compliance suite (Story 03) build on
// — golden answers such as "namespace ns-07 has exactly 412 PipelineRuns, 98
// with component=frontend" are read directly from these aggregates.
type DatasetDefinition struct {
	Version        string       `json:"version"`
	Seed           int64        `json:"seed"`
	Count          int          `json:"count"`
	ContentHash    string       `json:"content_hash"`
	DefinitionHash string       `json:"definition_hash"`
	UIDRange       UIDPartition `json:"uid_range"`

	Outcomes     map[string]int             `json:"outcomes"`
	PerNamespace map[string]NamespaceCounts `json:"per_namespace"`
	PerLabel     map[string]map[string]int  `json:"per_label"`
	Instances    []InstanceRecord           `json:"instances"`
}

// NamespaceCounts aggregates the records expected under a single namespace.
type NamespaceCounts struct {
	PipelineRuns int                       `json:"pipelineruns"`
	TaskRuns     int                       `json:"taskruns"`
	ByLabel      map[string]map[string]int `json:"by_label"`
}

// InstanceRecord is the expected final state of one generated PipelineRun and
// its children, keyed by UID so it joins 1:1 with the store driver's send log.
type InstanceRecord struct {
	Index             int               `json:"index"`
	UID               string            `json:"uid"`
	Namespace         string            `json:"namespace"`
	TemplateID        string            `json:"template_id"`
	ResultName        string            `json:"result_name"`
	RecordName        string            `json:"record_name"`
	RecordContentHash string            `json:"record_content_hash"`
	ChildRecords      []string          `json:"child_records"`
	ChildContentHash  map[string]string `json:"child_content_hash"`
	Outcome           string            `json:"outcome"`
	Labels            map[string]string `json:"labels"`
	StartTime         string            `json:"start_time"`
	EndTime           string            `json:"end_time"`
	UpdateCount       int               `json:"update_count"`
}

// Definition materializes the full dataset and returns its golden definition,
// including a content hash over the canonical serialization of every instance.
func (g *Generator) Definition() (*DatasetDefinition, error) {
	d := &DatasetDefinition{
		Version:      g.cfg.Version,
		Seed:         g.cfg.Seed,
		Count:        g.cfg.Count,
		UIDRange:     g.cfg.UIDs,
		Outcomes:     map[string]int{},
		PerNamespace: map[string]NamespaceCounts{},
		PerLabel:     map[string]map[string]int{},
		Instances:    make([]InstanceRecord, 0, g.cfg.Count),
	}

	hasher := sha256.New()
	for i, inst := range g.Stream() {
		if err := hashInstance(hasher, inst); err != nil {
			return nil, fmt.Errorf("hashing instance %d: %w", i, err)
		}
		if err := d.addInstance(inst); err != nil {
			return nil, fmt.Errorf("recording instance %d: %w", i, err)
		}
	}
	d.ContentHash = hex.EncodeToString(hasher.Sum(nil))
	definitionHash, err := d.calculateDefinitionHash()
	if err != nil {
		return nil, fmt.Errorf("hashing dataset definition: %w", err)
	}
	d.DefinitionHash = definitionHash
	return d, nil
}

// addInstance folds one instance into the definition aggregates.
func (d *DatasetDefinition) addInstance(inst *Instance) error {
	d.Outcomes[string(inst.Outcome)]++

	nc := d.PerNamespace[inst.Namespace]
	if nc.ByLabel == nil {
		nc.ByLabel = map[string]map[string]int{}
	}
	nc.PipelineRuns++
	nc.TaskRuns += len(inst.TaskRuns)
	for k, v := range inst.Labels {
		if nc.ByLabel[k] == nil {
			nc.ByLabel[k] = map[string]int{}
		}
		nc.ByLabel[k][v]++
		if d.PerLabel[k] == nil {
			d.PerLabel[k] = map[string]int{}
		}
		d.PerLabel[k][v]++
	}
	d.PerNamespace[inst.Namespace] = nc

	recordHash, err := contentHash(inst.PipelineRun)
	if err != nil {
		return fmt.Errorf("hashing PipelineRun %q: %w", inst.RecordName, err)
	}
	childHashes := make(map[string]string, len(inst.TaskRuns))
	for i, taskRun := range inst.TaskRuns {
		hash, err := contentHash(taskRun)
		if err != nil {
			return fmt.Errorf("hashing TaskRun %q: %w", inst.ChildRecords[i], err)
		}
		childHashes[inst.ChildRecords[i]] = hash
	}

	d.Instances = append(d.Instances, InstanceRecord{
		Index:             inst.Index,
		UID:               inst.UID,
		Namespace:         inst.Namespace,
		TemplateID:        inst.TemplateID,
		ResultName:        inst.ResultName,
		RecordName:        inst.RecordName,
		RecordContentHash: recordHash,
		ChildRecords:      inst.ChildRecords,
		ChildContentHash:  childHashes,
		Outcome:           string(inst.Outcome),
		Labels:            inst.Labels,
		StartTime:         formatTime(inst.PipelineRun.Status.StartTime),
		EndTime:           formatTime(inst.PipelineRun.Status.CompletionTime),
		UpdateCount:       inst.UpdateCount,
	})
	return nil
}

func contentHash(object any) (string, error) {
	b, err := json.Marshal(object)
	if err != nil {
		return "", err
	}
	return HashJSON(b)
}

// HashJSON returns a SHA-256 hash of the canonical JSON representation of
// value. Canonicalization avoids false mismatches when a JSON database changes
// insignificant whitespace or object-key ordering.
func HashJSON(value []byte) (string, error) {
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return "", err
	}
	if err := requireJSONEOF(decoder); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(decoded)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// Validate checks that a loaded definition is internally consistent and has
// not been truncated or edited since it was generated.
func (d *DatasetDefinition) Validate() error {
	if d.Version == "" || d.ContentHash == "" || d.DefinitionHash == "" {
		return fmt.Errorf("version, content hash, and definition hash are required")
	}
	if d.Count != len(d.Instances) {
		return fmt.Errorf("count is %d, but definition contains %d instances", d.Count, len(d.Instances))
	}

	outcomes := map[string]int{}
	perNamespace := map[string]NamespaceCounts{}
	perLabel := map[string]map[string]int{}
	indexes := make(map[int]struct{}, len(d.Instances))
	for _, instance := range d.Instances {
		if instance.Index < 0 || instance.Index >= d.Count {
			return fmt.Errorf("instance %q has index %d outside [0, %d)", instance.UID, instance.Index, d.Count)
		}
		if _, ok := indexes[instance.Index]; ok {
			return fmt.Errorf("instance index %d appears more than once", instance.Index)
		}
		indexes[instance.Index] = struct{}{}
		if instance.RecordContentHash == "" {
			return fmt.Errorf("instance %q is missing its record content hash", instance.UID)
		}
		if instance.UpdateCount <= 0 {
			return fmt.Errorf("instance %q has non-positive update count %d", instance.UID, instance.UpdateCount)
		}
		if len(instance.ChildContentHash) != len(instance.ChildRecords) {
			return fmt.Errorf("instance %q has %d child records but %d child hashes", instance.UID, len(instance.ChildRecords), len(instance.ChildContentHash))
		}
		for _, name := range instance.ChildRecords {
			if instance.ChildContentHash[name] == "" {
				return fmt.Errorf("instance %q is missing the content hash for child %q", instance.UID, name)
			}
		}

		outcomes[instance.Outcome]++
		counts := perNamespace[instance.Namespace]
		if counts.ByLabel == nil {
			counts.ByLabel = map[string]map[string]int{}
		}
		counts.PipelineRuns++
		counts.TaskRuns += len(instance.ChildRecords)
		for key, value := range instance.Labels {
			if counts.ByLabel[key] == nil {
				counts.ByLabel[key] = map[string]int{}
			}
			counts.ByLabel[key][value]++
			if perLabel[key] == nil {
				perLabel[key] = map[string]int{}
			}
			perLabel[key][value]++
		}
		perNamespace[instance.Namespace] = counts
	}

	if !reflect.DeepEqual(d.Outcomes, outcomes) {
		return fmt.Errorf("outcome aggregates do not match instances")
	}
	if !reflect.DeepEqual(d.PerNamespace, perNamespace) {
		return fmt.Errorf("namespace aggregates do not match instances")
	}
	if !reflect.DeepEqual(d.PerLabel, perLabel) {
		return fmt.Errorf("label aggregates do not match instances")
	}
	want, err := d.calculateDefinitionHash()
	if err != nil {
		return fmt.Errorf("calculating definition hash: %w", err)
	}
	if d.DefinitionHash != want {
		return fmt.Errorf("definition hash is %q, want %q", d.DefinitionHash, want)
	}
	return nil
}

func (d *DatasetDefinition) calculateDefinitionHash() (string, error) {
	definition := *d
	definition.DefinitionHash = ""
	value, err := json.Marshal(definition)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:]), nil
}

// hashInstance writes a canonical representation of an instance into h. The
// marshaled PipelineRun/TaskRun bytes are included so any change to generated
// object content changes the hash (and therefore requires a version bump).
func hashInstance(h io.Writer, inst *Instance) error {
	canonical := struct {
		UID          string   `json:"uid"`
		Namespace    string   `json:"namespace"`
		Template     string   `json:"template"`
		Outcome      string   `json:"outcome"`
		ResultName   string   `json:"result_name"`
		RecordName   string   `json:"record_name"`
		ChildRecords []string `json:"child_records"`
		Labels       []string `json:"labels"`
		UpdateCount  int      `json:"update_count"`
	}{
		UID:          inst.UID,
		Namespace:    inst.Namespace,
		Template:     inst.TemplateID,
		Outcome:      string(inst.Outcome),
		ResultName:   inst.ResultName,
		RecordName:   inst.RecordName,
		ChildRecords: inst.ChildRecords,
		Labels:       sortedLabelPairs(inst.Labels),
		UpdateCount:  inst.UpdateCount,
	}
	enc := json.NewEncoder(h)
	if err := enc.Encode(canonical); err != nil {
		return err
	}
	prBytes, err := json.Marshal(inst.PipelineRun)
	if err != nil {
		return err
	}
	if _, err := h.Write(prBytes); err != nil {
		return err
	}
	for _, tr := range inst.TaskRuns {
		trBytes, err := json.Marshal(tr)
		if err != nil {
			return err
		}
		if _, err := h.Write(trBytes); err != nil {
			return err
		}
	}
	return nil
}

// sortedLabelPairs renders labels as a stable "k=v" slice.
func sortedLabelPairs(labels map[string]string) []string {
	pairs := make([]string, 0, len(labels))
	for k, v := range labels {
		pairs = append(pairs, k+"="+v)
	}
	sort.Strings(pairs)
	return pairs
}

func formatTime(t *metav1.Time) string {
	if t == nil {
		return ""
	}
	return t.Time.UTC().Format(time.RFC3339)
}

// WriteDefinition writes d as indented JSON.
func WriteDefinition(w io.Writer, d *DatasetDefinition) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(d)
}

// LoadDefinition reads a DatasetDefinition from JSON.
func LoadDefinition(r io.Reader) (*DatasetDefinition, error) {
	d := &DatasetDefinition{}
	decoder := json.NewDecoder(r)
	if err := decoder.Decode(d); err != nil {
		return nil, err
	}
	if err := requireJSONEOF(decoder); err != nil {
		return nil, err
	}
	return d, nil
}

func requireJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("input contains more than one JSON value")
		}
		return fmt.Errorf("reading trailing JSON data: %w", err)
	}
	return nil
}
