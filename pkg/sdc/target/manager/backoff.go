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
	"math/rand/v2"
	"time"
)

// retryBackoff is a capped exponential backoff with jitter for one retry
// path of the TargetRuntime run loop. It is NOT safe for concurrent use:
// only the run goroutine touches it.
//
// It does two things a bare time.AfterFunc does not:
//   - at most ONE timer is pending: a new failure replaces the previous
//     timer, so extra wakes can never multiply the number of retries.
//   - it gates attempts (ready): a wake that arrives before notBefore
//     (reconciler resync, Target status write, subscription change) does
//     not cause an early attempt.
type retryBackoff struct {
	base time.Duration
	max  time.Duration

	attempt   int       // consecutive failures since the last reset
	notBefore time.Time // no attempt before this instant (zero: now)
	key       string    // what we are retrying; a new key resets the backoff
	timer     *time.Timer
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
	d := b.delay(b.attempt)
	b.attempt++
	b.notBefore = now.Add(d)
	if b.timer != nil {
		b.timer.Stop()
	}
	b.timer = time.AfterFunc(d, wake)
	return d
}

// reset clears the failure count and cancels any pending retry.
func (b *retryBackoff) reset() {
	b.attempt = 0
	b.notBefore = time.Time{}
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}

// delay returns base*2^attempt capped at max, with +/-20% jitter so that
// many targets failing together (e.g. after a dataserver restart) do not
// retry in lockstep.
func (b *retryBackoff) delay(attempt int) time.Duration {
	d := b.base
	for i := 0; i < attempt && d < b.max; i++ {
		d *= 2
	}
	if d > b.max {
		d = b.max
	}
	if d <= 0 {
		return 0
	}
	spread := d / 5
	return d - spread + rand.N(2*spread+1)
}