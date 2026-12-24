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
	"reflect"

	"github.com/sdcio/config-server/apis/config"
	"github.com/sdcio/config-server/pkg/testhelper"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func (r *TargetSnapshot) GetNamespacedName() types.NamespacedName {
	return types.NamespacedName{Namespace: r.Namespace, Name: r.Name}
}

func (r *TargetSnapshot) GetTarget() string { return config.GetTargetString(r) }

// SchemaString renders LastKnownGoodSchema as type/vendor/version, or "" when
// it is not set.
func (r *TargetSnapshot) SchemaString() string {
	if r.Spec.LastKnownGoodSchema == nil {
		return ""
	}
	return r.Spec.LastKnownGoodSchema.FileString()
}

// BuildTargetSnapshot returns a resource from an ObjectMeta and a Spec
func BuildTargetSnapshot(meta metav1.ObjectMeta, spec TargetSnapshotSpec) *TargetSnapshot {
	return &TargetSnapshot{
		TypeMeta: metav1.TypeMeta{
			APIVersion: SchemeGroupVersion.Identifier(),
			Kind:       TargetSnapshotKind,
		},
		ObjectMeta: meta,
		Spec:       spec,
	}
}

// Validate checks the snapshot's identity; see config.ValidateNamedAfterTarget.
func (r *TargetSnapshot) Validate() error {
	return config.ValidateNamedAfterTarget(r)
}

// GetTargetSnapshotFromFile is a helper for tests to use the
// examples and validate them in unit tests
func GetTargetSnapshotFromFile(path string) (*TargetSnapshot, error) {
	addToScheme := AddToScheme
	obj := &TargetSnapshot{}
	gvk := SchemeGroupVersion.WithKind(reflect.TypeOf(obj).Name())
	if err := testhelper.GetKRMResource(path, obj, gvk, addToScheme); err != nil {
		return nil, err
	}
	return obj, nil
}

// IsRevertive reports whether the entry was applied revertive: its Revertive
// setting, or the REVERTIVE default when it has none, as Config.IsRevertive.
func (r *TargetSnapshotEntry) IsRevertive() bool {
	return (&Config{Spec: ConfigSpec{Revertive: r.Revertive}}).IsRevertive()
}
