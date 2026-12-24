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

package ctrlconfig

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CacheOptions returns the manager's cache options.
//
// Secrets are cached without kubectl's last-applied-configuration annotation
// and without managed fields. A client-side kubectl apply copies the whole
// object it applied into that annotation, data and stringData included, so
// otherwise the metadata of such a Secret carries its values. The resolver
// watches the metadata of every Secret, so its cache would hold the values it
// is meant to keep out, and so would anyone who can read Secret metadata
// through it.
//
// The transform covers the metadata-only informer (the resolver's
// WatchesMetadata) and the typed one (reconcilers that Watch corev1.Secret)
// alike: controller-runtime routes every informer of a GVK through the same
// per-GVK cache. Nothing in the controller reads either field from a cached
// Secret, and nothing writes a cached Secret back, so no annotation is lost on
// the server.
func CacheOptions() cache.Options {
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}: {Transform: stripSecretMetadata},
		},
	}
}

// stripSecretMetadata removes the last-applied-configuration annotation and
// the managed fields from a Secret before it is stored in the cache. It gets a
// *corev1.Secret from typed informers and a *metav1.PartialObjectMetadata from
// metadata-only ones; anything without object metadata is passed through.
func stripSecretMetadata(in any) (any, error) {
	obj, ok := in.(metav1.Object)
	if !ok {
		return in, nil
	}
	if annotations := obj.GetAnnotations(); annotations != nil {
		if _, found := annotations[corev1.LastAppliedConfigAnnotation]; found {
			delete(annotations, corev1.LastAppliedConfigAnnotation)
			obj.SetAnnotations(annotations)
		}
	}
	obj.SetManagedFields(nil)
	return in, nil
}
