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
	"reflect"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TargetSnapshotSpec records, per target, what was last applied successfully.
// It is what config recovery replays when a target's datastore is recreated.
//
// Written by the controller after a successful transaction; users do not
// author it.
type TargetSnapshotSpec struct {
	// Configs maps a Config name (in the snapshot's namespace) to the resolved
	// state that was last applied for it. Each entry's payload is encrypted on
	// its own, so an entry can be compared through Payload.PlainHash without
	// decrypting.
	// +optional
	Configs map[string]SensitiveConfigSpec `json:"configs,omitempty" protobuf:"bytes,1,rep,name=configs"`

	// LastKnownGoodSchema identifies the schema the configs were last applied
	// with.
	// +optional
	LastKnownGoodSchema *ConfigStatusLastKnownGoodSchema `json:"lastKnownGoodSchema,omitempty" protobuf:"bytes,2,opt,name=lastKnownGoodSchema"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:resource:categories={sdc}

// TargetSnapshot is the last successfully applied state of one Target. There
// is one per Target, with the same name and namespace and the
// config.sdcio.dev/targetName label. It has no status.
type TargetSnapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Spec TargetSnapshotSpec `json:"spec,omitempty" protobuf:"bytes,2,opt,name=spec"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// TargetSnapshotList contains a list of TargetSnapshots
type TargetSnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`
	Items           []TargetSnapshot `json:"items" protobuf:"bytes,2,rep,name=items"`
}

// TargetSnapshot type metadata.
var (
	TargetSnapshotKind = reflect.TypeOf(TargetSnapshot{}).Name()
)
