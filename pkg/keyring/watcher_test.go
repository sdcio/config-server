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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// projectedVolume mimics how kubelet lays out a Secret volume:
//
//	keyring.json -> ..data/keyring.json
//	..data       -> ..<timestamp>/
//
// publish writes a new timestamped directory and renames a fresh ..data
// symlink over the old one, which is the atomic swap kubelet performs.
type projectedVolume struct {
	t   *testing.T
	dir string
	gen int
}

func newProjectedVolume(t *testing.T, raw []byte) *projectedVolume {
	t.Helper()
	v := &projectedVolume{t: t, dir: t.TempDir()}
	v.publish(raw)
	if err := os.Symlink(filepath.Join("..data", DataKey), v.path()); err != nil {
		t.Fatal(err)
	}
	return v
}

func (v *projectedVolume) path() string { return filepath.Join(v.dir, DataKey) }

func (v *projectedVolume) publish(raw []byte) {
	v.t.Helper()
	v.gen++
	ts := fmt.Sprintf("..2026_01_01_00_00_%02d.000000000", v.gen)
	if err := os.Mkdir(filepath.Join(v.dir, ts), 0o755); err != nil {
		v.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v.dir, ts, DataKey), raw, 0o400); err != nil {
		v.t.Fatal(err)
	}
	tmp := filepath.Join(v.dir, "..data_tmp")
	if err := os.Symlink(ts, tmp); err != nil {
		v.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(v.dir, "..data")); err != nil {
		v.t.Fatal(err)
	}
}

type rotation struct{ from, to string }

// startWatcher runs a FileWatcher until the test ends and returns once the
// watch is established and the seed reload has run, so a publish that follows
// cannot race startup (on kqueue that race loses the event). The poll interval
// is long so that the tests exercise the fsnotify path.
func startWatcher(t *testing.T, kr *KeyRing, interval time.Duration) <-chan rotation {
	t.Helper()
	ch := make(chan rotation, 8)
	ready := make(chan struct{})
	kr.OnRotate(func(from, to string) { ch <- rotation{from, to} })
	w := &FileWatcher{
		KeyRing:  kr,
		Interval: interval,
		ready:    func() { close(ready) },
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := w.Start(ctx); err != nil {
			t.Errorf("Start: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); wg.Wait() })

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not become ready")
	}
	return ch
}

func waitRotation(t *testing.T, ch <-chan rotation, want rotation) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("rotation = %+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for rotation %+v", want)
	}
}

func waitPrimary(t *testing.T, kr *KeyRing, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if kr.PrimaryID() == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("primary = %q, want %q", kr.PrimaryID(), want)
}

func noRotation(t *testing.T, ch <-chan rotation, wait time.Duration) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("unexpected rotation %+v", got)
	case <-time.After(wait):
	}
}

// The property that matters most: the watch must survive repeated ..data swaps.
// A watch on the file itself dies after the first swap.
func TestFileWatcherSurvivesRepeatedSymlinkSwaps(t *testing.T) {
	k1, k2, k3 := testKey(1, 32), testKey(2, 32), testKey(3, 32)
	v := newProjectedVolume(t, ringJSON(t, "key-1", map[string][]byte{"key-1": k1}))

	kr, err := NewFromFile(v.path())
	if err != nil {
		t.Fatal(err)
	}
	ch := startWatcher(t, kr, time.Hour)
	// The initial pass seeds the hash and must not report a rotation.
	noRotation(t, ch, 300*time.Millisecond)

	v.publish(ringJSON(t, "key-2", map[string][]byte{"key-1": k1, "key-2": k2}))
	waitRotation(t, ch, rotation{"key-1", "key-2"})

	v.publish(ringJSON(t, "key-3", map[string][]byte{"key-2": k2, "key-3": k3}))
	waitRotation(t, ch, rotation{"key-2", "key-3"})

	if kr.Has("key-1") {
		t.Error("retired key-1 still held after the second swap")
	}
}

// Adding a key without promoting it reloads the ring but is not a rotation.
func TestFileWatcherAddingKeyIsNotARotation(t *testing.T) {
	k1, k2 := testKey(1, 32), testKey(2, 32)
	v := newProjectedVolume(t, ringJSON(t, "key-1", map[string][]byte{"key-1": k1}))
	kr, err := NewFromFile(v.path())
	if err != nil {
		t.Fatal(err)
	}
	ch := startWatcher(t, kr, time.Hour)

	v.publish(ringJSON(t, "key-1", map[string][]byte{"key-1": k1, "key-2": k2}))

	deadline := time.Now().Add(5 * time.Second)
	for !kr.Has("key-2") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !kr.Has("key-2") {
		t.Fatal("key-2 was not loaded")
	}
	noRotation(t, ch, 300*time.Millisecond)
}

// A malformed publish keeps the previous ring; the next valid one is applied.
func TestFileWatcherMalformedUpdateKeepsPreviousRing(t *testing.T) {
	k1, k2 := testKey(1, 32), testKey(2, 32)
	v := newProjectedVolume(t, ringJSON(t, "key-1", map[string][]byte{"key-1": k1}))
	kr, err := NewFromFile(v.path())
	if err != nil {
		t.Fatal(err)
	}
	ch := startWatcher(t, kr, time.Hour)

	v.publish([]byte(`{"primary":"key-2","keys":{}}`))
	noRotation(t, ch, 500*time.Millisecond)
	if kr.PrimaryID() != "key-1" {
		t.Fatalf("malformed update replaced the ring: primary = %q", kr.PrimaryID())
	}

	v.publish(ringJSON(t, "key-2", map[string][]byte{"key-1": k1, "key-2": k2}))
	waitRotation(t, ch, rotation{"key-1", "key-2"})
}

// The poll tick alone must pick up a change, for volumes that emit no inotify
// events. The ticker calls KeyRing.Reload.
func TestFileWatcherPollPath(t *testing.T) {
	k1, k2 := testKey(1, 32), testKey(2, 32)
	v := newProjectedVolume(t, ringJSON(t, "key-1", map[string][]byte{"key-1": k1}))
	kr, err := NewFromFile(v.path())
	if err != nil {
		t.Fatal(err)
	}

	var got []rotation
	kr.OnRotate(func(from, to string) { got = append(got, rotation{from, to}) })
	ctx := context.Background()

	if err := kr.Reload(ctx); err != nil { // unchanged bytes: no-op
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("rotations before any change: %v", got)
	}

	v.publish(ringJSON(t, "key-2", map[string][]byte{"key-1": k1, "key-2": k2}))
	if err := kr.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	waitPrimary(t, kr, "key-2")
	if len(got) != 1 || got[0] != (rotation{"key-1", "key-2"}) {
		t.Fatalf("rotations = %v, want one key-1→key-2", got)
	}
}

func TestFileWatcherRequiresFile(t *testing.T) {
	kr := mustRing(t, "key-1", map[string][]byte{"key-1": testKey(1, 32)})
	if err := (&FileWatcher{KeyRing: kr}).Start(context.Background()); err == nil {
		t.Fatal("Start accepted a keyring without a backing file")
	}
}
