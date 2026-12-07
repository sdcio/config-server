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
	"math"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
)

// retryBackoffJitter adds up to 20% to every delay, so many targets failing
// together (e.g. after a dataserver restart) do not retry in lockstep.
const retryBackoffJitter = 0.2

// retryBackoff drives one retry path of the TargetRuntime run loop. It is
// NOT safe for concurrent use: only the run goroutine touches it.
//
// The delays come from k8s.io/apimachinery wait.Backoff (base*2^n, capped,
// jittered). What wait does not provide, and what actually fixes #541, is
// the wiring into the run loop:
//   - at most ONE timer is pending: a new failure replaces the previous
//     timer, so extra wakes can never multiply the number of retries.
//   - attempts are gated (ready): a wake that arrives before notBefore
//     (reconciler resync, Target status write, subscription change) does
//     not cause an early attempt.
//   - the backoff restarts when the thing being retried changes (syncKey).
type retryBackoff struct {
	cfg  wait.Backoff   // immutable; DelayFunc copies it
	next wait.DelayFunc // stateful delay sequence; nil until first use

	attempt   int       // consecutive failures since the last reset
	notBefore time.Time // no attempt before this instant (zero: now)
	key       string    // what we are retrying; a new key resets the backoff
	timer     *time.Timer
}

// newRetryBackoff returns a backoff of base, 2*base, 4*base, ... capped at
// max, each delay jittered by up to +20% (so at most 1.2*max).
func newRetryBackoff(base, max time.Duration) retryBackoff {
	return retryBackoff{
		cfg: wait.Backoff{
			Duration: base,
			Factor:   2.0,
			Jitter:   retryBackoffJitter,
			Cap:      max,
			// keep growing until Cap; wait.Backoff then stays at Cap
			Steps: math.MaxInt32,
		},
	}
}

// ready reports whether an attempt is allowed now.
func (b *retryBackoff) ready(now time.Time) bool {
	return !now.Before(b.notBefore)
}

// syncKey resets the backoff when the thing being retried changed
// (new target definition, new retry token, new collector endpoint).
func (b *retryBackoff) syncKey(key string) {
	if key != b.key {
		b.reset()
		b.key = key
	}
}

// failed records a failed attempt, schedules wake after the next delay
// (replacing any pending timer) and returns that delay.
func (b *retryBackoff) failed(now time.Time, wake func()) time.Duration {
	if b.next == nil {
		b.next = b.cfg.DelayFunc()
	}
	d := b.next()
	b.attempt++
	b.notBefore = now.Add(d)
	if b.timer != nil {
		b.timer.Stop()
	}
	b.timer = time.AfterFunc(d, wake)
	return d
}

// reset restarts the delay sequence at base and cancels any pending retry.
func (b *retryBackoff) reset() {
	b.next = nil
	b.attempt = 0
	b.notBefore = time.Time{}
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}
