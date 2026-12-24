/*
Copyright 2026 Nokia.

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

package v1

import (
	"testing"
)

func TestExampleTargetSnapshot(t *testing.T) {
	ts, err := GetTargetSnapshotFromFile("../../../example/config/targetsnapshot.yaml")
	if err != nil {
		t.Fatalf("GetTargetSnapshotFromFile: %v", err)
	}
	if err := ts.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	entry, ok := ts.Spec.Configs["test-vars"]
	if !ok {
		t.Fatalf("configs = %v, want a test-vars entry", ts.Spec.Configs)
	}
	if entry.Payload.KeyID != "key-20261217" || string(entry.Payload.Data) != "placeholder" {
		t.Errorf("payload = %+v", entry.Payload)
	}
	if len(entry.SensitivePaths) != 1 {
		t.Errorf("sensitivePaths = %v", entry.SensitivePaths)
	}
	if got, want := ts.SchemaString(), "srl/nokia.com/24.10.1"; got != want {
		t.Errorf("SchemaString = %q, want %q", got, want)
	}
}

func TestTargetSnapshotSchemaStringNil(t *testing.T) {
	if got := (&TargetSnapshot{}).SchemaString(); got != "" {
		t.Fatalf("SchemaString without a schema = %q, want empty", got)
	}
}
