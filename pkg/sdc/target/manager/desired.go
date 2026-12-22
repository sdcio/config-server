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
// After a confirmed transaction the TargetSnapshot of the target records, per
// Config, what was applied: the SensitiveConfig spec for a Config with vars,
// the encrypted spec for the others. It is what change detection compares
// against and what recovery replays. Config.status.appliedConfig is still
// written, as the user's view of the applied spec (for a Config with vars it
// has the references, not the values); recovery only falls back on it for a
// Config without vars that has no snapshot entry yet, e.g. right after an
// upgrade.
//
// All of this needs the keyring: it decrypts SensitiveConfigs and encrypts
// snapshot entries. Without one (no config-keyring Secret mounted) the
// transactor works as it did before TargetSnapshot existed, and Configs with
// vars stay Pending.

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/henderiw/logger/log"
	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TransactorOption configures a Transactor.
type TransactorOption func(*Transactor)

// WithKeyRing gives the transactor the keyring, to read SensitiveConfigs and
// to keep the TargetSnapshot. nil means no keyring is mounted.
func WithKeyRing(kr *keyring.KeyRing) TransactorOption {
	return func(t *Transactor) { t.keyring = kr }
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
// of what was last applied. snapshot is nil when there is no keyring (then it
// is not used at all) or no snapshot yet.
type desiredState struct {
	byKey map[string]desired
	// held are the Configs that cannot be transacted yet, with their outcome.
	held     map[string]condv1.Condition
	snapshot *configv1.TargetSnapshot
	// useSnapshot is false without a keyring.
	useSnapshot bool
}

// loadDesired works out what every listed Config that is not being deleted
// asks for. A Config with vars needs its SensitiveConfig, resolved for its
// current generation and decryptable; otherwise it is held.
func (r *Transactor) loadDesired(ctx context.Context, target *configv1.Target, cfgs *configv1.ConfigList) (*desiredState, error) {
	state := &desiredState{
		byKey:       make(map[string]desired, len(cfgs.Items)),
		held:        map[string]condv1.Condition{},
		useSnapshot: r.keyring != nil,
	}
	if state.useSnapshot {
		snap, err := r.getSnapshot(ctx, target.GetNamespacedName())
		if err != nil {
			return nil, err
		}
		state.snapshot = snap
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
	return state, nil
}

// plainDesired is what a Config without vars asks for: its spec. Its
// plainHash is the keyring's keyed fingerprint, like the resolver's for a
// SensitiveConfig, so every snapshot entry is fingerprinted the same way.
// Without a keyring there is no snapshot to compare with, and no plainHash.
func (r *Transactor) plainDesired(blobs []configv1.ConfigBlob) (desired, error) {
	plain, err := json.Marshal(blobs)
	if err != nil {
		return desired{}, err
	}
	d := desired{blobs: blobs, plain: plain}
	if r.keyring != nil {
		d.plainHash = r.keyring.Fingerprint(plain)
	}
	return d, nil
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
// applied to the target. With a snapshot entry that is a comparison with the
// entry. Without one, a Config with vars is new; a Config without vars falls
// back to its appliedConfig, as before TargetSnapshot existed, so an upgrade
// does not resend every config.
func (s *desiredState) changed(ctx context.Context, cfg *config.Config) bool {
	if s.useSnapshot && s.snapshot != nil {
		if entry, ok := s.snapshot.Spec.Configs[cfg.GetName()]; ok {
			return s.byKey[config.GetGVKNSN(cfg)].differsFrom(entry, cfg)
		}
	}
	if len(cfg.Spec.Vars) > 0 {
		return true
	}
	return hasNewContent(ctx, cfg)
}

// differsFrom reports whether d, for cfg, is not what entry recorded.
func (d desired) differsFrom(entry configv1.SensitiveConfigSpec, cfg *config.Config) bool {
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

// intentUpdate turns blobs into the updates of an intent.
func intentUpdate(blobs []configv1.ConfigBlob) ([]*sdcpb.Update, error) {
	update := make([]*sdcpb.Update, 0, len(blobs))
	for _, blob := range blobs {
		path, err := sdcpb.ParsePath(blob.Path)
		if err != nil {
			return nil, err
		}
		update = append(update, &sdcpb.Update{
			Path:  path,
			Value: &sdcpb.TypedValue{Value: &sdcpb.TypedValue_JsonVal{JsonVal: blob.Value.Raw}},
		})
	}
	return update, nil
}

// sensitivePaths parses the keyless paths of a SensitiveConfig.
func sensitivePaths(paths []string) ([]*sdcpb.Path, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out := make([]*sdcpb.Path, 0, len(paths))
	for _, p := range paths {
		path, err := sdcpb.ParsePath(p)
		if err != nil {
			return nil, fmt.Errorf("sensitive path %q: %w", p, err)
		}
		out = append(out, path)
	}
	return out, nil
}

// --- TargetSnapshot ---

// getSnapshot returns the TargetSnapshot of the target, or nil if there is
// none yet.
func (r *Transactor) getSnapshot(ctx context.Context, key types.NamespacedName) (*configv1.TargetSnapshot, error) {
	snap := &configv1.TargetSnapshot{}
	if err := r.client.Get(ctx, key, snap); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot get target snapshot: %w", err)
	}
	return snap, nil
}

// recordApplied updates the TargetSnapshot after a confirmed transaction: an
// entry for every config that was applied, none for the released ones, and
// the schema they were applied with. Entries are kept as they are when nothing
// changed, so a transaction that resends configs does not rewrite them, and
// every entry ends up on the primary key, so the snapshot carries one
// config.sdcio.dev/keyid label. Without a keyring there is no snapshot.
func (r *Transactor) recordApplied(
	ctx context.Context,
	target *configv1.Target,
	state *desiredState,
	applied map[string]*config.Config,
	released map[string]*config.Config,
	schema *configv1.ConfigStatusLastKnownGoodSchema,
) error {
	if !state.useSnapshot {
		return nil
	}
	log := log.FromContext(ctx)

	snap := state.snapshot
	if snap == nil {
		snap = configv1.BuildTargetSnapshot(metav1.ObjectMeta{
			Name:            target.GetName(),
			Namespace:       target.GetNamespace(),
			Labels:          map[string]string{config.TargetNameKey: target.GetName()},
			OwnerReferences: []metav1.OwnerReference{target.GetOwnerReference()},
		}, configv1.TargetSnapshotSpec{})
	} else {
		snap = snap.DeepCopy()
	}
	if snap.Spec.Configs == nil {
		snap.Spec.Configs = map[string]configv1.SensitiveConfigSpec{}
	}

	for key, cfg := range applied {
		d, ok := state.byKey[key]
		if !ok {
			continue
		}
		if entry, ok := snap.Spec.Configs[cfg.GetName()]; ok && !d.differsFrom(entry, cfg) {
			continue
		}
		entry, err := r.snapshotEntry(cfg, d)
		if err != nil {
			return fmt.Errorf("config %s: %w", key, err)
		}
		snap.Spec.Configs[cfg.GetName()] = entry
	}
	for _, cfg := range released {
		delete(snap.Spec.Configs, cfg.GetName())
	}
	for name, entry := range snap.Spec.Configs {
		if !r.keyring.NeedsReencryption(entry.Payload) {
			continue
		}
		rewrapped, err := r.rewrap(entry.Payload)
		if err != nil {
			// replaying it would fail too: recovery then falls back on what
			// the Config has, and the next transaction of it writes a new one
			log.Warn("dropping a snapshot entry that cannot be re-encrypted", "config", name, "err", err)
			delete(snap.Spec.Configs, name)
			continue
		}
		entry.Payload = rewrapped
		snap.Spec.Configs[name] = entry
	}
	snap.Spec.LastKnownGoodSchema = schema.DeepCopy()
	if snap.Labels == nil {
		snap.Labels = map[string]string{}
	}
	snap.Labels[config.TargetNameKey] = target.GetName()
	snap.Labels[config.EncryptionKeyIDKey] = r.keyring.PrimaryID()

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
// its SensitiveConfig spec for a Config with vars, its encrypted spec for the
// others.
func (r *Transactor) snapshotEntry(cfg *config.Config, d desired) (configv1.SensitiveConfigSpec, error) {
	if d.resolved != nil {
		return *d.resolved.DeepCopy(), nil
	}
	payload, err := r.keyring.Encrypt(d.plain)
	if err != nil {
		return configv1.SensitiveConfigSpec{}, err
	}
	payload.PlainHash = d.plainHash

	spec := &configv1.ConfigSpec{}
	if err := configv1.Convert_config_ConfigSpec_To_v1_ConfigSpec(&cfg.Spec, spec, nil); err != nil {
		return configv1.SensitiveConfigSpec{}, err
	}
	hash, err := spec.GetHash()
	if err != nil {
		return configv1.SensitiveConfigSpec{}, err
	}
	return configv1.SensitiveConfigSpec{
		Lifecycle:  spec.Lifecycle,
		Priority:   int64(spec.Priority),
		Revertive:  spec.Revertive,
		Generation: cfg.GetGeneration(),
		ConfigHash: hash,
		Payload:    payload,
	}, nil
}

// rewrap re-encrypts a payload under the primary key, keeping its PlainHash.
func (r *Transactor) rewrap(p configv1.EncryptedPayload) (configv1.EncryptedPayload, error) {
	plain, err := r.keyring.Decrypt(p)
	if err != nil {
		return configv1.EncryptedPayload{}, err
	}
	out, err := r.keyring.Encrypt(plain)
	if err != nil {
		return configv1.EncryptedPayload{}, err
	}
	out.PlainHash = p.PlainHash
	return out, nil
}

// --- recovery ---

// replayIntent is the intent recovery replays for cfg: from its snapshot
// entry when there is one that decrypts, otherwise, for a Config without vars,
// from its appliedConfig. ok is false when there is nothing to replay: a
// Config with vars is then transacted again once the target is recovered.
func (r *Transactor) replayIntent(ctx context.Context, snap *configv1.TargetSnapshot, cfg *config.Config) (*sdcpb.TransactionIntent, bool, error) {
	log := log.FromContext(ctx)
	if r.keyring != nil && snap != nil {
		if entry, ok := snap.Spec.Configs[cfg.GetName()]; ok {
			intent, err := r.entryIntent(cfg, entry)
			if err == nil {
				return intent, true, nil
			}
			log.Warn("cannot replay the snapshot entry, falling back on the config", "config", cfg.GetName(), "err", err)
		}
	}
	if len(cfg.Spec.Vars) > 0 || cfg.Status.AppliedConfig == nil {
		return nil, false, nil
	}
	update, err := config.GetIntentUpdate(cfg, false)
	if err != nil {
		return nil, false, err
	}
	return &sdcpb.TransactionIntent{
		Intent:            config.GetGVKNSN(cfg),
		Priority:          int32(cfg.Spec.Priority),
		Update:            update,
		NonRevertive:      !cfg.IsRevertive(),
		PreviouslyApplied: true,
	}, true, nil
}

// entryIntent is the recovery intent of a snapshot entry.
func (r *Transactor) entryIntent(cfg *config.Config, entry configv1.SensitiveConfigSpec) (*sdcpb.TransactionIntent, error) {
	plain, err := r.keyring.Decrypt(entry.Payload)
	if err != nil {
		return nil, err
	}
	var blobs []configv1.ConfigBlob
	if err := json.Unmarshal(plain, &blobs); err != nil {
		return nil, err
	}
	update, err := intentUpdate(blobs)
	if err != nil {
		return nil, err
	}
	paths, err := sensitivePaths(entry.SensitivePaths)
	if err != nil {
		return nil, err
	}
	sc := &configv1.SensitiveConfig{Spec: entry}
	return &sdcpb.TransactionIntent{
		Intent:            config.GetGVKNSN(cfg),
		Priority:          int32(entry.Priority),
		Update:            update,
		NonRevertive:      !sc.IsRevertive(),
		PreviouslyApplied: true,
		SensitivePaths:    paths,
	}, nil
}