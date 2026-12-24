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
	"context"
	"fmt"
	"strings"

	"github.com/henderiw/apiserver-builder/pkg/builder/resource"
	"github.com/henderiw/apiserver-store/pkg/generic/registry"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/registry/rest"
)

const (
	SensitiveConfigPlural   = "sensitiveconfigs"
	SensitiveConfigSingular = "sensitiveconfig"
)

var (
	SensitiveConfigShortNames = []string{}
	SensitiveConfigCategories = []string{"sdc", "knet"}
)

// +k8s:deepcopy-gen=false
var _ resource.InternalObject = &SensitiveConfig{}
var _ resource.ObjectList = &SensitiveConfigList{}

func (SensitiveConfig) GetGroupVersionResource() schema.GroupVersionResource {
	return schema.GroupVersionResource{
		Group:    SchemeGroupVersion.Group,
		Version:  SchemeGroupVersion.Version,
		Resource: SensitiveConfigPlural,
	}
}

// IsStorageVersion returns true -- Config is used as the internal version.
// IsStorageVersion implements resource.Object
func (SensitiveConfig) IsStorageVersion() bool {
	return true
}

// NamespaceScoped returns true to indicate Fortune is a namespaced resource.
// NamespaceScoped implements resource.Object
func (SensitiveConfig) NamespaceScoped() bool {
	return true
}

// GetObjectMeta implements resource.Object
// GetObjectMeta implements resource.Object
func (r *SensitiveConfig) GetObjectMeta() *metav1.ObjectMeta {
	return &r.ObjectMeta
}

// GetSingularName returns the singular name of the resource
// GetSingularName implements resource.Object
func (SensitiveConfig) GetSingularName() string {
	return SensitiveConfigSingular
}

// GetShortNames returns the shortnames for the resource
// GetShortNames implements resource.Object
func (SensitiveConfig) GetShortNames() []string {
	return SensitiveConfigShortNames
}

// GetCategories return the categories of the resource
// GetCategories implements resource.Object
func (SensitiveConfig) GetCategories() []string {
	return SensitiveConfigCategories
}

// New return an empty resource
// New implements resource.Object
func (SensitiveConfig) New() runtime.Object {
	return &SensitiveConfig{}
}

// NewList return an empty resourceList
// NewList implements resource.Object
func (SensitiveConfig) NewList() runtime.Object {
	return &SensitiveConfigList{}
}

// IsEqual returns a bool indicating if the desired state of both resources is equal or not
func (r *SensitiveConfig) IsEqual(ctx context.Context, obj, old runtime.Object) bool {
	newobj := obj.(*SensitiveConfig)
	oldobj := old.(*SensitiveConfig)

	if !apiequality.Semantic.DeepEqual(oldobj.ObjectMeta, newobj.ObjectMeta) {
		return false
	}
	// if equal we also test the spec
	return apiequality.Semantic.DeepEqual(oldobj.Spec, newobj.Spec)
}

// GetListMeta returns the ListMeta
// GetListMeta implements the resource.ObjectList
func (r *SensitiveConfigList) GetListMeta() *metav1.ListMeta {
	return &r.ListMeta
}

// TableConvertor return the table format of the resource
func (r *SensitiveConfig) TableConvertor() func(gr schema.GroupResource) rest.TableConvertor {
	return func(gr schema.GroupResource) rest.TableConvertor {
		return registry.NewTableConverter(
			gr,
			func(obj runtime.Object) []interface{} {
				sensitiveConfig, ok := obj.(*SensitiveConfig)
				if !ok {
					return nil
				}
				return []interface{}{
					fmt.Sprintf("%s.%s/%s", strings.ToLower(SensitiveConfigKind), GroupName, sensitiveConfig.Name),
					sensitiveConfig.Spec.Priority,
					sensitiveConfig.GetTarget(),
					sensitiveConfig.Spec.Payload.KeyID,
					len(sensitiveConfig.Spec.SensitivePaths),
				}
			},
			[]metav1.TableColumnDefinition{
				{Name: "Name", Type: "string"},
				{Name: "Priority", Type: "integer"},
				{Name: "Target", Type: "string"},
				{Name: "KeyID", Type: "string"},
				{Name: "Sensitive Paths", Type: "integer"},
			},
		)
	}
}

// FieldLabelConversion is the schema conversion function for normalizing the FieldSelector for the resource
func (r *SensitiveConfig) FieldLabelConversion() runtime.FieldLabelConversionFunc {
	return MetadataFieldLabelConversion()
}

// FieldSelector filters lists on metadata.name and metadata.namespace.
func (r *SensitiveConfig) FieldSelector() func(ctx context.Context, fieldSelector fields.Selector) (resource.Filter, error) {
	return MetadataFieldSelector
}

func (r *SensitiveConfig) PrepareForCreate(ctx context.Context, obj runtime.Object) {}

func (r *SensitiveConfig) PrepareForUpdate(ctx context.Context, obj, old runtime.Object) {}

// ValidateCreate checks a SensitiveConfig as the resolver writes it: target
// label, owning Config and payload shape. The Config's own rules (priority,
// vars) were checked when the Config was admitted.
func (r *SensitiveConfig) ValidateCreate(ctx context.Context, obj runtime.Object) field.ErrorList {
	allErrs := ValidateTargetKey(obj)
	allErrs = append(allErrs, ValidateSensitiveConfig(obj.(*SensitiveConfig))...)
	return allErrs
}

func (r *SensitiveConfig) ValidateUpdate(ctx context.Context, obj, old runtime.Object) field.ErrorList {
	allErrs := ValidateTargetKeyUpdate(obj, old)
	allErrs = append(allErrs, ValidateSensitiveConfig(obj.(*SensitiveConfig))...)
	return allErrs
}
