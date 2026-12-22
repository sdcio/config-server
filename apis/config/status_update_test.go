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
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// statusUpdater is a resource with a status subresource.
type statusUpdater interface {
	runtime.Object
	metav1.Object
	PrepareForStatusUpdate(ctx context.Context, obj, old runtime.Object)
}

// A write to the status subresource must not change the object's metadata:
// generation, labels, annotations, finalizers, ownerReferences and the
// deletionTimestamp all come from the stored object.
func TestPrepareForStatusUpdateKeepsStoredMetadata(t *testing.T) {
	now := metav1.Now()
	stored := func(o metav1.Object) {
		o.SetName("x")
		o.SetNamespace("default")
		o.SetGeneration(3)
		o.SetLabels(map[string]string{"stored": "label"})
		o.SetAnnotations(map[string]string{"stored": "annotation"})
		o.SetFinalizers([]string{"stored/finalizer"})
		o.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Owner", Name: "stored", UID: "uid-stored"}})
	}
	changedByStatusWrite := func(o metav1.Object) {
		o.SetGeneration(99)
		o.SetLabels(map[string]string{"sneaked": "in"})
		o.SetAnnotations(map[string]string{"sneaked": "in"})
		o.SetFinalizers(nil)
		o.SetOwnerReferences(nil)
		o.SetDeletionTimestamp(&now)
	}

	cases := map[string]func() (statusUpdater, statusUpdater){
		"Config":    func() (statusUpdater, statusUpdater) { return &Config{}, &Config{} },
		"ConfigSet": func() (statusUpdater, statusUpdater) { return &ConfigSet{}, &ConfigSet{} },
		"Deviation": func() (statusUpdater, statusUpdater) { return &Deviation{}, &Deviation{} },
		"Target":    func() (statusUpdater, statusUpdater) { return &Target{}, &Target{} },
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			old, obj := mk()
			stored(old)
			stored(obj)
			changedByStatusWrite(obj)

			obj.PrepareForStatusUpdate(context.Background(), obj, old)

			if obj.GetGeneration() != old.GetGeneration() {
				t.Errorf("generation = %d, want %d", obj.GetGeneration(), old.GetGeneration())
			}
			if !reflect.DeepEqual(obj.GetLabels(), old.GetLabels()) {
				t.Errorf("labels = %v, want %v", obj.GetLabels(), old.GetLabels())
			}
			if !reflect.DeepEqual(obj.GetAnnotations(), old.GetAnnotations()) {
				t.Errorf("annotations = %v, want %v", obj.GetAnnotations(), old.GetAnnotations())
			}
			if !reflect.DeepEqual(obj.GetFinalizers(), old.GetFinalizers()) {
				t.Errorf("finalizers = %v, want %v", obj.GetFinalizers(), old.GetFinalizers())
			}
			if !reflect.DeepEqual(obj.GetOwnerReferences(), old.GetOwnerReferences()) {
				t.Errorf("ownerReferences = %v, want %v", obj.GetOwnerReferences(), old.GetOwnerReferences())
			}
			if obj.GetDeletionTimestamp() != nil {
				t.Errorf("deletionTimestamp = %v, want none", obj.GetDeletionTimestamp())
			}
		})
	}
}
