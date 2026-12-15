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
	"encoding/json"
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

func TestConfigSpecGetHash(t *testing.T) {
	a, b := varSpec("password"), varSpec("password")
	ha, err := a.GetHash()
	if err != nil {
		t.Fatal(err)
	}
	hb, err := b.GetHash()
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Fatal("equal specs hash differently")
	}
	if len(ha) != 64 {
		t.Fatalf("hash %q is not hex SHA-256", ha)
	}

	// Vars are an input to the resolved output, so they must be in the hash:
	// pointing a variable at another Secret key must change it.
	c := varSpec("other-key")
	hc, err := c.GetHash()
	if err != nil {
		t.Fatal(err)
	}
	if hc == ha {
		t.Fatal("changing a var's secretRef did not change the hash")
	}

	d := varSpec("password")
	d.Vars = nil
	hd, err := d.GetHash()
	if err != nil {
		t.Fatal(err)
	}
	if hd == ha {
		t.Fatal("removing vars did not change the hash")
	}
	if d.HasVars() {
		t.Fatal("HasVars = true for a spec without vars")
	}
}

// A Config without vars must serialize exactly as before vars existed, so
// GetShaSum and stored appliedConfig comparisons are unaffected on upgrade.
func TestConfigSpecWithoutVarsOmitsField(t *testing.T) {
	spec := varSpec("password")
	spec.Vars = nil
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	// Check the top-level keys, not the raw string: blob values may contain
	// ${vars.<name>} references.
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["vars"]; ok {
		t.Fatalf("spec without vars marshals a vars field: %s", raw)
	}

	// And with vars set, the field is present.
	raw, err = json.Marshal(varSpec("password"))
	if err != nil {
		t.Fatal(err)
	}
	fields = map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["vars"]; !ok {
		t.Fatalf("spec with vars does not marshal a vars field: %s", raw)
	}
}