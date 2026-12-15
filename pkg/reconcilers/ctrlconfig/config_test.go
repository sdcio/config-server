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
	"strings"
	"testing"

	"github.com/sdcio/config-server/pkg/keyring"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestRequireKeyRing(t *testing.T) {
	c := &ControllerConfig{}

	if c.HasKeyRing() {
		t.Fatal("HasKeyRing on an empty config")
	}
	_, err := c.RequireKeyRing("resolver")
	if err == nil {
		t.Fatal("RequireKeyRing without a keyring must fail")
	}
	for _, want := range []string{`"resolver"`, "ENABLE_RESOLVER=false", keyring.DefaultPath} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	kr, err := keyring.NewFromBytes([]byte(`{"primary":"k","keys":{"k":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`))
	if err != nil {
		t.Fatal(err)
	}
	rotation := make(chan event.GenericEvent, 1)
	c.SetKeyRing(kr, rotation)

	if !c.HasKeyRing() {
		t.Fatal("HasKeyRing after SetKeyRing")
	}
	got, err := c.RequireKeyRing("resolver")
	if err != nil || got != kr {
		t.Fatalf("RequireKeyRing = %p, %v; want %p, nil", got, err, kr)
	}
	if c.KeyRotationEvents != rotation {
		t.Fatal("KeyRotationEvents not set")
	}
}