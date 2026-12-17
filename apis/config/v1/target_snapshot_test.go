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

	"github.com/sdcio/config-server/apis/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func TestTargetSnapshotValidate(t *testing.T) {
	mk := func(name, target string) *TargetSnapshot {
		ts := &TargetSnapshot{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
		if target != "" {
			ts.Labels = map[string]string{config.TargetNameKey: target}
		}
		return ts
	}
	if err := mk("dev1", "dev1").Validate(); err != nil {
		t.Errorf("valid snapshot rejected: %v", err)
	}
	if err := mk("dev1", "dev2").Validate(); err == nil {
		t.Error("snapshot not named after its target accepted")
	}
	if err := mk("dev1", "").Validate(); err == nil {
		t.Error("snapshot without target label accepted")
	}
}

func TestTargetSnapshotSchemaStringNil(t *testing.T) {
	if got := (&TargetSnapshot{}).SchemaString(); got != "" {
		t.Fatalf("SchemaString without a schema = %q, want empty", got)
	}
}
