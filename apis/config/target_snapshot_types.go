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
	"reflect"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TargetSnapshotSpec records, per target, what was last applied successfully.
// It is the one record of it: change detection compares against it, and
// config recovery replays it when a target's datastore is recreated.
//
// Written by the controller after a successful transaction; users do not
// author it.
type TargetSnapshotSpec struct {
	// Configs maps a Config name (in the snapshot's namespace) to what was
	// last applied for it.
	// +optional
	Configs map[string]TargetSnapshotEntry `json:"configs,omitempty" protobuf:"bytes,1,rep,name=configs"`

	// LastKnownGoodSchema identifies the schema the configs were last applied
	// with.
	// +optional
	LastKnownGoodSchema *ConfigStatusLastKnownGoodSchema `json:"lastKnownGoodSchema,omitempty" protobuf:"bytes,2,opt,name=lastKnownGoodSchema"`
}

// TargetSnapshotEntry is what was last applied for one Config: the config
// that was sent, and the settings it was sent with. For a Config with vars
// the config is the resolved one, from its SensitiveConfig; for the others it
// is the spec.
//
// Only Payload can be secret. The other fields are in clear so the controller
// can detect changes without opening it.
type TargetSnapshotEntry struct {
	// UID of the Config the entry was recorded for. An entry whose UID is not
	// the Config's is not used: a Config recreated with the same name is a
	// new Config.
	UID types.UID `json:"uid" protobuf:"bytes,1,opt,name=uid,casttype=k8s.io/apimachinery/pkg/types.UID"`
	// Generation is the Config generation that was applied.
	Generation int64 `json:"generation,omitempty" protobuf:"varint,2,opt,name=generation"`
	// ConfigHash is the SHA-256 (hex) of the Config spec that was applied, as
	// returned by ConfigSpec.GetHash.
	ConfigHash string `json:"configHash" protobuf:"bytes,3,opt,name=configHash"`
	// Lifecycle, Priority and Revertive are the settings the config was
	// applied with, so recovery replays it the same way.
	// +optional
	Lifecycle *Lifecycle `json:"lifecycle,omitempty" protobuf:"bytes,4,opt,name=lifecycle"`
	// +optional
	Priority int64 `json:"priority,omitempty" protobuf:"varint,5,opt,name=priority"`
	// +optional
	Revertive *bool `json:"revertive,omitempty" protobuf:"varint,6,opt,name=revertive"`
	// Payload holds the JSON-marshaled []ConfigBlob that was applied. It is
	// encrypted with the keyring when one is mounted, and kept in clear (an
	// empty keyID) without one. Without a keyring a Config with vars is never
	// applied, so an entry in clear holds a Config spec, which is no secret.
	Payload EncryptedPayload `json:"payload" protobuf:"bytes,7,opt,name=payload"`
	// SensitivePaths holds the keyless XPaths of the leaves whose value came
	// from a variable, as the SensitiveConfig had them. Only a Config with
	// vars has them, so an entry in clear never does.
	// +optional
	SensitivePaths []string `json:"sensitivePaths,omitempty" protobuf:"bytes,8,rep,name=sensitivePaths"`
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
