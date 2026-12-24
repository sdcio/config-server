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
	"context"
	"fmt"

	"github.com/henderiw/apiserver-builder/pkg/builder/resource"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
)

// Field selector labels supported by every resource in this group.
const (
	fieldMetadataName      = "metadata.name"
	fieldMetadataNamespace = "metadata.namespace"
)

// MetadataFieldLabelConversion returns the field label conversion shared by all
// resources in this group: metadata.name and metadata.namespace pass through
// unchanged, any other label is rejected.
func MetadataFieldLabelConversion() runtime.FieldLabelConversionFunc {
	return func(label, value string) (internalLabel, internalValue string, err error) {
		switch label {
		case fieldMetadataName, fieldMetadataNamespace:
			return label, value, nil
		default:
			return "", "", fmt.Errorf("%q is not a known field selector", label)
		}
	}
}

// MetadataFieldSelector turns a field selector on metadata.name and
// metadata.namespace into a MetadataFilter.
//
// Only equality is supported (`=` and `==`, which fields.ParseSelector both
// turns into selection.Equals) and the value must be non-empty; anything else
// is a BadRequest. When the selector does not set metadata.namespace, the
// namespace of the request (if any) is used.
func MetadataFieldSelector(ctx context.Context, fieldSelector fields.Selector) (resource.Filter, error) {
	filter := &MetadataFilter{}

	if fieldSelector != nil {
		for _, requirement := range fieldSelector.Requirements() {
			if requirement.Operator != selection.Equals {
				return nil, apierrors.NewBadRequest(fmt.Sprintf("unsupported fieldSelector operator %q for field %q", requirement.Operator, requirement.Field))
			}
			if requirement.Value == "" {
				return nil, apierrors.NewBadRequest(fmt.Sprintf("unsupported fieldSelector value %q for field %q with operator %q", requirement.Value, requirement.Field, requirement.Operator))
			}

			switch requirement.Field {
			case fieldMetadataName:
				filter.Name = requirement.Value
			case fieldMetadataNamespace:
				filter.Namespace = requirement.Value
			default:
				return nil, apierrors.NewBadRequest(fmt.Sprintf("unknown fieldSelector field %q", requirement.Field))
			}
		}
	}

	if filter.Namespace == "" {
		if namespace, ok := genericapirequest.NamespaceFrom(ctx); ok {
			filter.Namespace = namespace
		}
	}

	return filter, nil
}

// MetadataFilter matches objects on name and namespace. An empty field
// matches any value.
//
// +k8s:deepcopy-gen=false
type MetadataFilter struct {
	// Name filters by the name of the objects
	Name string

	// Namespace filters by the namespace of the objects
	Namespace string
}

// Filter reports whether obj is EXCLUDED from the result: true drops it, false
// keeps it (resource.Filter contract). Objects without object metadata are
// always excluded.
func (r *MetadataFilter) Filter(_ context.Context, obj runtime.Object) bool {
	o, err := meta.Accessor(obj)
	if err != nil {
		return true
	}
	if r.Name != "" && o.GetName() != r.Name {
		return true
	}
	if r.Namespace != "" && o.GetNamespace() != r.Namespace {
		return true
	}
	return false
}
