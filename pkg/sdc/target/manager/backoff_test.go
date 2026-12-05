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

func TestRetryBackoffDelayGrowsAndCaps(t *testing.T) {
	b := retryBackoff{base: time.Second, max: 30 * time.Second}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for i, w := range want {
		w *= time.Second
		for range 50 { // jitter: stay within +/-20%
			d := b.delay(i)
			if d < w-w/5 || d > w+w/5 {
				t.Fatalf("attempt %d: delay %s outside %s +/-20%%", i, d, w)
			}
		}
	}
	// very large attempt counts must not overflow
	if d := b.delay(1 << 20); d > 36*time.Second || d <= 0 {
		t.Fatalf("huge attempt: delay %s", d)
	}
}

func TestRetryBackoffGatesEarlyWakes(t *testing.T) {
	b := retryBackoff{base: time.Hour, max: time.Hour}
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
	b := retryBackoff{base: 20 * time.Millisecond, max: 20 * time.Millisecond}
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
	b := retryBackoff{base: time.Hour, max: time.Hour}
	b.syncKey("hash1|")
	b.failed(time.Now(), func() {})
	b.syncKey("hash1|") // same key: still backing off
	if b.ready(time.Now()) || b.attempt != 1 {
		t.Fatal("same key must keep the backoff")
	}
	b.syncKey("hash1|retry-2") // new retry token
	if !b.ready(time.Now()) || b.attempt != 0 || b.timer != nil {
		t.Fatal("new key must reset the backoff")
	}
}