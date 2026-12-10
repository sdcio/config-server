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

package targetmanager

import (
	"sync/atomic"
	"testing"
	"time"
)

// failN runs n failures and returns the delays; the timers are cancelled.
func failN(b *retryBackoff, n int) []time.Duration {
	ds := make([]time.Duration, n)
	for i := range ds {
		ds[i] = b.failed(time.Now(), func() {})
	}
	b.reset()
	return ds
}

func TestRetryBackoffDelayGrowsAndCaps(t *testing.T) {
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for range 50 { // jitter is random: repeat
		b := newRetryBackoff(time.Second, 30*time.Second)
		for i, d := range failN(&b, len(want)) {
			w := want[i] * time.Second
			// wait.Jitter only adds: [w, w*1.2]
			if d < w || d > w+w/5 {
				t.Fatalf("attempt %d: delay %s outside [%s, %s]", i, d, w, w+w/5)
			}
		}
	}
}

func TestRetryBackoffResetRestartsAtBase(t *testing.T) {
	b := newRetryBackoff(time.Second, time.Minute)
	failN(&b, 5) // ends with reset
	if d := b.failed(time.Now(), func() {}); d < time.Second || d > 1200*time.Millisecond {
		t.Fatalf("after reset: delay %s, want ~1s", d)
	}
	b.reset()
}

func TestRetryBackoffGatesEarlyWakes(t *testing.T) {
	b := newRetryBackoff(time.Hour, time.Hour)
	now := time.Now()
	if !b.ready(now) {
		t.Fatal("fresh backoff must be ready")
	}
	b.failed(now, func() {})
	defer b.reset()
	if b.ready(now.Add(time.Minute)) {
		t.Fatal("must not be ready during backoff")
	}
	if !b.ready(now.Add(2 * time.Hour)) {
		t.Fatal("must be ready after backoff")
	}
}

func TestRetryBackoffSinglePendingTimer(t *testing.T) {
	var fired atomic.Int32
	b := newRetryBackoff(20*time.Millisecond, 20*time.Millisecond)
	// many failures in a row (e.g. extra wakes) replace the timer instead
	// of stacking timers
	for range 10 {
		b.failed(time.Now(), func() { fired.Add(1) })
	}
	time.Sleep(100 * time.Millisecond)
	if n := fired.Load(); n != 1 {
		t.Fatalf("expected exactly 1 wake, got %d", n)
	}
}

func TestRetryBackoffSyncKeyResets(t *testing.T) {
	b := newRetryBackoff(time.Hour, time.Hour)
	b.syncKey("hash1|")
	b.failed(time.Now(), func() {})
	b.syncKey("hash1|") // same key: still backing off
	if b.ready(time.Now()) || b.attempt != 1 {
		t.Fatal("same key must keep the backoff")
	}
	b.syncKey("hash1|retry-2") // new retry token
	if !b.ready(time.Now()) || b.attempt != 0 || b.timer != nil || b.next != nil {
		t.Fatal("new key must reset the backoff")
	}
}

// The zero value must not panic (e.g. a runtime built without the constructor).
func TestRetryBackoffZeroValue(t *testing.T) {
	var b retryBackoff
	b.failed(time.Now(), func() {})
	b.reset()
}
