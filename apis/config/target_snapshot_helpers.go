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

// Package keyring holds the AES keys used to encrypt and decrypt SensitiveConfig
// and TargetSnapshot payloads.
//
// The keyring is sourced from a projected Secret volume rather than read through
// the Kubernetes API. That keeps reading the keyring Secret out of the
// controller's RBAC and removes any dependency on manager start ordering.
//
// The mount is optional. A missing keyring is not an error at load time; the
// reconcilers that need one assert it during SetupWithManager (see
// ctrlconfig.ControllerConfig.RequireKeyRing), so the failure names the
// reconciler instead of surfacing as a nil keyring on the first Encrypt.
//
// Rotation is driven by FileWatcher (watcher.go), which reloads the keyring in
// place when kubelet republishes the volume.
package config

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func (r *TargetSnapshot) GetNamespacedName() types.NamespacedName {
	return types.NamespacedName{Namespace: r.Namespace, Name: r.Name}
}

func (r *TargetSnapshot) GetTarget() string { return GetTargetString(r) }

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

// BuildEmptyTargetSnapshot returns an empty TargetSnapshot
func BuildEmptyTargetSnapshot() *TargetSnapshot {
	return &TargetSnapshot{
		TypeMeta: metav1.TypeMeta{
			APIVersion: SchemeGroupVersion.Identifier(),
			Kind:       TargetSnapshotKind,
		},
	}
}
