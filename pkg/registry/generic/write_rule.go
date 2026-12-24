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
	"reflect"

	"github.com/henderiw/apiserver-builder/pkg/builder/resource"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
)

// The write rule of a resource with a status subresource, as the Kubernetes
// registries enforce it:
//
//   - a write to the main resource never sets the status: Create starts from
//     an empty status and Update keeps the stored one;
//   - a write to /status only changes the status: everything else, spec and
//     metadata included, comes from the stored object.
//
// The strategies apply it after the resource's own PrepareFor* hook, so every
// resource gets it and no hook can undo it. A resource without a status
// subresource is left alone.

// clearStatus empties the status of an object that is being created.
func clearStatus(obj runtime.Object) {
	withStatus, ok := obj.(resource.ObjectWithStatusSubResource)
	if !ok {
		return
	}
	zeroStatus(withStatus.GetStatus()).CopyTo(withStatus)
}

// keepStoredStatus puts the stored status back on an object written through
// the main resource.
func keepStoredStatus(obj, old runtime.Object) {
	withStatus, ok := obj.(resource.ObjectWithStatusSubResource)
	if !ok {
		return
	}
	stored, ok := old.DeepCopyObject().(resource.ObjectWithStatusSubResource)
	if !ok {
		return
	}
	stored.GetStatus().CopyTo(withStatus)
}

// keepAllButStatus makes an object written to /status the stored object with
// the written status. Only the resourceVersion, which the update is
// conditional on, and the managedFields, which the field manager computed for
// this write, are kept from the written object.
func keepAllButStatus(obj, old runtime.Object) {
	withStatus, ok := obj.(resource.ObjectWithStatusSubResource)
	if !ok {
		return
	}
	acc, err := meta.Accessor(obj)
	if err != nil {
		return
	}
	status := withStatus.GetStatus()
	resourceVersion := acc.GetResourceVersion()
	managedFields := acc.GetManagedFields()

	// obj is a pointer the caller holds, so it is overwritten in place
	reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(old.DeepCopyObject()).Elem())

	status.CopyTo(withStatus)
	acc.SetResourceVersion(resourceVersion)
	acc.SetManagedFields(managedFields)
}

// zeroStatus returns the empty value of a status of the same type.
func zeroStatus(status resource.StatusSubResource) resource.StatusSubResource {
	t := reflect.TypeOf(status)
	if t.Kind() == reflect.Pointer {
		return reflect.New(t.Elem()).Interface().(resource.StatusSubResource)
	}
	return reflect.Zero(t).Interface().(resource.StatusSubResource)
}
