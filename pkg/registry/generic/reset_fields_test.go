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

package generic

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

type noVersions struct{ runtime.ObjectTyper }

// The reset fields are keyed by the served versions, never by the internal
// one the strategies are built from.
func TestResetFields(t *testing.T) {
	internal := schema.GroupVersion{Group: "config.sdcio.dev", Version: runtime.APIVersionInternal}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersion{Group: "config.sdcio.dev", Version: "v1"}.WithKind("Thing"), &runtime.Unknown{})
	scheme.AddKnownTypeWithName(internal.WithKind("Thing"), &runtime.Unknown{})

	got := resetFields(scheme, internal, fieldpath.MakePathOrDie("spec"))
	if len(got) != 1 {
		t.Fatalf("versions = %v, want only config.sdcio.dev/v1", got)
	}
	set, ok := got["config.sdcio.dev/v1"]
	if !ok {
		t.Fatalf("no config.sdcio.dev/v1 entry in %v", got)
	}
	if !set.Has(fieldpath.MakePathOrDie("spec")) || set.Has(fieldpath.MakePathOrDie("status")) {
		t.Fatalf("set = %v, want spec only", set)
	}

	// a typer that lists no versions: an external version is used as it is,
	// the internal one never
	if got := resetFields(noVersions{}, schema.GroupVersion{Group: "g", Version: "v1"}, fieldpath.MakePathOrDie("status")); len(got) != 1 {
		t.Fatalf("external fallback = %v", got)
	}
	if got := resetFields(noVersions{}, internal, fieldpath.MakePathOrDie("status")); len(got) != 0 {
		t.Fatalf("internal version used: %v", got)
	}
}
