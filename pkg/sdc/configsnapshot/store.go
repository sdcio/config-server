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

// Package configsnapshot keeps the TargetSnapshot: per target, what was last
// applied for each Config.
//
// The data-server is the only one that triggers a write. It calls Modify or
// Delete (Server) for each intent when it has written it to the device, before
// TransactionSet returns, so the next transaction or sync never loads outdated
// intents. The transactor does not write the snapshot; it announces what it is
// about to send, so that Modify can record the fields only the config-server
// knows together with the payload.
package configsnapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrUnreadable is returned when a snapshot has entries that cannot be
// decrypted. What is applied on the target is then only partly known, so the
// target must not be transacted or recovered.
var ErrUnreadable = errors.New("target snapshot cannot be decrypted")

// Announcement is what the transactor is about to send for one target.
type Announcement struct {
	// Entries holds, by Config name, the snapshot entry to record once the
	// data-server reports the Config as applied. Payload carries only the
	// PlainHash; the content comes from the data-server.
	Entries map[string]configv1.TargetSnapshotEntry
	// Schema is the schema the Configs are applied with.
	Schema *configv1.ConfigStatusLastKnownGoodSchema
}

// Store reads and writes TargetSnapshots. It is safe for concurrent use.
type Store struct {
	client client.Client
	// reader bypasses the cache: a write must be visible to the next read.
	reader client.Reader
	// keyring encrypts the entries; nil keeps them in clear.
	keyring *keyring.KeyRing

	mu        sync.Mutex
	announced map[types.NamespacedName]*Announcement
}

// NewStore returns a Store that writes through c and reads through reader,
// which must not be cached. Without a keyring (nil) entries are kept in clear:
// Configs with vars are then not applied, so no entry holds a secret.
func NewStore(c client.Client, reader client.Reader, kr *keyring.KeyRing) (*Store, error) {
	if c == nil || reader == nil {
		return nil, errors.New("config snapshot store needs a client and an uncached reader")
	}
	return &Store{
		client:    c,
		reader:    reader,
		keyring:   kr,
		announced: map[types.NamespacedName]*Announcement{},
	}, nil
}

// Announce makes a available to the Modify calls for target until the returned
// function is called. The caller withdraws it as soon as TransactionSet
// returns: a later write, e.g. of a rollback, is not what was announced.
func (s *Store) Announce(target types.NamespacedName, a Announcement) (withdraw func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := &a
	s.announced[target] = current
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.announced[target] == current {
			delete(s.announced, target)
		}
	}
}

func (s *Store) announcement(target types.NamespacedName, name string) (*configv1.TargetSnapshotEntry, *configv1.ConfigStatusLastKnownGoodSchema) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.announced[target]
	if !ok {
		return nil, nil
	}
	entry, ok := a.Entries[name]
	if !ok {
		return nil, a.Schema.DeepCopy()
	}
	return entry.DeepCopy(), a.Schema.DeepCopy()
}

// Get returns the snapshot of target, or nil if there is none yet.
func (s *Store) Get(ctx context.Context, target types.NamespacedName) (*configv1.TargetSnapshot, error) {
	snap := &configv1.TargetSnapshot{}
	if err := s.reader.Get(ctx, target, snap); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot get target snapshot: %w", err)
	}
	return snap, nil
}

// GetReadable is Get, and returns an ErrUnreadable if CheckReadable does.
func (s *Store) GetReadable(ctx context.Context, target types.NamespacedName) (*configv1.TargetSnapshot, error) {
	snap, err := s.Get(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := s.CheckReadable(snap); err != nil {
		return nil, err
	}
	return snap, nil
}

// CheckReadable returns an ErrUnreadable naming the entries of snap that
// cannot be opened, if any.
func (s *Store) CheckReadable(snap *configv1.TargetSnapshot) error {
	if snap == nil {
		return nil
	}
	var unreadable []string
	for name, entry := range snap.Spec.Configs {
		if _, err := Open(s.keyring, entry.Payload); err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s (key %q: %v)", name, entry.Payload.KeyID, err))
		}
	}
	if len(unreadable) == 0 {
		return nil
	}
	sort.Strings(unreadable)
	return fmt.Errorf("%w: %s; restore the key in the config-keyring Secret, or delete the TargetSnapshot to give up what it records",
		ErrUnreadable, strings.Join(unreadable, ", "))
}

// put records entry, whose content is plain, as applied on target.
func (s *Store) put(ctx context.Context, target types.NamespacedName, name string, entry configv1.TargetSnapshotEntry, plain []byte) error {
	announced, schema := s.announcement(target, name)
	if announced != nil {
		entry = *announced
	} else {
		entry.Payload.PlainHash = Fingerprint(s.keyring, plain)
	}

	return s.update(ctx, target, true, func(snap *configv1.TargetSnapshot) error {
		if schema != nil {
			snap.Spec.LastKnownGoodSchema = schema
		}
		current, exists := snap.Spec.Configs[name]
		if exists && s.sameEntry(current, entry, announced != nil, plain) {
			return nil
		}
		if announced == nil {
			if err := s.identify(ctx, target.Namespace, name, current, &entry); err != nil {
				return err
			}
		}
		payload, err := Seal(s.keyring, plain)
		if err != nil {
			return fmt.Errorf("seal config %s: %w", name, err)
		}
		payload.PlainHash = entry.Payload.PlainHash
		entry.Payload = payload
		if snap.Spec.Configs == nil {
			snap.Spec.Configs = map[string]configv1.TargetSnapshotEntry{}
		}
		snap.Spec.Configs[name] = entry
		return nil
	})
}

// identify sets the fields of entry that say which Config it is of, for a write
// that was not announced: those of current, the entry it replaces, or, when a
// rollback brings back a deleted entry, those of the Config.
func (s *Store) identify(ctx context.Context, namespace, name string, current configv1.TargetSnapshotEntry, entry *configv1.TargetSnapshotEntry) error {
	if current.UID != "" {
		entry.UID, entry.Generation, entry.ConfigHash = current.UID, current.Generation, current.ConfigHash
		return nil
	}
	cfg := &configv1.Config{}
	if err := s.reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, cfg); err != nil {
		return fmt.Errorf("cannot get config %s: %w", name, err)
	}
	hash, err := cfg.Spec.GetHash()
	if err != nil {
		return fmt.Errorf("config %s: %w", name, err)
	}
	entry.UID, entry.Generation, entry.ConfigHash = cfg.GetUID(), cfg.GetGeneration(), hash
	return nil
}

// sameEntry reports whether current already records entry with content plain.
// The content is compared even when the PlainHash is equal: a rollback that
// runs while the next transaction is announced is recorded with the announced
// PlainHash, and the transaction must still replace its content. An entry that
// was not announced is compared by what the data-server sends, so writing the
// same content again keeps the announced fields of current.
func (s *Store) sameEntry(current, entry configv1.TargetSnapshotEntry, announced bool, plain []byte) bool {
	stored, err := Open(s.keyring, current.Payload)
	if err != nil || !bytes.Equal(stored, plain) {
		return false
	}
	if announced {
		current.Payload = configv1.EncryptedPayload{PlainHash: current.Payload.PlainHash}
		entry.Payload = configv1.EncryptedPayload{PlainHash: entry.Payload.PlainHash}
		return reflect.DeepEqual(current, entry)
	}
	return current.Priority == entry.Priority &&
		current.IsRevertive() == entry.IsRevertive() &&
		orphan(current) == orphan(entry) &&
		slices.Equal(current.SensitivePaths, entry.SensitivePaths)
}

// remove drops the entry of a Config. An entry or snapshot that does not exist
// is not an error.
func (s *Store) remove(ctx context.Context, target types.NamespacedName, name string) error {
	return s.update(ctx, target, false, func(snap *configv1.TargetSnapshot) error {
		delete(snap.Spec.Configs, name)
		return nil
	})
}

// update applies mutate to the current snapshot and writes it if it changed,
// again from the current one on a conflict. Without a snapshot it creates one
// if create is set.
func (s *Store) update(ctx context.Context, target types.NamespacedName, create bool, mutate func(*configv1.TargetSnapshot) error) error {
	retriable := func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}
	return retry.OnError(retry.DefaultBackoff, retriable, func() error {
		current, err := s.Get(ctx, target)
		if err != nil {
			return err
		}
		if current == nil {
			if !create {
				return nil
			}
			snap, err := s.build(ctx, target)
			if err != nil {
				return err
			}
			if err := mutate(snap); err != nil {
				return err
			}
			s.finalize(snap, target)
			return s.client.Create(ctx, snap)
		}
		snap := current.DeepCopy()
		if err := mutate(snap); err != nil {
			return err
		}
		s.finalize(snap, target)
		if reflect.DeepEqual(current, snap) {
			return nil
		}
		return s.client.Update(ctx, snap)
	})
}

// build returns an empty snapshot owned by the Target.
func (s *Store) build(ctx context.Context, key types.NamespacedName) (*configv1.TargetSnapshot, error) {
	target := &configv1.Target{}
	if err := s.reader.Get(ctx, key, target); err != nil {
		return nil, fmt.Errorf("cannot get target: %w", err)
	}
	return configv1.BuildTargetSnapshot(metav1.ObjectMeta{
		Name:            key.Name,
		Namespace:       key.Namespace,
		OwnerReferences: []metav1.OwnerReference{target.GetOwnerReference()},
	}, configv1.TargetSnapshotSpec{}), nil
}

// finalize moves every entry to the current form, encrypted with the primary
// key or in clear without a keyring, and sets the labels. An entry that cannot
// be opened is kept as it is: dropping it would lose what is applied. The key
// label then stays on the key that is still needed.
func (s *Store) finalize(snap *configv1.TargetSnapshot, target types.NamespacedName) {
	keyID := ""
	if s.keyring != nil {
		keyID = s.keyring.PrimaryID()
	}
	for name, entry := range snap.Spec.Configs {
		payload, err := s.current(entry.Payload)
		if err != nil {
			keyID = entry.Payload.KeyID
			continue
		}
		entry.Payload = payload
		snap.Spec.Configs[name] = entry
	}
	if snap.Labels == nil {
		snap.Labels = map[string]string{}
	}
	snap.Labels[config.TargetNameKey] = target.Name
	if keyID == "" {
		delete(snap.Labels, config.EncryptionKeyIDKey)
		return
	}
	snap.Labels[config.EncryptionKeyIDKey] = keyID
}

// current returns p in the current form. A payload in clear gets the keyed
// fingerprint when it is encrypted, any other keeps its own.
func (s *Store) current(p configv1.EncryptedPayload) (configv1.EncryptedPayload, error) {
	switch {
	case s.keyring == nil && p.KeyID != "":
		return p, ErrNoKeyRing
	case s.keyring == nil:
		return p, nil
	case p.KeyID == "":
		return s.keyring.Encrypt(p.Data)
	case s.keyring.NeedsReencryption(p):
		return s.keyring.Reencrypt(p)
	default:
		return p, nil
	}
}

func orphan(entry configv1.TargetSnapshotEntry) bool {
	return entry.Lifecycle != nil && entry.Lifecycle.DeletionPolicy == configv1.DeletionOrphan
}
