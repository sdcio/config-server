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
	"errors"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/henderiw/logger/log"
)

const (
	// defaultPollInterval bounds how long a rotation can go unnoticed if inotify
	// events are dropped or unavailable.
	defaultPollInterval = 30 * time.Second

	// debounceDelay coalesces the burst of events kubelet produces when it
	// republishes a Secret volume.
	debounceDelay = 100 * time.Millisecond
)

// FileWatcher triggers KeyRing.Reload when the keyring file may have changed.
// The keyring does the reading, comparing, installing and rotation reporting;
// the watcher only decides when.
//
// Kubernetes projects Secret volumes through a symlink indirection:
//
//	keyring.json -> ..data/keyring.json
//	..data       -> ..2026_08_03_10_00_00.123456789/
//
// On update kubelet writes a new timestamped directory and rename(2)s it over
// ..data, so updates are atomic — a partial file is never observed. Two
// consequences drive this implementation:
//
//   - The DIRECTORY is watched, never the file. fsnotify resolves symlinks and
//     watches the target inode; when kubelet swaps ..data the old inode is
//     unlinked, and a file watch dies silently and permanently after one REMOVE.
//   - The volume must NOT be mounted with subPath. subPath is bind-mounted to
//     the inode present at container start and never updates, which would make
//     rotation silently stop working.
//
// Propagation is bounded by kubelet's pod sync loop — up to ~60s, independently
// per node. Replicas therefore disagree about the primary key for a short window
// after promotion; see ErrUnknownKeyID.
type FileWatcher struct {
	// KeyRing is reloaded in place; callers keep their existing pointer. It
	// must have been built with NewFromFile: its Path is what is watched.
	// Register rotation handling with KeyRing.OnRotate.
	KeyRing *KeyRing

	// Interval is the poll fallback. Zero means defaultPollInterval.
	Interval time.Duration

	// ready, if set, is called once the directory watch (or the polling
	// fallback) is in place and the seed reload has run. Tests use it to avoid
	// racing startup; it is never set in production.
	ready func()
}

// NeedLeaderElection returns false: every replica holds its own keyring and must
// reload independently.
func (w *FileWatcher) NeedLeaderElection() bool { return false }

// Start runs until ctx is cancelled. Implements manager.Runnable.
func (w *FileWatcher) Start(ctx context.Context) error {
	path := w.KeyRing.Path()
	if path == "" {
		return errors.New("keyring watcher: keyring has no backing file (use NewFromFile)")
	}
	log := log.FromContext(ctx).With("keyring", path)

	interval := w.Interval
	if interval <= 0 {
		interval = defaultPollInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var events chan fsnotify.Event
	var errs chan error

	// Degrade to polling rather than failing the manager if the watch cannot be
	// established. Some CSI-backed volumes emit no inotify events at all;
	// rotation still converges within one interval.
	if fsw, err := newDirWatcher(path); err != nil {
		log.Error("cannot watch keyring directory, falling back to polling",
			"interval", interval, "err", err)
	} else {
		defer func() {
			if err := fsw.Close(); err != nil {
				log.Error("cannot close keyring watch", "err", err)
			}
		}()
		events, errs = fsw.Events, fsw.Errors
	}

	// Catch an update that landed between NewFromFile and the watch above. This
	// runs AFTER the watch is established, so nothing falls in between. For a
	// keyring that has not changed since it was loaded it is a read and a hash
	// compare, not a re-parse.
	w.reload(ctx)
	if w.ready != nil {
		w.ready()
	}

	// time.After leaks a timer per burst until it fires; at ~a dozen events per
	// kubelet republish that is not worth the Reset/drain subtlety.
	var debounce <-chan time.Time

	for {
		select {
		case <-ctx.Done():
			return nil

		case _, ok := <-events:
			if !ok {
				// The watcher closed underneath us. A nil channel blocks forever,
				// so this drops to polling instead of spinning on a closed one.
				log.Error("keyring watch closed, falling back to polling", "interval", interval)
				events, errs = nil, nil
				continue
			}
			debounce = time.After(debounceDelay)

		case err, ok := <-errs:
			if !ok {
				events, errs = nil, nil
				continue
			}
			// Watch errors do not stop the loop; the ticker still covers us.
			log.Error("keyring watch error", "err", err)

		case <-debounce:
			debounce = nil
			w.reload(ctx)

		case <-ticker.C:
			w.reload(ctx)
		}
	}
}

// newDirWatcher watches the directory containing path. Watching the directory
// rather than the file is what survives kubelet's ..data symlink swap.
func newDirWatcher(path string) (*fsnotify.Watcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	if err := fsw.Add(filepath.Dir(path)); err != nil {
		return nil, errors.Join(err, fsw.Close())
	}
	return fsw, nil
}

// reload asks the keyring to re-read its file. Failures keep the previous keys
// and are counted and logged by KeyRing.Reload; the next event or tick retries.
func (w *FileWatcher) reload(ctx context.Context) {
	_ = w.KeyRing.Reload(ctx)
}
