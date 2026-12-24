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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdcio/config-server/pkg/keyring"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// fakeAdder records what SetupKeyRing registers, in place of a manager.
type fakeAdder struct {
	added []manager.Runnable
	err   error
}

func (f *fakeAdder) Add(r manager.Runnable) error {
	if f.err != nil {
		return f.err
	}
	f.added = append(f.added, r)
	return nil
}

// testHashKey is the hashKey of every keyring writeRing writes.
var testHashKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))

// writeRing writes a keyring file whose keys are all 32 bytes. Each key is
// derived from its ID, so an ID keeps the same key material across writes: the
// keyring rejects a reload that changes the key behind an existing ID.
func writeRing(t *testing.T, path, primary string, ids ...string) {
	t.Helper()
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		k := sha256.Sum256([]byte(id))
		keys = append(keys, fmt.Sprintf("%q:%q", id, base64.StdEncoding.EncodeToString(k[:])))
	}
	raw := fmt.Sprintf(`{"primary":%q,"keys":{%s},"hashKey":%q}`, primary, strings.Join(keys, ","), testHashKey)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSetupKeyRingNotMounted(t *testing.T) {
	c := &ControllerConfig{}
	mgr := &fakeAdder{}

	if err := c.SetupKeyRing(context.Background(), mgr, filepath.Join(t.TempDir(), "missing", keyring.DataKey)); err != nil {
		t.Fatalf("SetupKeyRing: %v", err)
	}
	if len(mgr.added) != 0 {
		t.Fatalf("registered %d runnables without a keyring", len(mgr.added))
	}
	if c.KeyRotationEvents() != nil {
		t.Fatal("KeyRotationEvents is non-nil without a keyring")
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
}

func TestSetupKeyRingMalformed(t *testing.T) {
	path := filepath.Join(t.TempDir(), keyring.DataKey)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &ControllerConfig{}
	mgr := &fakeAdder{}

	if err := c.SetupKeyRing(context.Background(), mgr, path); err == nil {
		t.Fatal("SetupKeyRing accepted a malformed keyring")
	}
	if len(mgr.added) != 0 {
		t.Fatal("watcher registered for a malformed keyring")
	}
	if _, err := c.RequireKeyRing("resolver"); err == nil {
		t.Fatal("keyring installed despite the load error")
	}
}

func TestSetupKeyRingAddFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), keyring.DataKey)
	writeRing(t, path, "key-1", "key-1")
	c := &ControllerConfig{}

	if err := c.SetupKeyRing(context.Background(), &fakeAdder{err: errors.New("boom")}, path); err == nil {
		t.Fatal("SetupKeyRing ignored a failed mgr.Add")
	}
	if _, err := c.RequireKeyRing("resolver"); err == nil {
		t.Fatal("keyring installed although the watcher was not registered")
	}
}

func TestSetupKeyRingLoadsAndWiresRotation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), keyring.DataKey)
	writeRing(t, path, "key-1", "key-1")
	c := &ControllerConfig{}
	mgr := &fakeAdder{}

	if err := c.SetupKeyRing(ctx, mgr, path); err != nil {
		t.Fatalf("SetupKeyRing: %v", err)
	}

	// The watcher is registered with the manager, on the same keyring.
	kr, err := c.RequireKeyRing("resolver")
	if err != nil {
		t.Fatalf("RequireKeyRing: %v", err)
	}
	if len(mgr.added) != 1 {
		t.Fatalf("registered %d runnables, want 1", len(mgr.added))
	}
	w, ok := mgr.added[0].(*keyring.FileWatcher)
	if !ok || w.KeyRing != kr {
		t.Fatalf("registered %T, want a *keyring.FileWatcher on the loaded keyring", mgr.added[0])
	}

	events := c.KeyRotationEvents()
	if events == nil {
		t.Fatal("KeyRotationEvents is nil with a keyring")
	}
	select {
	case <-events:
		t.Fatal("event without a rotation")
	default:
	}

	// Two rotations before the sweep runs coalesce into one pending event.
	writeRing(t, path, "key-2", "key-1", "key-2")
	if err := kr.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	writeRing(t, path, "key-3", "key-2", "key-3")
	if err := kr.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		if ev.Object == nil {
			t.Fatal("rotation event has a nil object")
		}
	default:
		t.Fatal("no event after a rotation")
	}
	select {
	case <-events:
		t.Fatal("rotations were not coalesced")
	default:
	}

	// Once drained, the next rotation is delivered again.
	writeRing(t, path, "key-4", "key-3", "key-4")
	if err := kr.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-events:
	default:
		t.Fatal("no event for a rotation after the sweep drained the channel")
	}
}

// Fabian's #580 review: each caller gets its own channel, and every one of them
// receives every rotation. With a single shared channel, two consumers would
// split the rotations between them.
func TestKeyRotationEventsPerCaller(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), keyring.DataKey)
	writeRing(t, path, "key-1", "key-1")
	c := &ControllerConfig{}
	if err := c.SetupKeyRing(ctx, &fakeAdder{}, path); err != nil {
		t.Fatalf("SetupKeyRing: %v", err)
	}
	kr, err := c.RequireKeyRing("resolver")
	if err != nil {
		t.Fatal(err)
	}

	resolver, snapshots := c.KeyRotationEvents(), c.KeyRotationEvents()
	if resolver == snapshots {
		t.Fatal("two callers got the same channel")
	}

	received := func(ch <-chan event.GenericEvent) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	writeRing(t, path, "key-2", "key-1", "key-2")
	if err := kr.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if !received(resolver) || !received(snapshots) {
		t.Fatal("a rotation did not reach every subscriber")
	}

	// A subscriber that has not drained its event does not hold up the others.
	writeRing(t, path, "key-3", "key-2", "key-3")
	if err := kr.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if !received(resolver) {
		t.Fatal("resolver missed the second rotation")
	}
	writeRing(t, path, "key-4", "key-3", "key-4")
	if err := kr.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if !received(resolver) {
		t.Fatal("resolver missed the third rotation while snapshots was behind")
	}
	if !received(snapshots) {
		t.Fatal("snapshots lost its pending rotation")
	}
	if received(snapshots) {
		t.Fatal("snapshots got two events; rotations should coalesce while one is pending")
	}
}
