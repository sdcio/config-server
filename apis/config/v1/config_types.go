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

package v1

import (
	"reflect"

	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ConfigSpec defines the desired state of Config
type ConfigSpec struct {
	// Lifecycle determines the lifecycle policies the resource e.g. delete is orphan or delete
	// will follow
	Lifecycle *Lifecycle `json:"lifecycle,omitempty" protobuf:"bytes,1,opt,name=lifecycle"`
	// Priority defines the priority of this config
	Priority int32 `json:"priority,omitempty" protobuf:"varint,2,opt,name=priority"`
	// Revertive defines if this CR is enabled for revertive or non revertve operation
	Revertive *bool `json:"revertive,omitempty" protobuf:"varint,3,opt,name=revertive"`
	// Config defines the configuration to be applied to a target device
	// +kubebuilder:pruning:PreserveUnknownFields
	// +listType=atomic
	Config []ConfigBlob `json:"config" protobuf:"bytes,4,rep,name=config"`
	// Vars declares named variables that Config blob values reference as
	// ${vars.<name>}. A leaf value that is exactly such a reference is replaced
	// by the variable's value before the config is sent to the target.
	// Variables are how sensitive material is injected: the value is resolved
	// from a Secret, stored only encrypted (in the SensitiveConfig), and every
	// leaf it lands on is marked sensitive so the data-server redacts it.
	// A Config without variables is applied as written.
	// +optional
	// +listType=map
	// +listMapKey=name
	Vars []ConfigVar `json:"vars,omitempty" protobuf:"bytes,5,rep,name=vars"`
}

type ConfigBlob struct {
	// Path defines the path relative to which the value is applicable
	Path string `json:"path,omitempty" protobuf:"bytes,1,opt,name=config"`
	//+kubebuilder:pruning:PreserveUnknownFields
	Value runtime.RawExtension `json:"value" protobuf:"bytes,2,opt,name=value"`
}

// ConfigVar is a named variable referenced from Config blob values as
// ${vars.<name>}. Exactly one value source must be set; today the only source
// is SecretRef.
type ConfigVar struct {
	// Name identifies the variable, referenced as ${vars.<name>}.
	// Must be unique within the Config's Vars list.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_.-]+$`
	Name string `json:"name" protobuf:"bytes,1,opt,name=name"`
	// SecretRef resolves the value from a key of a Secret in the Config's
	// namespace. The value is never stored in clear. optional is not
	// supported (rejected at admission): a missing Secret fails resolution.
	// +optional
	SecretRef *corev1.SecretKeySelector `json:"secretRef,omitempty" protobuf:"bytes,2,opt,name=secretRef"`
}

// ConfigStatus defines the observed state of Config
type ConfigStatus struct {
	// ConditionedStatus provides the status of the Readiness using conditions
	// if the condition is true the other attributes in the status are meaningful
	condv1.ConditionedStatus `json:",inline" protobuf:"bytes,1,opt,name=conditionedStatus"`
	// LastKnownGoodSchema identifies the last known good schema used to apply the config successfully
	LastKnownGoodSchema *ConfigStatusLastKnownGoodSchema `json:"lastKnownGoodSchema,omitempty" protobuf:"bytes,2,opt,name=lastKnownGoodSchema"`
	// AppliedConfig defines the config applied to the target
	AppliedConfig *ConfigSpec `json:"appliedConfig,omitempty" protobuf:"bytes,3,opt,name=appliedConfig"`
	// Deviations generation used for the latest config apply
	DeviationGeneration *int64 `json:"deviationGeneration,omitempty" protobuf:"bytes,4,opt,name=deviationGeneration"`
	// LastAppliedTime is when appliedConfig was last applied to the target:
	// it moves when new content is applied and when the target is recovered
	// (the device comes back under sdc management and the config is replayed),
	// and survives failed applies. A config sent again unchanged, with other
	// configs of the target, keeps it.
	// +optional
	LastAppliedTime *metav1.Time `json:"lastAppliedTime,omitempty" protobuf:"bytes,5,opt,name=lastAppliedTime"`
}

type ConfigStatusLastKnownGoodSchema struct {
	// Schema Type
	Type string `json:"type,omitempty" protobuf:"bytes,1,opt,name=type"`
	// Schema Vendor
	Vendor string `json:"vendor,omitempty" protobuf:"bytes,2,opt,name=vendor"`
	// Schema Version
	Version string `json:"version,omitempty" protobuf:"bytes,3,opt,name=version"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:categories={sdc}

// Config defines the Schema for the Config API
type Config struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Spec   ConfigSpec   `json:"spec,omitempty" protobuf:"bytes,2,opt,name=spec"`
	Status ConfigStatus `json:"status,omitempty" protobuf:"bytes,3,opt,name=status"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// ConfigList contains a list of Configs
type ConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`
	Items           []Config `json:"items" protobuf:"bytes,2,rep,name=items"`
}

// Config type metadata.
var (
	ConfigKind = reflect.TypeOf(Config{}).Name()
)
