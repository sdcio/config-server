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

package config

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTargetSnapshotValidateCreate(t *testing.T) {
	mk := func(name, target string) *TargetSnapshot {
		ts := &TargetSnapshot{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
		if target != "" {
			ts.Labels = map[string]string{TargetNameKey: target}
		}
		return ts
	}
	ctx := context.Background()
	if errs := (&TargetSnapshot{}).ValidateCreate(ctx, mk("dev1", "dev1")); len(errs) != 0 {
		t.Fatalf("valid snapshot rejected: %v", errs)
	}
	if errs := (&TargetSnapshot{}).ValidateCreate(ctx, mk("dev1", "dev2")); len(errs) == 0 {
		t.Fatal("snapshot not named after its target accepted")
	}
	if errs := (&TargetSnapshot{}).ValidateCreate(ctx, mk("dev1", "")); len(errs) == 0 {
		t.Fatal("snapshot without target label accepted")
	}
	// The table view must not panic on a snapshot without a schema.
	if got := mk("dev1", "dev1").SchemaString(); got != "" {
		t.Fatalf("SchemaString = %q, want empty", got)
	}
}
