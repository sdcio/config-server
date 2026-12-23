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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// versionsOfGroup lists the versions a client can use for group: the
// external ones the scheme knows, in priority order.
type versionsOfGroup interface {
	PrioritizedVersionsForGroup(group string) []schema.GroupVersion
}

// resetFields is what GetResetFields returns: paths, under every served
// version of the group of gv. Managed fields are tracked per version the
// client used (config.sdcio.dev/v1), never under the internal one, so the
// internal version our strategies are built from is never a key. Without a
// scheme that lists the versions, gv itself is used when it is external.
func resetFields(typer runtime.ObjectTyper, gv schema.GroupVersion, paths ...fieldpath.Path) map[fieldpath.APIVersion]*fieldpath.Set {
	var versions []schema.GroupVersion
	if s, ok := typer.(versionsOfGroup); ok {
		versions = s.PrioritizedVersionsForGroup(gv.Group)
	}
	if len(versions) == 0 && gv.Version != runtime.APIVersionInternal {
		versions = []schema.GroupVersion{gv}
	}
	fields := make(map[fieldpath.APIVersion]*fieldpath.Set, len(versions))
	for _, v := range versions {
		fields[fieldpath.APIVersion(v.String())] = fieldpath.NewSet(paths...)
	}
	return fields
}
