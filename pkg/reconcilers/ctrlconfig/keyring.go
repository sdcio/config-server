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
	"context"
	"fmt"
	"strings"

	"github.com/henderiw/logger/log"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// RunnableAdder is the part of manager.Manager that SetupKeyRing needs. Taking
// it instead of the full manager keeps the keyring bootstrap unit-testable.
type RunnableAdder interface {
	Add(manager.Runnable) error
}

// SetupKeyRing loads the keyring at path, registers its FileWatcher with mgr,
// and wires rotations to KeyRotationEvents. It is the controller-runtime
// adapter for pkg/keyring, which itself has no manager dependency.
//
// A missing keyring is not an error: whether it matters depends on which
// reconcilers are enabled, and those assert it with RequireKeyRing. A keyring
// that is present but unreadable or malformed is an error.
func (c *ControllerConfig) SetupKeyRing(ctx context.Context, mgr RunnableAdder, path string) error {
	log := log.FromContext(ctx)

	kr, err := keyring.Load(path)
	if err != nil {
		return fmt.Errorf("load keyring: %w", err)
	}
	if kr == nil {
		log.Info("no keyring mounted, sensitive data reconcilers will not start", "path", path)
		return nil
	}
	log.Info("keyring loaded", "path", path, "primary", kr.PrimaryID(), "keys", kr.KeyIDs())

	// Buffered depth 1: a rotation is never lost, and a sweep that has not run
	// yet absorbs any further rotations that land before it does.
	rotation := make(chan event.GenericEvent, 1)
	kr.OnRotate(func(oldPrimary, newPrimary string) {
		select {
		case rotation <- rotationEvent():
		default:
			log.Info("keyring rotation sweep already pending", "from", oldPrimary, "to", newPrimary)
		}
	})

	// Interval left zero — FileWatcher falls back to its default poll interval.
	if err := mgr.Add(&keyring.FileWatcher{KeyRing: kr}); err != nil {
		return fmt.Errorf("add keyring watcher: %w", err)
	}

	c.keyRing, c.keyRotation = kr, rotation
	return nil
}

// rotationEvent is what a rotation sends. The object is a non-nil placeholder:
// consumers ignore it and list everything that needs re-encryption.
func rotationEvent() event.GenericEvent {
	return event.GenericEvent{Object: &configv1.SensitiveConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "keyring-rotation"},
	}}
}

// RequireKeyRing returns the keyring, or an error naming the reconciler that
// needs it and the two ways to resolve the situation.
//
// Call this from SetupWithManager and return the error; main already exits on
// a failed reconciler setup.
func (c *ControllerConfig) RequireKeyRing(reconcilerName string) (*keyring.KeyRing, error) {
	if c.keyRing == nil {
		return nil, fmt.Errorf(
			"reconciler %q requires a keyring: mount the keyring secret (%s, default %s) or set ENABLE_%s=false",
			reconcilerName, keyring.PathEnvVar, keyring.DefaultPath, strings.ToUpper(reconcilerName),
		)
	}
	return c.keyRing, nil
}

// KeyRotationEvents receives an event each time the keyring primary changes,
// coalesced while one is pending. Consume it with source.Channel. It is nil
// when no keyring is loaded.
func (c *ControllerConfig) KeyRotationEvents() <-chan event.GenericEvent {
	return c.keyRotation
}