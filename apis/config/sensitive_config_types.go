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
	"reflect"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SensitiveConfigSpec is the resolved, encrypted form of a Config that uses
// variables. It is written by the resolver and owned by the Config it is
// resolved from (same namespace and name); users do not author it.
//
// Only Payload is secret. The other fields are stored in clear so the
// controller can detect changes and transact without decrypting.
type SensitiveConfigSpec struct {
	// Lifecycle determines the lifecycle policies the resource e.g. delete is orphan or delete
	// will follow. Copied from the Config.
	Lifecycle *Lifecycle `json:"lifecycle,omitempty" protobuf:"bytes,1,opt,name=lifecycle"`
	// Priority defines the priority of this SensitiveConfig. Copied from the Config.
	Priority int64 `json:"priority,omitempty" protobuf:"varint,2,opt,name=priority"`
	// Revertive defines if this CR is enabled for revertive or non revertve operation.
	// Copied from the Config.
	Revertive *bool `json:"revertive,omitempty" protobuf:"varint,3,opt,name=revertive"`
	// Protobuf field 4 was the former user-authored config list; do not reuse it.

	// Generation is the Config generation this was resolved from.
	Generation int64 `json:"generation,omitempty" protobuf:"varint,5,opt,name=generation"`
	// ConfigHash is the SHA-256 (hex) of the Config spec this was resolved from,
	// as returned by ConfigSpec.GetHash.
	ConfigHash string `json:"configHash,omitempty" protobuf:"bytes,6,opt,name=configHash"`
	// SecretKeyHashes maps "secretName/keyName" to the keyed fingerprint
	// (HMAC-SHA256 with the keyring's hashKey, hex) of that one Secret key's
	// value, so a change to an unrelated key of the same Secret does not
	// trigger re-resolution. Keyed so that it cannot be used to test guessed
	// values without the keyring.
	SecretKeyHashes map[string]string `json:"secretKeyHashes,omitempty" protobuf:"bytes,7,rep,name=secretKeyHashes"`
	// Payload holds the encrypted, JSON-marshaled []ConfigBlob with every
	// variable reference substituted.
	Payload EncryptedPayload `json:"payload" protobuf:"bytes,8,opt,name=payload"`
	// SensitivePaths holds keyless XPaths (e.g. /interfaces/interface/hash) of
	// every leaf whose value came from a variable. They are passed to the
	// data-server so those values are redacted northbound. Not secret: they are
	// derivable from the Config spec.
	SensitivePaths []string `json:"sensitivePaths,omitempty" protobuf:"bytes,9,rep,name=sensitivePaths"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:resource:categories={sdc}

// SensitiveConfig holds the resolved, encrypted form of a Config that uses
// variables. It has no status: the outcome of resolution and of applying it is
// reported on the owning Config.
type SensitiveConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Spec SensitiveConfigSpec `json:"spec,omitempty" protobuf:"bytes,2,opt,name=spec"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// SensitiveConfigList contains a list of SensitiveConfigs
type SensitiveConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`
	Items           []SensitiveConfig `json:"items" protobuf:"bytes,2,rep,name=items"`
}

// SensitiveConfig type metadata.
var (
	SensitiveConfigKind = reflect.TypeOf(SensitiveConfig{}).Name()
)
