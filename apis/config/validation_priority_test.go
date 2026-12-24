/*
Copyright 2024 Nokia.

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

// A priority below 2 is rejected on update as on create, for Config and
// ConfigSet.
func TestPriorityValidatedOnCreateAndUpdate(t *testing.T) {
	ctx := context.Background()
	labels := map[string]string{TargetNameKey: "dev1"}

	cfg := func(priority int32) *Config {
		c := &Config{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", Labels: labels}}
		c.Spec.Priority = priority
		return c
	}
	if errs := (&Config{}).ValidateCreate(ctx, cfg(10)); len(errs) != 0 {
		t.Fatalf("config create, priority 10: %v", errs)
	}
	for _, p := range []int32{0, 1} {
		if errs := (&Config{}).ValidateCreate(ctx, cfg(p)); len(errs) == 0 {
			t.Errorf("config create accepted priority %d", p)
		}
		if errs := (&Config{}).ValidateUpdate(ctx, cfg(p), cfg(10)); len(errs) == 0 {
			t.Errorf("config update accepted priority %d", p)
		}
	}

	cs := func(priority int32) *ConfigSet {
		s := &ConfigSet{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default"}}
		s.Spec.Priority = priority
		s.Spec.Target.TargetSelector = &metav1.LabelSelector{}
		return s
	}
	if errs := (&ConfigSet{}).ValidateCreate(ctx, cs(10)); len(errs) != 0 {
		t.Fatalf("configset create, priority 10: %v", errs)
	}
	for _, p := range []int32{0, 1} {
		if errs := (&ConfigSet{}).ValidateCreate(ctx, cs(p)); len(errs) == 0 {
			t.Errorf("configset create accepted priority %d", p)
		}
		if errs := (&ConfigSet{}).ValidateUpdate(ctx, cs(p), cs(10)); len(errs) == 0 {
			t.Errorf("configset update accepted priority %d", p)
		}
	}
}
