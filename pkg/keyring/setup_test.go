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

package keyring

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPath(t *testing.T) {
	cases := map[string]struct {
		set   bool
		value string
		want  string
	}{
		"unset":         {want: DefaultPath},
		"empty":         {set: true, value: "", want: DefaultPath},
		"set":           {set: true, value: "/custom/keyring.json", want: "/custom/keyring.json"},
		"set, relative": {set: true, value: "keyring.json", want: "keyring.json"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.set {
				t.Setenv(PathEnvVar, tc.value)
			} else {
				// t.Setenv registers the restore; Unsetenv then removes it.
				t.Setenv(PathEnvVar, "")
				_ = os.Unsetenv(PathEnvVar)
			}
			if got := Path(); got != tc.want {
				t.Fatalf("Path() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()

	t.Run("not mounted", func(t *testing.T) {
		kr, err := Load(filepath.Join(dir, "missing", DataKey))
		if err != nil || kr != nil {
			t.Fatalf("Load = %v, %v; want nil, nil", kr, err)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		path := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		kr, err := Load(path)
		if err == nil || kr != nil {
			t.Fatalf("Load = %v, %v; want nil, error", kr, err)
		}
	})

	t.Run("valid", func(t *testing.T) {
		path := filepath.Join(dir, DataKey)
		if err := os.WriteFile(path, ringJSON(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)}), 0o600); err != nil {
			t.Fatal(err)
		}
		kr, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if kr.PrimaryID() != "key-1" || kr.Path() != path {
			t.Fatalf("primary = %q, path = %q", kr.PrimaryID(), kr.Path())
		}
	})
}