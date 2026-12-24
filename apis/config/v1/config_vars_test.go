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

package v1

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestExampleConfigVars(t *testing.T) {
	cfg, err := GetConfigFromFile("../../../example/config/config_vars.yaml")
	if err != nil {
		t.Fatalf("GetConfigFromFile: %v", err)
	}
	if !cfg.Spec.HasVars() {
		t.Fatal("HasVars = false, want true")
	}
	if len(cfg.Spec.Vars) != 1 {
		t.Fatalf("len(Vars) = %d, want 1", len(cfg.Spec.Vars))
	}
	v := cfg.Spec.Vars[0]
	if v.Name != "admin-password" || v.SecretRef == nil ||
		v.SecretRef.Name != "device-credentials" || v.SecretRef.Key != "password" {
		t.Fatalf("unexpected var: %+v", v)
	}
}

func varSpec(secretKey string) ConfigSpec {
	return ConfigSpec{
		Priority: 10,
		Config: []ConfigBlob{{
			Path:  "/",
			Value: runtime.RawExtension{Raw: []byte(`{"password":"${vars.pw}"}`)},
		}},
		Vars: []ConfigVar{{
			Name: "pw",
			SecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "creds"},
				Key:                  secretKey,
			},
		}},
	}
}
