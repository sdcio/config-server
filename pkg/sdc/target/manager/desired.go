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

// What a transaction sends, and what it records
//
// A Config without spec.vars is sent from its spec, as before. A Config with
// spec.vars is sent from its SensitiveConfig: the resolver's output for that
// Config, with every ${vars.<name>} substituted and encrypted. Its
// SensitivePaths go to the data-server with the intent, so those leaves are
// redacted northbound. Until the resolver has resolved the Config's current
// generation, the Config is held: not transacted, ConfigReady=Pending.
//
// The TargetSnapshot of the target is the one record of what was last
// applied, per Config: the SensitiveConfig spec for a Config with vars, the
// spec for the others. Change detection compares against it and recovery
// replays it, nothing else. Config.status.appliedConfig is still written, as
// the user's view of the applied spec (for a Config with vars it has the
// references, not the values), but neither reads it.
//
// With the config snapshot service (WithSnapshots) the data-server writes the
// snapshot, while it applies a transaction. The transactor only announces what
// it sends, see pkg/sdc/configsnapshot, and:
//   - an entry that cannot be opened blocks the target: the data-server loads
//     its intents from the snapshot, and would work with an incomplete set.
//   - an applied Config that has no entry is only adopted by a recovery, which
//     replays it. A transaction sends it, so that the data-server has it.
//
// Without the service the transactor writes the snapshot itself, after every
// confirmed transaction, and brings it up to date whenever it is loaded (by a
// transaction or a recovery):
//   - an applied Config that has no entry is adopted: a Config without vars
//     whose ConfigReady is true and whose appliedConfig is its spec gets an
//     entry from its spec, without being sent. This fills the snapshot after
//     an upgrade, and after a failed snapshot write.
//   - an entry that cannot be opened counts as absent: its Config is sent
//     again (or adopted again) and gets a new entry. Until then the entry is
//     kept as it is stored, and it is only dropped when its Config is
//     released: a key that is not held must not erase the record.
//   - with no keyring mounted, a snapshot that holds encrypted entries is
//     locked: it is not written at all until the keyring is back (the mount
//     is missing or wrong, see snapshotLocked). Configs without vars are
//     still adopted, in memory, so they are neither resent nor lost to
//     recovery; Configs with vars are held, and recovery cannot replay them.
//   - every entry ends up in the current form: encrypted with the primary
//     key when a keyring is mounted, in clear (an empty keyID) without one.
//
// Without a keyring the entries are not encrypted. That reveals nothing: a
// Config with vars needs the keyring to be read, so it is held and never has
// an entry, and the others hold the spec of a Config. Their fingerprint is
// then a plain SHA-256; with a keyring it is the keyed fingerprint, as the
// resolver's. Mounting a keyring encrypts the entries kept in clear; removing
// it leaves the encrypted ones unreadable, and their Configs without vars are
// adopted again in clear. Neither resends a Config.
//
// The resolver may run in another pod, so whether it runs is not known here.
// A Config with vars that has no ConfigResolverReady condition has not been
// seen by any resolver, and its Pending message says so.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/henderiw/logger/log"
	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	"github.com/sdcio/config-server/pkg/sdc/configsnapshot"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TransactorOption configures a Transactor.
type TransactorOption func(*Transactor)

// WithKeyRing gives the transactor the keyring, to read SensitiveConfigs and
// to encrypt the TargetSnapshot entries. nil means no keyring is mounted:
// Configs with vars are held, and the entries are kept in clear.
func WithKeyRing(kr *keyring.KeyRing) TransactorOption {
	return func(t *Transactor) { t.keyring = kr }
}

// WithSnapshots makes the data-server the writer of the TargetSnapshots, through
// the config snapshot service that serves store. The store must have the keyring
// of the transactor. nil means the service is not enabled.
func WithSnapshots(store *configsnapshot.Store) TransactorOption {
	return func(t *Transactor) { t.snapshots = store }
}

// desired is what one Config asks the data-server for.
type desired struct {
	blobs []configv1.ConfigBlob
	// plain is blobs as JSON and plainHash its fingerprint, as the resolver
	// computes it for a SensitiveConfig payload.
	plain     []byte
	plainHash string
	// sensitivePaths are the keyless paths of the leaves that came from a
	// variable.
	sensitivePaths []string
	// resolved is the SensitiveConfig spec the blobs come from; nil for a
	// Config without vars.
	resolved *configv1.SensitiveConfigSpec
}

// desiredState is what the Configs of one target ask for, and the TargetSnapshot
// of what was last applied. snapshot is the stored one, nil when there is
// none yet.
type desiredState struct {
	byKey map[string]desired
	// held are the Configs that cannot be transacted yet, with their outcome.
	held     map[string]condv1.Condition
	snapshot *configv1.TargetSnapshot
	// entries are what was last applied, by Config name: the entries of
	// snapshot that can be opened, in the current form, plus the adopted
	// ones (see loadApplied). Change detection and recovery only look at
	// these. They are written by saveSnapshot.
	entries map[string]configv1.TargetSnapshotEntry
	// carried are the stored entries that cannot be opened, as stored.
	// saveSnapshot keeps them until an entry in entries replaces them or
	// their Config is released.
	carried map[string]configv1.TargetSnapshotEntry
	// locked is set when no keyring is mounted and the snapshot holds
	// encrypted entries: it is then not written, see saveSnapshot.
	locked bool
}

// loadDesired works out what every listed Config that is not being deleted
// asks for, and what was last applied (see loadApplied). A Config with vars
// needs its SensitiveConfig, resolved for its current generation and
// decryptable; otherwise it is held. cfgs and internal are the same Configs.
func (r *Transactor) loadDesired(ctx context.Context, target *configv1.Target, cfgs *configv1.ConfigList, internal []config.Config) (*desiredState, error) {
	state := &desiredState{
		byKey: make(map[string]desired, len(cfgs.Items)),
		held:  map[string]condv1.Condition{},
	}

	var resolved map[string]*configv1.SensitiveConfig
	for i := range cfgs.Items {
		cfg := &cfgs.Items[i]
		if cfg.GetDeletionTimestamp() != nil {
			// a delete intent carries no config
			continue
		}
		key := config.GetGVKNSN(cfg)
		if !cfg.Spec.HasVars() {
			d, err := r.plainDesired(cfg.Spec.Config)
			if err != nil {
				return nil, fmt.Errorf("config %s: %w", key, err)
			}
			state.byKey[key] = d
			continue
		}
		if r.keyring == nil {
			state.held[key] = configv1.ConfigPending(cfg.GetGeneration(),
				"spec.vars needs the keyring: mount the config-keyring Secret, see hack/keyring-secret.sh")
			continue
		}
		if resolved == nil {
			scs, err := r.listSensitiveConfigs(ctx, target)
			if err != nil {
				return nil, err
			}
			resolved = scs
		}
		d, pending := r.resolvedDesired(ctx, cfg, resolved[cfg.GetName()])
		if pending != nil {
			state.held[key] = *pending
			continue
		}
		state.byKey[key] = d
	}
	if err := r.loadApplied(ctx, target, state, internal); err != nil {
		return nil, err
	}
	if r.snapshots == nil {
		if err := r.adoptApplied(ctx, state, internal); err != nil {
			return nil, err
		}
	}
	return state, nil
}

// plainDesired is what a Config without vars asks for: its spec. Its
// plainHash is fingerprinted as the snapshot entries are, see fingerprint.
func (r *Transactor) plainDesired(blobs []configv1.ConfigBlob) (desired, error) {
	plain, err := json.Marshal(blobs)
	if err != nil {
		return desired{}, err
	}
	return desired{blobs: blobs, plain: plain, plainHash: r.fingerprint(plain)}, nil
}

// resolvedDesired is what a Config with vars asks for: its SensitiveConfig,
// when the resolver has resolved the Config's current generation. Otherwise it
// returns the Pending outcome the Config is held with.
func (r *Transactor) resolvedDesired(ctx context.Context, cfg *configv1.Config, sc *configv1.SensitiveConfig) (desired, *condv1.Condition) {
	pending := func(msg string) (desired, *condv1.Condition) {
		c := configv1.ConfigPending(cfg.GetGeneration(), msg)
		return desired{}, &c
	}
	switch {
	case (sc == nil || !metav1.IsControlledBy(sc, cfg)) && !resolverSeen(cfg):
		// the resolver writes ConfigResolverReady on every Config with vars,
		// so none has run for this one
		return pending("no resolver has processed spec.vars yet: is a controller running with ENABLE_RESOLVER=true " +
			"and the config-keyring Secret mounted?")
	case sc == nil || !metav1.IsControlledBy(sc, cfg):
		return pending("waiting for the resolver to resolve spec.vars, see the ConfigResolverReady condition")
	case sc.Spec.Generation != cfg.GetGeneration():
		return pending(fmt.Sprintf("waiting for the resolver to resolve generation %d (resolved: %d), see the ConfigResolverReady condition",
			cfg.GetGeneration(), sc.Spec.Generation))
	}
	plain, err := r.keyring.Decrypt(sc.Spec.Payload)
	if err != nil {
		// the resolver rewrites a payload it cannot decrypt either (retired or
		// replaced key), which triggers the next reconcile
		log.FromContext(ctx).Warn("cannot decrypt SensitiveConfig, holding the config", "config", cfg.GetName(), "err", err)
		return pending(fmt.Sprintf("cannot decrypt the resolved config, waiting for the resolver: %v", err))
	}
	var blobs []configv1.ConfigBlob
	if err := json.Unmarshal(plain, &blobs); err != nil {
		return pending(fmt.Sprintf("resolved config is not valid, waiting for the resolver: %v", err))
	}
	spec := sc.Spec.DeepCopy()
	return desired{
		blobs:          blobs,
		plain:          plain,
		plainHash:      sc.Spec.Payload.PlainHash,
		sensitivePaths: sc.Spec.SensitivePaths,
		resolved:       spec,
	}, nil
}

// resolverSeen reports whether a resolver has written ConfigResolverReady on
// cfg, whatever its outcome. GetCondition returns a condition without a reason
// when there is none.
func resolverSeen(cfg *configv1.Config) bool {
	return cfg.GetCondition(configv1.ConditionTypeConfigResolverReady).Reason != ""
}

// listSensitiveConfigs returns the SensitiveConfigs of the target by name.
func (r *Transactor) listSensitiveConfigs(ctx context.Context, target *configv1.Target) (map[string]*configv1.SensitiveConfig, error) {
	list := &configv1.SensitiveConfigList{}
	if err := r.client.List(ctx, list,
		client.InNamespace(target.GetNamespace()),
		client.MatchingLabels{config.TargetNameKey: target.GetName()},
	); err != nil {
		return nil, fmt.Errorf("cannot list sensitive configs: %w", err)
	}
	out := make(map[string]*configv1.SensitiveConfig, len(list.Items))
	for i := range list.Items {
		out[list.Items[i].GetName()] = &list.Items[i]
	}
	return out, nil
}

// changed reports whether cfg asks for something other than what was last
// applied to the target: what its entry recorded. A Config without an entry
// was not applied, or not in a form that can be used again (see loadApplied),
// so it is sent.
func (s *desiredState) changed(cfg *config.Config) bool {
	entry, ok := s.entries[cfg.GetName()]
	return !ok || s.byKey[config.GetGVKNSN(cfg)].differsFrom(entry, cfg)
}

// differsFrom reports whether d, for cfg, is not what entry recorded.
func (d desired) differsFrom(entry configv1.TargetSnapshotEntry, cfg *config.Config) bool {
	return entry.Payload.PlainHash != d.plainHash ||
		entry.Priority != int64(cfg.Spec.Priority) ||
		!reflect.DeepEqual(entry.Revertive, cfg.Spec.Revertive) ||
		!lifecycleEqual(entry.Lifecycle, cfg.Spec.Lifecycle) ||
		!slices.Equal(entry.SensitivePaths, d.sensitivePaths)
}

func lifecycleEqual(a *configv1.Lifecycle, b *config.Lifecycle) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return string(a.DeletionPolicy) == string(b.DeletionPolicy)
}

// intentSource is what cfg asks for, as d resolved it: the spec of cfg with
// d's blobs and sensitive paths.
func (d desired) intentSource(cfg *config.Config) config.IntentSource {
	src := config.SpecIntentSource(cfg)
	src.Blobs = internalBlobs(d.blobs)
	src.SensitivePaths = d.sensitivePaths
	return src
}

// internalBlobs converts blobs to the internal type the intent builder takes.
func internalBlobs(blobs []configv1.ConfigBlob) []config.ConfigBlob {
	out := make([]config.ConfigBlob, 0, len(blobs))
	for _, b := range blobs {
		out = append(out, config.ConfigBlob{Path: b.Path, Value: b.Value})
	}
	return out
}

// --- TargetSnapshot ---

// getSnapshot returns the TargetSnapshot of the target, or nil if there is
// none yet.
func (r *Transactor) getSnapshot(ctx context.Context, key types.NamespacedName) (*configv1.TargetSnapshot, error) {
	if r.snapshots != nil {
		return r.snapshots.Get(ctx, key)
	}
	snap := &configv1.TargetSnapshot{}
	if err := r.client.Get(ctx, key, snap); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot get target snapshot: %w", err)
	}
	return snap, nil
}

// announce makes what is sent for target known to the snapshot, for the writes
// of the data-server during TransactionSet. The caller calls the returned
// function when TransactionSet returns.
func (r *Transactor) announce(target *configv1.Target, entries map[string]configv1.TargetSnapshotEntry, schema *configv1.ConfigStatusLastKnownGoodSchema) func() {
	if r.snapshots == nil {
		return func() {}
	}
	announced := make(map[string]configv1.TargetSnapshotEntry, len(entries))
	for name, entry := range entries {
		// the content comes from the data-server
		entry.Payload = configv1.EncryptedPayload{PlainHash: entry.Payload.PlainHash}
		announced[name] = entry
	}
	return r.snapshots.Announce(target.GetNamespacedName(), configsnapshot.Announcement{Entries: announced, Schema: schema})
}

// sentEntries are the entries to record, by Config name, for configs that are
// sent as state asks for.
func (r *Transactor) sentEntries(state *desiredState, configs map[string]*config.Config) (map[string]configv1.TargetSnapshotEntry, error) {
	entries := make(map[string]configv1.TargetSnapshotEntry, len(configs))
	for key, cfg := range configs {
		entry, err := r.snapshotEntry(cfg, state.byKey[key])
		if err != nil {
			return nil, fmt.Errorf("config %s: %w", key, err)
		}
		entries[cfg.GetName()] = entry
	}
	return entries, nil
}

// loadApplied reads the TargetSnapshot of target into state: entries are
// what was last applied, by Config name.
//
//   - An entry that cannot be opened (encrypted with a key that is not held,
//     or with no keyring mounted) is carried, with a warning: its Config is
//     sent again and gets a new entry, and the entry is kept until then.
//     Without a keyring the snapshot is then locked. With the config snapshot
//     service it is an ErrUnreadable instead.
//   - An entry of another Config than the one of that name (its UID differs:
//     the Config was recreated), or without a UID, is left out too.
//   - With a keyring, an entry kept in clear (written without one) is
//     encrypted, with the keyed fingerprint. The plaintext is the same, so
//     its Config is not sent again.
//
// Nothing is written here; see saveSnapshot.
func (r *Transactor) loadApplied(ctx context.Context, target *configv1.Target, state *desiredState, cfgs []config.Config) error {
	log := log.FromContext(ctx)
	snap, err := r.getSnapshot(ctx, target.GetNamespacedName())
	if err != nil {
		return err
	}
	state.snapshot = snap
	state.entries = map[string]configv1.TargetSnapshotEntry{}
	state.carried = map[string]configv1.TargetSnapshotEntry{}
	uids := make(map[string]types.UID, len(cfgs))
	for i := range cfgs {
		uids[cfgs[i].GetName()] = cfgs[i].GetUID()
	}
	if snap != nil {
		for name, entry := range snap.Spec.Configs {
			if uid, listed := uids[name]; entry.UID == "" || (listed && uid != entry.UID) {
				log.Info("ignoring a snapshot entry of another config with the same name",
					"config", name, "entryUID", entry.UID, "configUID", uid)
				continue
			}
			plain, err := r.open(entry.Payload)
			if err != nil {
				if r.snapshots == nil {
					log.Warn("a snapshot entry cannot be opened: it is kept, and its config is sent again",
						"config", name, "err", err)
				}
				state.carried[name] = entry
				state.locked = state.locked || errors.Is(err, configsnapshot.ErrNoKeyRing)
				continue
			}
			if r.keyring != nil && entry.Payload.KeyID == "" {
				if entry.Payload, err = r.seal(plain); err != nil {
					return fmt.Errorf("config %s: %w", name, err)
				}
			}
			state.entries[name] = entry
		}
	}
	if state.locked {
		log.Warn("the TargetSnapshot holds encrypted entries and no keyring is mounted: it is not written "+
			"until the keyring is back, and configs with vars are not applied", "unopened", len(state.carried))
	}
	recordSnapshotState(target, state)
	if r.snapshots != nil {
		return r.snapshots.CheckReadable(snap)
	}
	return nil
}

// adoptApplied adds an entry to state for every Config without vars that has
// none but was applied: ConfigReady is true and appliedConfig is its spec (and
// holds no var references). The entry is built from its spec, so it is not sent
// again, and recovery can replay it.
func (r *Transactor) adoptApplied(ctx context.Context, state *desiredState, cfgs []config.Config) error {
	var adopted []string
	for i := range cfgs {
		cfg := &cfgs[i]
		if _, ok := state.entries[cfg.GetName()]; ok || !adoptable(ctx, cfg) {
			continue
		}
		d, ok := state.byKey[config.GetGVKNSN(cfg)]
		if !ok {
			continue
		}
		entry, err := r.snapshotEntry(cfg, d)
		if err != nil {
			return fmt.Errorf("config %s: %w", config.GetGVKNSN(cfg), err)
		}
		state.entries[cfg.GetName()] = entry
		adopted = append(adopted, cfg.GetName())
	}
	if len(adopted) > 0 {
		log.FromContext(ctx).Info("recording applied configs that have no snapshot entry", "configs", adopted)
	}
	return nil
}

// adoptable reports whether cfg, which has no snapshot entry, was applied as
// it is: a Config without vars, ConfigReady true, and an appliedConfig equal
// to its spec without var references.
func adoptable(ctx context.Context, cfg *config.Config) bool {
	return cfg.GetDeletionTimestamp() == nil && len(cfg.Spec.Vars) == 0 &&
		cfg.Status.AppliedConfig != nil && !hasVarRefs(cfg.Status.AppliedConfig) &&
		cfg.IsConfigConditionReady() && !hasNewContent(ctx, cfg)
}

// recordApplied updates the TargetSnapshot after a confirmed transaction: an
// entry for every config that was applied, none for the released ones, and
// the schema they were applied with. Entries are kept as they are when nothing
// changed, so a transaction that resends configs does not rewrite them.
func (r *Transactor) recordApplied(
	ctx context.Context,
	target *configv1.Target,
	state *desiredState,
	applied map[string]*config.Config,
	released map[string]*config.Config,
	schema *configv1.ConfigStatusLastKnownGoodSchema,
) error {
	for key, cfg := range applied {
		d, ok := state.byKey[key]
		if !ok {
			continue
		}
		if entry, ok := state.entries[cfg.GetName()]; ok && !d.differsFrom(entry, cfg) {
			continue
		}
		entry, err := r.snapshotEntry(cfg, d)
		if err != nil {
			return fmt.Errorf("config %s: %w", key, err)
		}
		state.entries[cfg.GetName()] = entry
	}
	for _, cfg := range released {
		delete(state.entries, cfg.GetName())
		delete(state.carried, cfg.GetName())
	}
	return r.saveSnapshot(ctx, target, state, schema)
}

// saveSnapshot writes state.entries, and the carried entries they do not
// replace, as the TargetSnapshot of target, when that differs from the
// stored one. Every entry in state.entries is first moved to the current
// form: one encrypted with a key that is not the primary is re-encrypted, so
// the snapshot carries one config.sdcio.dev/keyid label, the primary (none
// without a keyring). A carried entry is written as it is stored. schema
// replaces the snapshot's; nil keeps it. No snapshot is created for a target
// with nothing applied.
//
// A locked snapshot (encrypted entries, no keyring) is not written at all:
// rewriting it would replace its encrypted entries, and a missing mount must
// not erase the record of what was applied. With the config snapshot service
// nothing is written: the data-server has written it already.
func (r *Transactor) saveSnapshot(
	ctx context.Context,
	target *configv1.Target,
	state *desiredState,
	schema *configv1.ConfigStatusLastKnownGoodSchema,
) error {
	if r.snapshots != nil {
		return nil
	}
	log := log.FromContext(ctx)
	if state.locked {
		log.Debug("not writing the TargetSnapshot: it holds encrypted entries and no keyring is mounted")
		return nil
	}

	for name, entry := range state.entries {
		if r.keyring == nil || !r.keyring.NeedsReencryption(entry.Payload) {
			continue
		}
		rewrapped, err := r.keyring.Reencrypt(entry.Payload)
		if err != nil {
			// it was opened when it was loaded, so the key went in between:
			// keep it as it is, its config is sent again next time
			log.Warn("a snapshot entry cannot be re-encrypted, it is kept as it is", "config", name, "err", err)
			state.carried[name] = entry
			delete(state.entries, name)
			continue
		}
		entry.Payload = rewrapped
		state.entries[name] = entry
	}

	configs := maps.Clone(state.entries)
	for name, entry := range state.carried {
		if _, replaced := configs[name]; !replaced {
			configs[name] = entry
		}
	}

	snap := state.snapshot
	if snap == nil {
		if len(configs) == 0 {
			return nil
		}
		snap = configv1.BuildTargetSnapshot(metav1.ObjectMeta{
			Name:            target.GetName(),
			Namespace:       target.GetNamespace(),
			OwnerReferences: []metav1.OwnerReference{target.GetOwnerReference()},
		}, configv1.TargetSnapshotSpec{})
	} else {
		snap = snap.DeepCopy()
	}
	snap.Spec.Configs = configs
	if schema != nil {
		snap.Spec.LastKnownGoodSchema = schema.DeepCopy()
	}
	if snap.Labels == nil {
		snap.Labels = map[string]string{}
	}
	snap.Labels[config.TargetNameKey] = target.GetName()
	if r.keyring != nil {
		snap.Labels[config.EncryptionKeyIDKey] = r.keyring.PrimaryID()
	} else {
		delete(snap.Labels, config.EncryptionKeyIDKey)
	}

	if state.snapshot == nil {
		if err := r.client.Create(ctx, snap); err != nil {
			return fmt.Errorf("cannot create target snapshot: %w", err)
		}
	} else if !reflect.DeepEqual(state.snapshot.Spec, snap.Spec) || !reflect.DeepEqual(state.snapshot.Labels, snap.Labels) {
		if err := r.client.Update(ctx, snap); err != nil {
			return fmt.Errorf("cannot update target snapshot: %w", err)
		}
	}
	state.snapshot = snap
	return nil
}

// snapshotEntry is what the snapshot records for a config that was applied:
// for a Config with vars its SensitiveConfig (the resolved config and its
// sensitive paths), for the others its spec, sealed (see seal) with the
// fingerprint plainDesired computed for d. The entry carries the Config's
// UID.
func (r *Transactor) snapshotEntry(cfg *config.Config, d desired) (configv1.TargetSnapshotEntry, error) {
	if sc := d.resolved; sc != nil {
		return configv1.TargetSnapshotEntry{
			UID:            cfg.GetUID(),
			Generation:     sc.Generation,
			ConfigHash:     sc.ConfigHash,
			Lifecycle:      sc.Lifecycle.DeepCopy(),
			Priority:       sc.Priority,
			Revertive:      ptrCopy(sc.Revertive),
			Payload:        *sc.Payload.DeepCopy(),
			SensitivePaths: slices.Clone(sc.SensitivePaths),
		}, nil
	}
	payload, err := r.seal(d.plain)
	if err != nil {
		return configv1.TargetSnapshotEntry{}, err
	}

	spec := &configv1.ConfigSpec{}
	if err := configv1.Convert_config_ConfigSpec_To_v1_ConfigSpec(&cfg.Spec, spec, nil); err != nil {
		return configv1.TargetSnapshotEntry{}, err
	}
	hash, err := spec.GetHash()
	if err != nil {
		return configv1.TargetSnapshotEntry{}, err
	}
	return configv1.TargetSnapshotEntry{
		UID:        cfg.GetUID(),
		Generation: cfg.GetGeneration(),
		ConfigHash: hash,
		Lifecycle:  spec.Lifecycle,
		Priority:   int64(spec.Priority),
		Revertive:  spec.Revertive,
		Payload:    payload,
	}, nil
}

func ptrCopy[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// --- entry payloads ---

func (r *Transactor) seal(plain []byte) (configv1.EncryptedPayload, error) {
	return configsnapshot.Seal(r.keyring, plain)
}

func (r *Transactor) open(p configv1.EncryptedPayload) ([]byte, error) {
	return configsnapshot.Open(r.keyring, p)
}

func (r *Transactor) fingerprint(plain []byte) string {
	return configsnapshot.Fingerprint(r.keyring, plain)
}

// hasVarRefs reports whether spec declares vars or references one: its
// blobs then hold ${vars.<name>}, never values, and must not be sent.
func hasVarRefs(spec *config.ConfigSpec) bool {
	if len(spec.Vars) > 0 {
		return true
	}
	for _, blob := range spec.Config {
		if strings.Contains(string(blob.Value.Raw), "${vars.") {
			return true
		}
	}
	return false
}

// --- recovery ---

// replayIntent is the intent recovery replays for cfg: from its entry in
// the snapshot, nothing else. ok is false when there is none, or it cannot be
// replayed: the Config is then transacted once the target is recovered.
func (r *Transactor) replayIntent(ctx context.Context, state *desiredState, cfg *config.Config) (*sdcpb.TransactionIntent, bool) {
	entry, ok := state.entries[cfg.GetName()]
	if !ok {
		return nil, false
	}
	intent, err := r.entryIntent(cfg, entry)
	if err != nil {
		log.FromContext(ctx).Warn("cannot replay the snapshot entry, the config is transacted once recovered",
			"config", cfg.GetName(), "err", err)
		return nil, false
	}
	return intent, true
}

// entryIntent is the recovery intent of a snapshot entry: what was applied,
// with the priority and revertive setting it was applied with.
func (r *Transactor) entryIntent(cfg *config.Config, entry configv1.TargetSnapshotEntry) (*sdcpb.TransactionIntent, error) {
	plain, err := r.open(entry.Payload)
	if err != nil {
		return nil, err
	}
	var blobs []configv1.ConfigBlob
	if err := json.Unmarshal(plain, &blobs); err != nil {
		return nil, err
	}
	return config.BuildIntent(config.IntentReplay, config.IntentSource{
		Name:           config.GetGVKNSN(cfg),
		Priority:       int32(entry.Priority),
		Revertive:      entry.IsRevertive(),
		Blobs:          internalBlobs(blobs),
		SensitivePaths: entry.SensitivePaths,
	})
}
