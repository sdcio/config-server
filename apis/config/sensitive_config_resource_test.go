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

func TestSensitiveConfigValidateCreate(t *testing.T) {
	newSC := func(priority int64) *SensitiveConfig {
		return &SensitiveConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "default",
				Labels:    map[string]string{TargetNameKey: "dev1"},
			},
			Spec: SensitiveConfigSpec{Priority: priority},
		}
	}

	// Before this change ValidateCreate asserted obj.(*Config) and panicked for
	// every SensitiveConfig.
	if errs := (&SensitiveConfig{}).ValidateCreate(context.Background(), newSC(10)); len(errs) != 0 {
		t.Fatalf("valid SensitiveConfig rejected: %v", errs)
	}
	if errs := (&SensitiveConfig{}).ValidateCreate(context.Background(), newSC(1)); len(errs) == 0 {
		t.Fatal("priority 1 accepted, want an error")
	}

	noTarget := newSC(10)
	noTarget.Labels = nil
	if errs := (&SensitiveConfig{}).ValidateCreate(context.Background(), noTarget); len(errs) == 0 {
		t.Fatal("SensitiveConfig without a target label accepted, want an error")
	}
}
