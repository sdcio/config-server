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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const lastApplied = `{"apiVersion":"v1","kind":"Secret","stringData":{"password":"s3cret"}}`

func secretMeta() metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:      "creds",
		Namespace: "default",
		Annotations: map[string]string{
			corev1.LastAppliedConfigAnnotation: lastApplied,
			"example.com/kept":                 "yes",
		},
		ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl-client-side-apply"}},
	}
}

// Fabian's #580 review: a Secret applied with client-side kubectl apply has its
// values in the last-applied annotation, which must not reach the cache.
func TestStripSecretMetadata(t *testing.T) {
	cases := map[string]metav1.Object{
		"typed Secret":             &corev1.Secret{ObjectMeta: secretMeta(), Data: map[string][]byte{"password": []byte("s3cret")}},
		"metadata-only (resolver)": &metav1.PartialObjectMetadata{ObjectMeta: secretMeta()},
	}
	for name, obj := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := stripSecretMetadata(obj)
			if err != nil {
				t.Fatal(err)
			}
			got := out.(metav1.Object)
			if _, found := got.GetAnnotations()[corev1.LastAppliedConfigAnnotation]; found {
				t.Error("last-applied-configuration annotation kept")
			}
			if got.GetAnnotations()["example.com/kept"] != "yes" {
				t.Error("an unrelated annotation was removed")
			}
			if len(got.GetManagedFields()) != 0 {
				t.Error("managed fields kept")
			}
		})
	}

	t.Run("data is untouched", func(t *testing.T) {
		s := &corev1.Secret{ObjectMeta: secretMeta(), Data: map[string][]byte{"password": []byte("s3cret")}}
		out, _ := stripSecretMetadata(s)
		if string(out.(*corev1.Secret).Data["password"]) != "s3cret" {
			t.Fatal("Secret data changed")
		}
	})

	t.Run("no annotations", func(t *testing.T) {
		s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "plain"}}
		if _, err := stripSecretMetadata(s); err != nil || s.Annotations != nil {
			t.Fatalf("err = %v, annotations = %v", err, s.Annotations)
		}
	})

	t.Run("not an object", func(t *testing.T) {
		in := "tombstone"
		out, err := stripSecretMetadata(in)
		if err != nil || out != in {
			t.Fatalf("got %v, %v; want the input back", out, err)
		}
	})
}

func TestCacheOptionsTransformSecrets(t *testing.T) {
	opts := CacheOptions()
	for obj, byObject := range opts.ByObject {
		if _, ok := obj.(*corev1.Secret); !ok {
			continue
		}
		if byObject.Transform == nil {
			t.Fatal("Secret cache entry has no transform")
		}
		p := &metav1.PartialObjectMetadata{ObjectMeta: secretMeta()}
		if _, err := byObject.Transform(p); err != nil {
			t.Fatal(err)
		}
		if _, found := p.Annotations[corev1.LastAppliedConfigAnnotation]; found {
			t.Fatal("transform from CacheOptions kept the annotation")
		}
		return
	}
	t.Fatal("CacheOptions has no entry for Secrets")
}
