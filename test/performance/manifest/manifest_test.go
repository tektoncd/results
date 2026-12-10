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

package manifest

import (
	"bytes"
	"testing"
)

func TestLogRoundTripIsOrdered(t *testing.T) {
	log := &Log{}
	log.Add(Entry{Index: 2, UID: "c"})
	log.Add(Entry{Index: 0, UID: "a"})
	log.Add(Entry{Index: 1, UID: "b"})

	var buffer bytes.Buffer
	if err := log.Write(&buffer); err != nil {
		t.Fatalf("Write() = %v", err)
	}
	entries, err := Read(&buffer)
	if err != nil {
		t.Fatalf("Read() = %v", err)
	}
	if len(entries) != 3 || entries[0].UID != "a" || entries[1].UID != "b" || entries[2].UID != "c" {
		t.Fatalf("round-trip entries = %+v, want index order", entries)
	}
}

func TestReadRejectsTrailingData(t *testing.T) {
	if _, err := Read(bytes.NewBufferString(`[] []`)); err == nil {
		t.Fatal("Read() accepted a second JSON value")
	}
}
