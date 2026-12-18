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
	"reflect"
	"testing"
)

func TestFingerprint(t *testing.T) {
	// SHA-256 of "abc", hex-encoded: the one hash used for all fingerprints.
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := Fingerprint([]byte("abc")); got != want {
		t.Fatalf("Fingerprint(abc) = %s, want %s", got, want)
	}
	if Fingerprint(nil) != Fingerprint([]byte{}) {
		t.Fatal("nil and empty input fingerprint differently")
	}
}

func TestSecretKeyRef(t *testing.T) {
	if got := SecretKeyRef("creds", "password"); got != "creds/password" {
		t.Fatalf("SecretKeyRef = %q", got)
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

// GetHash is the fingerprint of the JSON encoding.
func TestConfigSpecGetHashIsFingerprintOfJSON(t *testing.T) {
	spec := varSpec("password")
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	got, err := spec.GetHash()
	if err != nil {
		t.Fatal(err)
	}
	if got != Fingerprint(raw) {
		t.Fatalf("GetHash = %s, want Fingerprint(json) = %s", got, Fingerprint(raw))
	}
}

// Every optional field of ConfigSpec must be omitempty, or adding it changes
// the fingerprint (and the legacy GetShaSum) of every existing Config. This
// pins the zero-value encoding: a new field without omitempty fails here.
func TestConfigSpecZeroValueEncoding(t *testing.T) {
	raw, err := json.Marshal(ConfigSpec{})
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range fields {
		keys = append(keys, k)
	}
	// "config" is required and has no omitempty; it is the only field allowed
	// in the encoding of a zero spec.
	if want := []string{"config"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("zero ConfigSpec encodes fields %v, want only %v: is a new optional field missing omitempty? (%s)", keys, want, raw)
	}
}