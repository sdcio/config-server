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
	"testing"

	"github.com/henderiw/apiserver-builder/pkg/builder/resource"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
)

func TestMetadataFieldLabelConversion(t *testing.T) {
	conv := MetadataFieldLabelConversion()

	for _, label := range []string{"metadata.name", "metadata.namespace"} {
		gotLabel, gotValue, err := conv(label, "x")
		if err != nil {
			t.Errorf("%s: unexpected error: %v", label, err)
		}
		if gotLabel != label || gotValue != "x" {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", label, gotLabel, gotValue, label, "x")
		}
	}

	if _, _, err := conv("spec.target", "x"); err == nil {
		t.Error("spec.target: expected an error for an unknown label")
	}
}

func TestMetadataFieldSelector(t *testing.T) {
	tests := map[string]struct {
		selector   string // "" means a nil selector
		requestNS  string // "" means no namespace in the request
		wantErr    bool
		wantFilter MetadataFilter
	}{
		"nil selector, no request namespace": {},
		"nil selector takes the request namespace": {
			requestNS:  "ns1",
			wantFilter: MetadataFilter{Namespace: "ns1"},
		},
		"name": {
			selector:   "metadata.name=a",
			wantFilter: MetadataFilter{Name: "a"},
		},
		"double equals is equality": {
			selector:   "metadata.name==a",
			wantFilter: MetadataFilter{Name: "a"},
		},
		"name with request namespace": {
			selector:   "metadata.name=a",
			requestNS:  "ns1",
			wantFilter: MetadataFilter{Name: "a", Namespace: "ns1"},
		},
		"name and namespace": {
			selector:   "metadata.name=a,metadata.namespace=ns2",
			wantFilter: MetadataFilter{Name: "a", Namespace: "ns2"},
		},
		"explicit namespace wins over the request namespace": {
			selector:   "metadata.namespace=ns2",
			requestNS:  "ns1",
			wantFilter: MetadataFilter{Namespace: "ns2"},
		},
		"not equals is rejected": {
			selector: "metadata.name!=a",
			wantErr:  true,
		},
		"empty value is rejected": {
			selector: "metadata.name=",
			wantErr:  true,
		},
		"unknown field is rejected": {
			selector: "spec.target=a",
			wantErr:  true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if tc.requestNS != "" {
				ctx = genericapirequest.WithNamespace(ctx, tc.requestNS)
			}
			var sel fields.Selector
			if tc.selector != "" {
				var err error
				sel, err = fields.ParseSelector(tc.selector)
				if err != nil {
					t.Fatalf("parse %q: %v", tc.selector, err)
				}
			}

			got, err := MetadataFieldSelector(ctx, sel)
			if tc.wantErr {
				if !apierrors.IsBadRequest(err) {
					t.Fatalf("expected a BadRequest, got %v", err)
				}
				if got != nil {
					t.Errorf("expected no filter on error, got %#v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			f, ok := got.(*MetadataFilter)
			if !ok {
				t.Fatalf("expected *MetadataFilter, got %T", got)
			}
			if *f != tc.wantFilter {
				t.Errorf("got %+v, want %+v", *f, tc.wantFilter)
			}
		})
	}
}

func TestMetadataFilter(t *testing.T) {
	obj := &Config{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns1"}}

	tests := map[string]struct {
		filter      MetadataFilter
		obj         runtime.Object
		wantExclude bool
	}{
		"empty filter keeps everything": {obj: obj},
		"matching name and namespace is kept": {
			filter: MetadataFilter{Name: "a", Namespace: "ns1"},
			obj:    obj,
		},
		"other name is excluded": {
			filter:      MetadataFilter{Name: "b"},
			obj:         obj,
			wantExclude: true,
		},
		"other namespace is excluded": {
			filter:      MetadataFilter{Namespace: "ns2"},
			obj:         obj,
			wantExclude: true,
		},
		"object without object metadata is excluded": {
			obj:         &ConfigList{},
			wantExclude: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := tc.filter.Filter(context.Background(), tc.obj); got != tc.wantExclude {
				t.Errorf("Filter() = %v, want %v (true means excluded)", got, tc.wantExclude)
			}
		})
	}
}

// Every resource in the group must use the shared selector.
func TestResourcesUseMetadataFieldSelector(t *testing.T) {
	type fieldSelectable interface {
		runtime.Object
		FieldLabelConversion() runtime.FieldLabelConversionFunc
		FieldSelector() func(context.Context, fields.Selector) (resource.Filter, error)
	}

	resources := []fieldSelectable{
		&Config{}, &ConfigSet{}, &Deviation{}, &SensitiveConfig{}, &Target{}, &TargetSnapshot{},
	}

	sel := fields.OneTermEqualSelector("metadata.name", "a")
	for _, r := range resources {
		if _, _, err := r.FieldLabelConversion()("metadata.name", "a"); err != nil {
			t.Errorf("%T: FieldLabelConversion: %v", r, err)
		}
		f, err := r.FieldSelector()(context.Background(), sel)
		if err != nil {
			t.Errorf("%T: FieldSelector: %v", r, err)
			continue
		}
		if _, ok := f.(*MetadataFilter); !ok {
			t.Errorf("%T: FieldSelector returned %T, want *MetadataFilter", r, f)
		}
	}
}
