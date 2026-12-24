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

package generic

import (
	"context"
	"reflect"
	"testing"

	"github.com/henderiw/apiserver-builder/pkg/builder/resource"
	"github.com/sdcio/config-server/apis/condition"
	"github.com/sdcio/config-server/apis/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// object is a resource with a status subresource, as the strategies see it.
type object interface {
	resource.InternalObject
	resource.ObjectWithStatusSubResource
	metav1.Object
}

// kindCase builds objects of one kind with a given spec and status marker,
// and reads them back.
type kindCase struct {
	mk     func(spec, status string) object
	spec   func(object) any
	status func(object) *condition.ConditionedStatus
}

func conditioned(status string) condition.ConditionedStatus {
	if status == "" {
		return condition.ConditionedStatus{}
	}
	return condition.ConditionedStatus{Conditions: []condition.Condition{{Condition: metav1.Condition{Type: status}}}}
}

func kindCases() map[string]kindCase {
	deviationType := func(t string) *config.DeviationType { d := config.DeviationType(t); return &d }
	return map[string]kindCase{
		"Config": {
			mk: func(spec, status string) object {
				return &config.Config{
					Spec:   config.ConfigSpec{Lifecycle: &config.Lifecycle{DeletionPolicy: config.DeletionPolicy(spec)}},
					Status: config.ConfigStatus{ConditionedStatus: conditioned(status)},
				}
			},
			spec:   func(o object) any { return o.(*config.Config).Spec },
			status: func(o object) *condition.ConditionedStatus { return &o.(*config.Config).Status.ConditionedStatus },
		},
		"ConfigSet": {
			mk: func(spec, status string) object {
				return &config.ConfigSet{
					Spec:   config.ConfigSetSpec{Lifecycle: &config.Lifecycle{DeletionPolicy: config.DeletionPolicy(spec)}},
					Status: config.ConfigSetStatus{ConditionedStatus: conditioned(status)},
				}
			},
			spec:   func(o object) any { return o.(*config.ConfigSet).Spec },
			status: func(o object) *condition.ConditionedStatus { return &o.(*config.ConfigSet).Status.ConditionedStatus },
		},
		"Deviation": {
			mk: func(spec, status string) object {
				return &config.Deviation{
					Spec:   config.DeviationSpec{DeviationType: deviationType(spec)},
					Status: config.DeviationStatus{ConditionedStatus: conditioned(status)},
				}
			},
			spec:   func(o object) any { return o.(*config.Deviation).Spec },
			status: func(o object) *condition.ConditionedStatus { return &o.(*config.Deviation).Status.ConditionedStatus },
		},
		"Target": {
			mk: func(spec, status string) object {
				return &config.Target{
					Spec:   config.TargetSpec{Address: spec},
					Status: config.TargetStatus{ConditionedStatus: conditioned(status)},
				}
			},
			spec:   func(o object) any { return o.(*config.Target).Spec },
			status: func(o object) *condition.ConditionedStatus { return &o.(*config.Target).Status.ConditionedStatus },
		},
	}
}

// A create never sets the status.
func TestPrepareForCreateClearsStatus(t *testing.T) {
	for name, tc := range kindCases() {
		t.Run(name, func(t *testing.T) {
			obj := tc.mk("written", "written")
			(&strategy{obj: tc.mk("", "")}).PrepareForCreate(context.Background(), obj)

			if got := tc.status(obj); !reflect.DeepEqual(*got, condition.ConditionedStatus{}) {
				t.Errorf("status = %+v, want empty", *got)
			}
			if !reflect.DeepEqual(tc.spec(obj), tc.spec(tc.mk("written", ""))) {
				t.Errorf("spec = %+v, want the written one", tc.spec(obj))
			}
			if obj.GetGeneration() != 1 {
				t.Errorf("generation = %d, want 1", obj.GetGeneration())
			}
		})
	}
}

// An update through the main resource keeps the stored status and takes the
// written spec.
func TestPrepareForUpdateKeepsStoredStatus(t *testing.T) {
	for name, tc := range kindCases() {
		t.Run(name, func(t *testing.T) {
			old, obj := tc.mk("stored", "stored"), tc.mk("written", "written")
			(&strategy{obj: tc.mk("", "")}).PrepareForUpdate(context.Background(), obj, old)

			if !reflect.DeepEqual(*tc.status(obj), *tc.status(old)) {
				t.Errorf("status = %+v, want the stored %+v", *tc.status(obj), *tc.status(old))
			}
			if !reflect.DeepEqual(tc.spec(obj), tc.spec(tc.mk("written", ""))) {
				t.Errorf("spec = %+v, want the written one", tc.spec(obj))
			}

			// the stored object is not shared with the written one
			tc.status(obj).Conditions[0].Type = "changed"
			if tc.status(old).Conditions[0].Type != "stored" {
				t.Error("changing the written status changed the stored object")
			}
		})
	}
}

// A write to /status only changes the status: the spec and the metadata come
// from the stored object, except the resourceVersion the write is conditional
// on and the managedFields of the write.
func TestPrepareForStatusUpdateKeepsAllButStatus(t *testing.T) {
	now := metav1.Now()
	stored := func(o metav1.Object) {
		o.SetName("x")
		o.SetNamespace("default")
		o.SetUID("uid-stored")
		o.SetResourceVersion("5")
		o.SetGeneration(3)
		o.SetLabels(map[string]string{"stored": "label"})
		o.SetAnnotations(map[string]string{"stored": "annotation"})
		o.SetFinalizers([]string{"stored/finalizer"})
		o.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Owner", Name: "stored", UID: "uid-owner"}})
		o.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "stored"}})
	}
	written := func(o metav1.Object) {
		o.SetName("x")
		o.SetNamespace("default")
		o.SetUID("uid-written")
		o.SetResourceVersion("6")
		o.SetGeneration(99)
		o.SetLabels(map[string]string{"sneaked": "in"})
		o.SetAnnotations(map[string]string{"sneaked": "in"})
		o.SetDeletionTimestamp(&now)
		o.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "written"}})
	}

	for name, tc := range kindCases() {
		t.Run(name, func(t *testing.T) {
			old, obj := tc.mk("stored", "stored"), tc.mk("written", "written")
			stored(old)
			written(obj)
			want := old.DeepCopyObject().(object)

			(&statusStrategy{obj: tc.mk("", "")}).PrepareForUpdate(context.Background(), obj, old)

			if !reflect.DeepEqual(*tc.status(obj), *tc.status(tc.mk("", "written"))) {
				t.Errorf("status = %+v, want the written one", *tc.status(obj))
			}
			if !reflect.DeepEqual(tc.spec(obj), tc.spec(want)) {
				t.Errorf("spec = %+v, want the stored %+v", tc.spec(obj), tc.spec(want))
			}
			if got := obj.GetResourceVersion(); got != "6" {
				t.Errorf("resourceVersion = %q, want the written 6", got)
			}
			if got := obj.GetManagedFields(); len(got) != 1 || got[0].Manager != "written" {
				t.Errorf("managedFields = %+v, want the written ones", got)
			}

			// everything else in the metadata is the stored object's
			gotMeta := obj.DeepCopyObject().(object)
			gotMeta.SetResourceVersion(want.GetResourceVersion())
			gotMeta.SetManagedFields(want.GetManagedFields())
			if !reflect.DeepEqual(objectMeta(gotMeta), objectMeta(want)) {
				t.Errorf("metadata = %+v, want the stored %+v", objectMeta(gotMeta), objectMeta(want))
			}

			// the stored object is not shared with the written one
			obj.GetLabels()["stored"] = "changed"
			if old.GetLabels()["stored"] != "label" {
				t.Error("changing the written labels changed the stored object")
			}
		})
	}
}

// objectMeta returns a copy of an object's metadata.
func objectMeta(o runtime.Object) metav1.ObjectMeta {
	return *reflect.ValueOf(o).Elem().FieldByName("ObjectMeta").Addr().Interface().(*metav1.ObjectMeta)
}
