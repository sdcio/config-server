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
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// GetTargetKey returns the Target an object is bound to: the object's own
// namespace plus the name in its TargetNameKey label.
func GetTargetKey(obj metav1.Object) (types.NamespacedName, error) {
	name := obj.GetLabels()[TargetNameKey] // reading a nil map is safe
	ns := obj.GetNamespace()
	if name == "" || ns == "" {
		return types.NamespacedName{}, fmt.Errorf("target requires namespace and label %s, got %q/%q", TargetNameKey, ns, name)
	}
	return types.NamespacedName{Namespace: ns, Name: name}, nil
}

// GetTargetString renders "<namespace>/<target>" for table output.
// Returns "" when the object has no labels (same as the old GetTarget).
func GetTargetString(obj metav1.Object) string {
	labels := obj.GetLabels()
	if len(labels) == 0 {
		return ""
	}
	return obj.GetNamespace() + "/" + labels[TargetNameKey]
}

// ValidateNamedAfterTarget checks the identity of a resource that exists once
// per Target (TargetSnapshot): it carries a valid target key and its name is
// the target's name, so there cannot be two for one target.
func ValidateNamedAfterTarget(obj metav1.Object) error {
	key, err := GetTargetKey(obj)
	if err != nil {
		return err
	}
	if obj.GetName() != key.Name {
		return fmt.Errorf("must be named after its target %q, got %q", key.Name, obj.GetName())
	}
	return nil
}

// ValidateTargetKey is the create-time check shared by all target-bound resources.
func ValidateTargetKey(obj runtime.Object) field.ErrorList {
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return field.ErrorList{field.Invalid(field.NewPath(""), obj, err.Error())}
	}
	if _, err := GetTargetKey(accessor); err != nil {
		return field.ErrorList{field.Invalid(field.NewPath("metadata", "labels"), obj, err.Error())}
	}
	return nil
}

// ValidateTargetKeyUpdate checks both objects carry a valid key and that it did not change.
func ValidateTargetKeyUpdate(obj, old runtime.Object) field.ErrorList {
	if errs := append(ValidateTargetKey(obj), ValidateTargetKey(old)...); len(errs) != 0 {
		return errs
	}
	newKey, _ := GetTargetKey(obj.(metav1.Object))
	oldKey, _ := GetTargetKey(old.(metav1.Object))
	if newKey != oldKey {
		return field.ErrorList{field.Invalid(field.NewPath("metadata", "labels"), obj,
			fmt.Sprintf("target key is immutable: old %s, new %s", oldKey, newKey))}
	}
	return nil
}
