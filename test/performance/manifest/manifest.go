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

// Package manifest defines the benchmark send log consumed by compliance
// checks after load, store, and mixed runs.
package manifest

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sync"
)

// Entry records the API operations attempted for one generated instance.
type Entry struct {
	Index        int      `json:"index"`
	UID          string   `json:"uid"`
	ResultName   string   `json:"result_name"`
	RecordName   string   `json:"record_name"`
	ChildRecords []string `json:"child_records"`
	UpdateCount  int      `json:"update_count"`
	Codes        []string `json:"codes"`
}

// Log is a concurrency-safe collection of send-log entries.
type Log struct {
	mu      sync.Mutex
	entries []Entry
}

// Add appends an entry.
func (l *Log) Add(entry Entry) {
	l.mu.Lock()
	l.entries = append(l.entries, entry)
	l.mu.Unlock()
}

// Entries returns a stable copy ordered by generator index.
func (l *Log) Entries() []Entry {
	l.mu.Lock()
	entries := slices.Clone(l.entries)
	l.mu.Unlock()
	slices.SortFunc(entries, func(a, b Entry) int { return a.Index - b.Index })
	return entries
}

// Write emits the log as indented JSON.
func (l *Log) Write(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(l.Entries())
}

// Read decodes a send log.
func Read(r io.Reader) ([]Entry, error) {
	var entries []Entry
	decoder := json.NewDecoder(r)
	if err := decoder.Decode(&entries); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("send log contains more than one JSON value")
		}
		return nil, fmt.Errorf("reading trailing send-log data: %w", err)
	}
	slices.SortFunc(entries, func(a, b Entry) int { return a.Index - b.Index })
	return entries, nil
}
