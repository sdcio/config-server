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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"

	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	internalconfig "github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	"github.com/sdcio/config-server/pkg/sdc/configsnapshot"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func testKeyRing(t *testing.T) *keyring.KeyRing {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"primary": "k1",
		"keys":    map[string]string{"k1": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))},
		"hashKey": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32)),
	})
	require.NoError(t, err)
	kr, err := keyring.NewFromBytes(raw)
	require.NoError(t, err)
	return kr
}

// testKeyRingKeys is a keyring holding ids, with primary as the primary.
// It has the hashKey of testKeyRing, so fingerprints match across rotations,
// and "k1" is testKeyRing's key.
func testKeyRingKeys(t *testing.T, primary string, ids ...string) *keyring.KeyRing {
	t.Helper()
	keys := map[string]string{}
	for _, id := range ids {
		b := byte(7)
		if id != "k1" {
			b = id[len(id)-1]
		}
		keys[id] = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
	}
	raw, err := json.Marshal(map[string]any{
		"primary": primary,
		"keys":    keys,
		"hashKey": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32)),
	})
	require.NoError(t, err)
	kr, err := keyring.NewFromBytes(raw)
	require.NoError(t, err)
	return kr
}

var errInjected = errors.New("injected write failure")

// failingClient fails TargetSnapshot creates and updates while failSnapshot
// is set, and Config status applies while failStatus is set.
type failingClient struct {
	client.WithWatch
	failSnapshot bool
	failStatus   bool
}

func (f *failingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*configv1.TargetSnapshot); ok && f.failSnapshot {
		return errInjected
	}
	return f.WithWatch.Create(ctx, obj, opts...)
}

func (f *failingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*configv1.TargetSnapshot); ok && f.failSnapshot {
		return errInjected
	}
	return f.WithWatch.Update(ctx, obj, opts...)
}

func (f *failingClient) Status() client.SubResourceWriter {
	return &failingStatus{SubResourceWriter: f.WithWatch.Status(), f: f}
}

type failingStatus struct {
	client.SubResourceWriter
	f *failingClient
}

func (s *failingStatus) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	if s.f.failStatus {
		return errInjected
	}
	return s.SubResourceWriter.Apply(ctx, obj, opts...)
}

// rewrapSC re-encrypts the SensitiveConfig of name with kr, as the resolver
// does on rotation.
func rewrapSC(t *testing.T, c client.Client, kr *keyring.KeyRing, name string) {
	t.Helper()
	ctx := context.Background()
	sc := &configv1.SensitiveConfig{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, sc))
	payload, err := kr.Reencrypt(sc.Spec.Payload)
	require.NoError(t, err)
	sc.Spec.Payload = payload
	require.NoError(t, c.Update(ctx, sc))
}

const (
	varsBlobPath  = "/system"
	sensitivePath = "/system/password"
)

// newVarsConfig is a Config whose only blob references ${vars.pw}.
func newVarsConfig(name string) *configv1.Config {
	cfg := newTargetConfig(name, 10)
	cfg.UID = types.UID("uid-" + name)
	cfg.Spec.Vars = []configv1.ConfigVar{{
		Name: "pw",
		SecretRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"},
			Key:                  "password",
		},
	}}
	cfg.Spec.Config = []configv1.ConfigBlob{{
		Path:  varsBlobPath,
		Value: runtime.RawExtension{Raw: []byte(`{"password":"${vars.pw}"}`)},
	}}
	return cfg
}

// resolvedSC is the SensitiveConfig the resolver writes for cfg at generation
// gen, with the password resolved to value.
func resolvedSC(t *testing.T, kr *keyring.KeyRing, cfg *configv1.Config, gen int64, value string) *configv1.SensitiveConfig {
	t.Helper()
	plain, err := json.Marshal([]configv1.ConfigBlob{{
		Path:  varsBlobPath,
		Value: runtime.RawExtension{Raw: []byte(`{"password":"` + value + `"}`)},
	}})
	require.NoError(t, err)
	payload, err := kr.Encrypt(plain)
	require.NoError(t, err)
	payload.PlainHash = kr.Fingerprint(plain)
	return &configv1.SensitiveConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cfg.Name,
			Namespace:       cfg.Namespace,
			Labels:          map[string]string{internalconfig.TargetNameKey: "dev1"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cfg, configv1.SchemeGroupVersion.WithKind(configv1.ConfigKind))},
		},
		Spec: configv1.SensitiveConfigSpec{
			Priority:       int64(cfg.Spec.Priority),
			Generation:     gen,
			Payload:        payload,
			SensitivePaths: []string{sensitivePath},
		},
	}
}

func lastIntent(t *testing.T, ds *fakeDataServer, name string) *sdcpb.TransactionIntent {
	t.Helper()
	require.NotEmpty(t, ds.reqs)
	for _, intent := range ds.reqs[len(ds.reqs)-1].GetIntents() {
		if intent.GetIntent() == "default."+name {
			return intent
		}
	}
	t.Fatalf("no intent for %s in the last request", name)
	return nil
}

func getSnapshot(t *testing.T, c client.Client) *configv1.TargetSnapshot {
	t.Helper()
	snap := &configv1.TargetSnapshot{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "dev1"}, snap))
	return snap
}

func pathElems(p *sdcpb.Path) []string {
	out := make([]string, 0, len(p.GetElem()))
	for _, e := range p.GetElem() {
		out = append(out, e.GetName())
	}
	return out
}

// A Config with vars is sent from its SensitiveConfig, with its sensitive
// paths; the snapshot records it, and the Config's appliedConfig keeps the
// references, not the values.
func TestTransact_ConfigWithVarsUsesSensitiveConfig(t *testing.T) {
	ctx := context.Background()
	kr := testKeyRing(t)
	cfg := newVarsConfig("secure")
	sc := resolvedSC(t, kr, cfg, cfg.Generation, "s3cret")
	c := newFakeConfigClient(t, nil, cfg, sc, newTargetConfig("base", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	tr := NewTransactor(c, WithKeyRing(kr))

	_, err := transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.reqs, 1)

	intent := lastIntent(t, ds, "secure")
	require.Len(t, intent.GetUpdate(), 1)
	assert.JSONEq(t, `{"password":"s3cret"}`, string(intent.GetUpdate()[0].GetValue().GetJsonVal()), "the resolved value is sent")
	require.Len(t, intent.GetSensitivePaths(), 1)
	assert.Equal(t, []string{"system", "password"}, pathElems(intent.GetSensitivePaths()[0]))
	assert.Empty(t, lastIntent(t, ds, "base").GetSensitivePaths(), "a config without vars has no sensitive paths")

	assertConfigApplied(t, c, "secure")
	applied := getTargetConfig(t, c, "secure").Status.AppliedConfig
	assert.Contains(t, string(applied.Config[0].Value.Raw), "${vars.pw}", "appliedConfig is the user's spec")

	snap := getSnapshot(t, c)
	assert.Equal(t, "dev1", snap.Labels[internalconfig.TargetNameKey])
	assert.Equal(t, kr.PrimaryID(), snap.Labels[internalconfig.EncryptionKeyIDKey])
	recorded := snap.Spec.Configs["secure"]
	assert.Equal(t, cfg.UID, recorded.UID, "the Config's UID")
	assert.Equal(t, sc.Spec.Payload, recorded.Payload, "the SensitiveConfig's payload, as is")
	assert.Equal(t, sc.Spec.SensitivePaths, recorded.SensitivePaths)
	assert.Equal(t, sc.Spec.ConfigHash, recorded.ConfigHash)
	assert.Equal(t, sc.Spec.Generation, recorded.Generation)
	base, ok := snap.Spec.Configs["base"]
	require.True(t, ok, "a config without vars is recorded too")
	plain, err := kr.Decrypt(base.Payload)
	require.NoError(t, err)
	assert.Contains(t, string(plain), "admin-state", "its entry holds its spec, encrypted")
	assert.NotContains(t, string(snap.Spec.Configs["secure"].Payload.Data), "s3cret", "entries are encrypted")
	require.NotNil(t, snap.Spec.LastKnownGoodSchema)
	assert.Equal(t, "24.10.1", snap.Spec.LastKnownGoodSchema.Version)

	// nothing changed: nothing is sent
	_, err = transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	assert.Len(t, ds.reqs, 1, "unchanged against the snapshot")

	// the Secret changed, the Config did not: the resolver writes a new
	// payload for the same generation, and it is sent
	updated := resolvedSC(t, kr, cfg, cfg.Generation, "n3w")
	current := &configv1.SensitiveConfig{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "secure"}, current))
	current.Spec = updated.Spec
	require.NoError(t, c.Update(ctx, current))

	_, err = transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.reqs, 2)
	assert.JSONEq(t, `{"password":"n3w"}`, string(lastIntent(t, ds, "secure").GetUpdate()[0].GetValue().GetJsonVal()))
	assert.Equal(t, updated.Spec.Payload.PlainHash, getSnapshot(t, c).Spec.Configs["secure"].Payload.PlainHash)
}

// A Config with vars is not transacted until its SensitiveConfig has resolved
// its current generation, or without a keyring; it is Pending meanwhile.
func TestTransact_ConfigWithVarsHeldUntilResolved(t *testing.T) {
	ctx := context.Background()
	kr := testKeyRing(t)
	cfg := newVarsConfig("secure")
	cfg.Generation = 2
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}

	pending := func(t *testing.T, c client.Client, contains string) {
		t.Helper()
		got := getTargetConfig(t, c, "secure").GetCondition(configv1.ConditionTypeConfigReady)
		assert.Equal(t, metav1.ConditionFalse, got.Status)
		assert.Equal(t, string(configv1.ConfigReasonPending), got.Reason)
		assert.Contains(t, got.Message, contains)
		assert.Equal(t, string(configv1.ConfigReasonPending), getTargetConfig(t, c, "secure").GetCondition(condv1.ConditionTypeReady).Reason)
	}

	t.Run("no SensitiveConfig yet", func(t *testing.T) {
		c := newFakeConfigClient(t, nil, cfg.DeepCopy())
		ds := &fakeDataServer{}
		_, err := transact(t, NewTransactor(c, WithKeyRing(kr)), c, target, newTestDatastore(ds))
		require.NoError(t, err)
		assert.Empty(t, ds.reqs, "nothing sent")
		pending(t, c, "no resolver has processed")
		err = c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "dev1"}, &configv1.TargetSnapshot{})
		assert.True(t, apierrors.IsNotFound(err), "no snapshot without an applied config")
	})

	t.Run("resolved for an older generation", func(t *testing.T) {
		c := newFakeConfigClient(t, nil, cfg.DeepCopy(), resolvedSC(t, kr, cfg, 1, "s3cret"))
		ds := &fakeDataServer{}
		_, err := transact(t, NewTransactor(c, WithKeyRing(kr)), c, target, newTestDatastore(ds))
		require.NoError(t, err)
		assert.Empty(t, ds.reqs)
		pending(t, c, "generation 2")
	})

	t.Run("not owned by the config", func(t *testing.T) {
		sc := resolvedSC(t, kr, cfg, 2, "s3cret")
		sc.OwnerReferences[0].UID = "someone-else"
		c := newFakeConfigClient(t, nil, cfg.DeepCopy(), sc)
		ds := &fakeDataServer{}
		_, err := transact(t, NewTransactor(c, WithKeyRing(kr)), c, target, newTestDatastore(ds))
		require.NoError(t, err)
		assert.Empty(t, ds.reqs)
		pending(t, c, "no resolver has processed")
	})

	t.Run("no keyring", func(t *testing.T) {
		c := newFakeConfigClient(t, nil, cfg.DeepCopy(), resolvedSC(t, kr, cfg, 2, "s3cret"), newTargetConfig("base", 20))
		ds := &fakeDataServer{}
		_, err := transact(t, NewTransactor(c), c, target, newTestDatastore(ds))
		require.NoError(t, err)
		require.Len(t, ds.reqs, 1, "the other configs are still transacted")
		assert.Len(t, ds.reqs[0].GetIntents(), 1)
		lastIntent(t, ds, "base")
		pending(t, c, "keyring")
	})
}

// A released Config leaves the snapshot.
func TestTransact_DeleteRemovesSnapshotEntry(t *testing.T) {
	kr := testKeyRing(t)
	c := newFakeConfigClient(t, nil, newTargetConfig("a", 10), newTargetConfig("b", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	tr := NewTransactor(c, WithKeyRing(kr))

	_, err := transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, getSnapshot(t, c).Spec.Configs, 2)

	deleteConfig(t, c, "b")
	_, err = transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	assertConfigGone(t, c, "b")
	configs := getSnapshot(t, c).Spec.Configs
	assert.Contains(t, configs, "a")
	assert.NotContains(t, configs, "b")
}

// Recovery replays the snapshot: the resolved values and sensitive paths of a
// Config with vars. A Config without vars that has no entry but was applied
// (right after an upgrade) is adopted into the snapshot first, then replayed
// from it.
func TestRecoverConfigs_FromSnapshot(t *testing.T) {
	ctx := context.Background()
	kr := testKeyRing(t)
	cfg := newVarsConfig("secure")
	legacy := newTargetConfig("legacy", 30)
	legacy.Status.AppliedConfig = legacy.Spec.DeepCopy()
	legacy.SetConditions(configv1.ConfigReady(legacy.Generation, ""))
	c := newFakeConfigClient(t, nil, cfg, resolvedSC(t, kr, cfg, cfg.Generation, "s3cret"), legacy)
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	recovered := false
	dsctx.MarkRecovered = func(b bool) { recovered = b }

	tr := NewTransactor(c, WithKeyRing(kr))
	_, err := transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.reqs, 1)

	// "legacy" as it would be right after an upgrade: applied (appliedConfig)
	// but not in the snapshot
	snap := getSnapshot(t, c)
	require.Contains(t, snap.Spec.Configs, "legacy")
	delete(snap.Spec.Configs, "legacy")
	require.NoError(t, c.Update(ctx, snap))

	// recovery runs on the runtime's transactor
	msg, err := NewTransactor(c, WithKeyRing(kr)).RecoverConfigs(ctx, target, dsctx)
	require.NoError(t, err)
	assert.Nil(t, msg)
	assert.True(t, recovered)
	require.Len(t, ds.reqs, 2)

	secure := lastIntent(t, ds, "secure")
	assert.True(t, secure.GetPreviouslyApplied())
	assert.JSONEq(t, `{"password":"s3cret"}`, string(secure.GetUpdate()[0].GetValue().GetJsonVal()), "replayed from the snapshot")
	require.Len(t, secure.GetSensitivePaths(), 1)
	assert.Equal(t, []string{"system", "password"}, pathElems(secure.GetSensitivePaths()[0]))

	adopted := lastIntent(t, ds, "legacy")
	assert.True(t, adopted.GetPreviouslyApplied())
	assert.JSONEq(t, `{"admin-state":"enable"}`, string(adopted.GetUpdate()[0].GetValue().GetJsonVal()), "replayed from its adopted entry")
	assert.Contains(t, getSnapshot(t, c).Spec.Configs, "legacy", "adopted into the snapshot")

	for _, name := range []string{"secure", "legacy"} {
		assert.True(t, getTargetConfig(t, c, name).GetCondition(configv1.ConditionTypeConfigReady).IsTrue(), "%s: recovered", name)
	}
}

// A Config with vars and no snapshot entry has nothing to replay, and is not
// adopted: its appliedConfig has the references, not the values.
func TestRecoverConfigs_ConfigWithVarsNotReplayedFromAppliedConfig(t *testing.T) {
	kr := testKeyRing(t)
	cfg := newVarsConfig("secure")
	cfg.Status.AppliedConfig = cfg.Spec.DeepCopy()
	c := newFakeConfigClient(t, nil, cfg, newTargetConfig("base", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	dsctx.MarkRecovered = func(bool) {}

	for _, tr := range []*Transactor{NewTransactor(c), NewTransactor(c, WithKeyRing(kr))} {
		ds.reqs = nil
		_, err := tr.RecoverConfigs(context.Background(), target, dsctx)
		require.NoError(t, err)
		for _, req := range ds.reqs {
			for _, intent := range req.GetIntents() {
				assert.NotEqual(t, "default.secure", intent.GetIntent(), "placeholders must never be replayed")
			}
		}
	}
}

// #589 review 1: an entry whose key was retired counts as absent. The Config
// is sent again rather than taken as applied (recovery could not replay it),
// and the snapshot gets entries on the current key.
func TestTransact_UndecryptableEntryIsSentAgain(t *testing.T) {
	kr1 := testKeyRing(t)
	cfg := newVarsConfig("secure")
	c := newFakeConfigClient(t, nil, cfg, resolvedSC(t, kr1, cfg, cfg.Generation, "s3cret"), newTargetConfig("base", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}

	_, err := transact(t, NewTransactor(c, WithKeyRing(kr1)), c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.reqs, 1)

	// k1 is retired: the resolver moved the SensitiveConfig to k2, the
	// snapshot entries are still on k1
	rewrapSC(t, c, testKeyRingKeys(t, "k2", "k1", "k2"), "secure")
	kr2 := testKeyRingKeys(t, "k2", "k2")

	_, err = transact(t, NewTransactor(c, WithKeyRing(kr2)), c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.reqs, 2, "sent again: its entry cannot be replayed")
	assert.JSONEq(t, `{"password":"s3cret"}`, string(lastIntent(t, ds, "secure").GetUpdate()[0].GetValue().GetJsonVal()))

	snap := getSnapshot(t, c)
	assert.Equal(t, "k2", snap.Labels[internalconfig.EncryptionKeyIDKey])
	for _, name := range []string{"secure", "base"} {
		entry, ok := snap.Spec.Configs[name]
		require.True(t, ok, "%s: has an entry", name)
		assert.Equal(t, "k2", entry.Payload.KeyID, "%s: on the current key", name)
		_, err := kr2.Decrypt(entry.Payload)
		assert.NoError(t, err, "%s: decrypts", name)
	}
}

// A snapshot write moves every entry to the primary key and keeps its
// fingerprint, so the entries of configs sent unchanged are not resent.
func TestTransact_SnapshotWriteReencryptsEntries(t *testing.T) {
	ctx := context.Background()
	kr1 := testKeyRing(t)
	cfg := newVarsConfig("secure")
	c := newFakeConfigClient(t, nil, cfg, resolvedSC(t, kr1, cfg, cfg.Generation, "s3cret"), newTargetConfig("base", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}

	_, err := transact(t, NewTransactor(c, WithKeyRing(kr1)), c, target, newTestDatastore(ds))
	require.NoError(t, err)
	before := getSnapshot(t, c).Spec.Configs["secure"].Payload.PlainHash

	// rotate to k2 (k1 still held) and change base, so a transaction runs
	rotated := testKeyRingKeys(t, "k2", "k1", "k2")
	rewrapSC(t, c, rotated, "secure")
	base := getTargetConfig(t, c, "base")
	base.Spec.Config[0].Value = runtime.RawExtension{Raw: []byte(`{"admin-state":"disable"}`)}
	base.Generation = 2
	require.NoError(t, c.Update(ctx, base))

	_, err = transact(t, NewTransactor(c, WithKeyRing(rotated)), c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.reqs, 2)

	snap := getSnapshot(t, c)
	assert.Equal(t, "k2", snap.Labels[internalconfig.EncryptionKeyIDKey])
	for name, entry := range snap.Spec.Configs {
		assert.Equal(t, "k2", entry.Payload.KeyID, "%s: re-encrypted", name)
		assert.False(t, rotated.NeedsReencryption(entry.Payload), "%s: current", name)
	}
	assert.Equal(t, before, snap.Spec.Configs["secure"].Payload.PlainHash, "the fingerprint is kept")
	plain, err := rotated.Decrypt(snap.Spec.Configs["base"].Payload)
	require.NoError(t, err)
	assert.Contains(t, string(plain), "disable", "base: the new spec")
}

// #589 review 4: the snapshot was written after the transaction, the status
// write failed. The retry sends the config again so its status catches up.
func TestTransact_FailedStatusWriteIsRepaired(t *testing.T) {
	ctx := context.Background()
	kr := testKeyRing(t)
	fc := &failingClient{WithWatch: newFakeConfigClient(t, nil, newTargetConfig("base", 10))}
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	tr := NewTransactor(fc, WithKeyRing(kr))

	_, err := transact(t, tr, fc, target, newTestDatastore(ds))
	require.NoError(t, err)

	base := getTargetConfig(t, fc, "base")
	base.Spec.Config[0].Value = runtime.RawExtension{Raw: []byte(`{"admin-state":"disable"}`)}
	base.Generation = 2
	require.NoError(t, fc.Update(ctx, base))

	fc.failStatus = true
	_, err = transact(t, tr, fc, target, newTestDatastore(ds))
	require.ErrorIs(t, err, errInjected)
	require.Len(t, ds.reqs, 2)
	assert.Equal(t, int64(2), getSnapshot(t, fc).Spec.Configs["base"].Generation, "the snapshot has generation 2")
	assert.Equal(t, int64(1), getTargetConfig(t, fc, "base").GetCondition(configv1.ConditionTypeConfigReady).ObservedGeneration,
		"the status is behind")

	fc.failStatus = false
	_, err = transact(t, tr, fc, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.reqs, 3, "sent again for its status")
	cfg := getTargetConfig(t, fc, "base")
	ready := cfg.GetCondition(configv1.ConditionTypeConfigReady)
	assert.True(t, ready.IsTrue())
	assert.Equal(t, int64(2), ready.ObservedGeneration)
	require.NotNil(t, cfg.Status.AppliedConfig)
	assert.JSONEq(t, `{"admin-state":"disable"}`, string(cfg.Status.AppliedConfig.Config[0].Value.Raw))
	assert.NotNil(t, cfg.Status.LastAppliedTime, "applied now")

	_, err = transact(t, tr, fc, target, newTestDatastore(ds))
	require.NoError(t, err)
	assert.Len(t, ds.reqs, 3, "then nothing is sent")
}

// #589 review 4: the first snapshot write failed, the status was written.
// The next reconcile records the applied config without sending it.
func TestTransact_FailedSnapshotWriteIsRepaired(t *testing.T) {
	kr := testKeyRing(t)
	fc := &failingClient{WithWatch: newFakeConfigClient(t, nil, newTargetConfig("base", 10))}
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	tr := NewTransactor(fc, WithKeyRing(kr))

	fc.failSnapshot = true
	_, err := transact(t, tr, fc, target, newTestDatastore(ds))
	require.ErrorIs(t, err, errInjected)
	assertConfigApplied(t, fc, "base")
	err = fc.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "dev1"}, &configv1.TargetSnapshot{})
	require.True(t, apierrors.IsNotFound(err), "no snapshot yet")

	fc.failSnapshot = false
	_, err = transact(t, tr, fc, target, newTestDatastore(ds))
	require.NoError(t, err)
	assert.Len(t, ds.reqs, 1, "not sent again")
	entry, ok := getSnapshot(t, fc).Spec.Configs["base"]
	require.True(t, ok, "recorded")
	plain, err := kr.Decrypt(entry.Payload)
	require.NoError(t, err)
	assert.Contains(t, string(plain), "admin-state")
}

// #589 review 2: a Config with vars failed unrecoverably. It stays failed
// while it asks for the same, and is sent again once its Secret, and so its
// SensitiveConfig, changed. A new transactor (a restart) retries it once.
func TestTransact_CorrectedSecretRetriesUnrecoverable(t *testing.T) {
	ctx := context.Background()
	kr := testKeyRing(t)
	cfg := newVarsConfig("secure")
	c := newFakeConfigClient(t, nil, cfg, resolvedSC(t, kr, cfg, cfg.Generation, "bad"))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{fail: sets.New("default.secure")}
	tr := NewTransactor(c, WithKeyRing(kr))

	unrecoverable := func() bool {
		return getTargetConfig(t, c, "secure").GetCondition(configv1.ConditionTypeConfigReady).Reason ==
			string(condv1.ConditionReasonUnrecoverable)
	}

	_, _ = transact(t, tr, c, target, newTestDatastore(ds))
	require.Len(t, ds.reqs, 1)
	require.True(t, unrecoverable())

	_, _ = transact(t, tr, c, target, newTestDatastore(ds))
	assert.Len(t, ds.reqs, 1, "same input: not sent again")

	restarted := NewTransactor(c, WithKeyRing(kr))
	_, _ = transact(t, restarted, c, target, newTestDatastore(ds))
	assert.Len(t, ds.reqs, 2, "after a restart: retried once")
	_, _ = transact(t, restarted, c, target, newTestDatastore(ds))
	assert.Len(t, ds.reqs, 2, "and not again")

	// the Secret is corrected: the resolver writes a new payload for the same
	// generation
	fixed := resolvedSC(t, kr, cfg, cfg.Generation, "good")
	current := &configv1.SensitiveConfig{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "secure"}, current))
	current.Spec = fixed.Spec
	require.NoError(t, c.Update(ctx, current))
	ds.fail = nil

	_, err := transact(t, restarted, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.reqs, 3, "the corrected Secret is sent")
	assert.JSONEq(t, `{"password":"good"}`, string(lastIntent(t, ds, "secure").GetUpdate()[0].GetValue().GetJsonVal()))
	assertConfigApplied(t, c, "secure")
}

// The resolver may run in another pod. A Config with vars that no resolver
// has written ConfigResolverReady on says so; once one has, the message points
// at that condition.
func TestTransact_ConfigWithVarsNoResolverSeen(t *testing.T) {
	ctx := context.Background()
	kr := testKeyRing(t)
	cfg := newVarsConfig("secure")
	cfg.Status.Conditions = nil // no resolver has run
	c := newFakeConfigClient(t, nil, cfg)
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	tr := NewTransactor(c, WithKeyRing(kr))

	_, err := transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	assert.Empty(t, ds.reqs)
	got := getTargetConfig(t, c, "secure").GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, string(configv1.ConfigReasonPending), got.Reason)
	assert.Contains(t, got.Message, "no resolver has processed")

	seen := getTargetConfig(t, c, "secure")
	seen.SetConditions(configv1.ConfigResolverFailed(seen.GetGeneration(), "secret not found"))
	require.NoError(t, c.Status().Update(ctx, seen))
	_, err = transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	got = getTargetConfig(t, c, "secure").GetCondition(configv1.ConditionTypeConfigReady)
	assert.Contains(t, got.Message, "see the ConfigResolverReady condition")
}

// #589 review 5: the vars were removed from the spec but that is not applied
// yet, and there is no snapshot entry. Recovery replays the snapshot only,
// and the Config is not adopted: its appliedConfig still holds the references.
func TestRecoverConfigs_AppliedVarsNotReplayed(t *testing.T) {
	kr := testKeyRing(t)
	cfg := newTargetConfig("secure", 10)
	cfg.Status.AppliedConfig = newVarsConfig("secure").Spec.DeepCopy()
	c := newFakeConfigClient(t, nil, cfg, newTargetConfig("base", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	dsctx.MarkRecovered = func(bool) {}

	for _, tr := range []*Transactor{NewTransactor(c), NewTransactor(c, WithKeyRing(kr))} {
		ds.reqs = nil
		_, err := tr.RecoverConfigs(context.Background(), target, dsctx)
		require.NoError(t, err)
		for _, req := range ds.reqs {
			for _, intent := range req.GetIntents() {
				assert.NotEqual(t, "default.secure", intent.GetIntent(), "references must never be replayed")
			}
		}
	}
}

// Without a keyring the snapshot is kept too, in clear: an empty keyID, the
// spec as data, a plain SHA-256 fingerprint and no keyid label. It drives
// change detection and recovery as with a keyring.
func TestTransact_SnapshotWithoutKeyRing(t *testing.T) {
	ctx := context.Background()
	c := newFakeConfigClient(t, nil, newTargetConfig("base", 10))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	dsctx.MarkRecovered = func(bool) {}
	tr := NewTransactor(c)

	_, err := transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.reqs, 1)

	snap := getSnapshot(t, c)
	assert.NotContains(t, snap.Labels, internalconfig.EncryptionKeyIDKey)
	entry, ok := snap.Spec.Configs["base"]
	require.True(t, ok)
	assert.Empty(t, entry.Payload.KeyID, "in clear")
	assert.Contains(t, string(entry.Payload.Data), "admin-state")
	sum := sha256.Sum256(entry.Payload.Data)
	assert.Equal(t, hex.EncodeToString(sum[:]), entry.Payload.PlainHash)

	_, err = transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	assert.Len(t, ds.reqs, 1, "unchanged against the snapshot")

	_, err = tr.RecoverConfigs(ctx, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.reqs, 2)
	assert.True(t, lastIntent(t, ds, "base").GetPreviouslyApplied(), "replayed from the snapshot")
}

// Mounting a keyring encrypts the entries kept in clear. Removing it locks
// the snapshot: it is kept encrypted, as it is. Neither resends a config.
func TestTransact_KeyRingMountedAndRemoved(t *testing.T) {
	kr := testKeyRing(t)
	c := newFakeConfigClient(t, nil, newTargetConfig("base", 10))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}

	_, err := transact(t, NewTransactor(c), c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.reqs, 1)

	_, err = transact(t, NewTransactor(c, WithKeyRing(kr)), c, target, newTestDatastore(ds))
	require.NoError(t, err)
	assert.Len(t, ds.reqs, 1, "mounted: not sent again")
	snap := getSnapshot(t, c)
	assert.Equal(t, kr.PrimaryID(), snap.Labels[internalconfig.EncryptionKeyIDKey])
	entry := snap.Spec.Configs["base"]
	assert.Equal(t, kr.PrimaryID(), entry.Payload.KeyID, "encrypted")
	plain, err := kr.Decrypt(entry.Payload)
	require.NoError(t, err)
	assert.Contains(t, string(plain), "admin-state")
	assert.Equal(t, kr.Fingerprint(plain), entry.Payload.PlainHash, "keyed fingerprint")

	_, err = transact(t, NewTransactor(c), c, target, newTestDatastore(ds))
	require.NoError(t, err)
	assert.Len(t, ds.reqs, 1, "removed: not sent again")
	assert.Equal(t, snap, getSnapshot(t, c), "removed: the snapshot is kept as it is")
}

// After an upgrade there is no snapshot. A recovery that runs before any
// transaction adopts the applied configs, replays them and writes the
// snapshot; a config not applied yet is left to the transaction.
func TestRecoverConfigs_AdoptsWithoutSnapshot(t *testing.T) {
	ctx := context.Background()
	applied := newTargetConfig("applied", 10)
	applied.Status.AppliedConfig = applied.Spec.DeepCopy()
	applied.SetConditions(configv1.ConfigReady(applied.GetGeneration(), ""))
	c := newFakeConfigClient(t, nil, applied, newTargetConfig("fresh", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	dsctx.MarkRecovered = func(bool) {}

	_, err := NewTransactor(c).RecoverConfigs(ctx, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.reqs, 1)
	require.Len(t, ds.reqs[0].GetIntents(), 1)
	assert.Equal(t, "default.applied", ds.reqs[0].GetIntents()[0].GetIntent())
	configs := getSnapshot(t, c).Spec.Configs
	assert.Contains(t, configs, "applied")
	assert.NotContains(t, configs, "fresh")
}

// #584 review: an entry records the UID of its Config. A Config deleted and
// recreated with the same name (here without a release, e.g. its finalizer
// was removed) is a new Config: recovery does not replay the old entry for
// it, and its own transaction replaces the entry.
func TestRecreatedConfigDoesNotUseOldEntry(t *testing.T) {
	ctx := context.Background()
	kr := testKeyRing(t)
	c := newFakeConfigClient(t, nil, newTargetConfig("base", 10))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	dsctx.MarkRecovered = func(bool) {}
	tr := NewTransactor(c, WithKeyRing(kr))

	_, err := transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.reqs, 1)

	old := getTargetConfig(t, c, "base")
	old.Finalizers = nil
	require.NoError(t, c.Update(ctx, old))
	require.NoError(t, c.Delete(ctx, old))
	recreated := newTargetConfig("base", 10)
	recreated.UID = "uid-base-2"
	require.NoError(t, c.Create(ctx, recreated))

	_, err = tr.RecoverConfigs(ctx, target, dsctx)
	require.NoError(t, err)
	for _, req := range ds.reqs[1:] {
		for _, intent := range req.GetIntents() {
			assert.NotEqual(t, "default.base", intent.GetIntent(), "the old entry is not replayed for the new config")
		}
	}

	_, err = transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	assert.Equal(t, "default.base", ds.reqs[len(ds.reqs)-1].GetIntents()[0].GetIntent(), "the new config is sent")
	assert.Equal(t, "uid-base-2", string(getSnapshot(t, c).Spec.Configs["base"].UID))
}

// #589 review (faebr): the keyring Secret is missing from the pod. The
// encrypted snapshot is locked: nothing in it is rewritten or dropped, the
// Config without vars is still neither resent nor lost to recovery, and the
// Config with vars is held. Once the keyring is back, the snapshot is
// written again.
func TestTransact_MissingKeyRingLocksSnapshot(t *testing.T) {
	ctx := context.Background()
	kr := testKeyRing(t)
	cfg := newVarsConfig("secure")
	c := newFakeConfigClient(t, nil, cfg, resolvedSC(t, kr, cfg, cfg.Generation, "s3cret"), newTargetConfig("base", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	dsctx.MarkRecovered = func(bool) {}

	_, err := transact(t, NewTransactor(c, WithKeyRing(kr)), c, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.reqs, 1)
	stored := getSnapshot(t, c)

	noKeyRing := NewTransactor(c)
	_, err = transact(t, noKeyRing, c, target, dsctx)
	require.NoError(t, err)
	assert.Len(t, ds.reqs, 1, "nothing is resent")
	assert.Equal(t, stored, getSnapshot(t, c), "the snapshot is kept as it is")
	held := getTargetConfig(t, c, "secure").GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, string(configv1.ConfigReasonPending), held.Reason)
	assert.Contains(t, held.Message, "keyring")

	// a change to the config without vars is applied, the snapshot stays
	base := getTargetConfig(t, c, "base")
	base.Spec.Config[0].Value = runtime.RawExtension{Raw: []byte(`{"admin-state":"disable"}`)}
	base.Generation = 2
	require.NoError(t, c.Update(ctx, base))
	_, err = transact(t, noKeyRing, c, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.reqs, 2)
	assert.Equal(t, stored, getSnapshot(t, c), "still kept as it is")
	_, err = transact(t, noKeyRing, c, target, dsctx)
	require.NoError(t, err)
	assert.Len(t, ds.reqs, 2, "and not resent: adopted from its status")

	// recovery replays the config without vars, not the one with vars
	_, err = noKeyRing.RecoverConfigs(ctx, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.reqs, 3)
	intents := ds.reqs[2].GetIntents()
	require.Len(t, intents, 1)
	assert.Equal(t, "default.base", intents[0].GetIntent())
	assert.Equal(t, stored, getSnapshot(t, c), "recovery does not write it either")

	// the keyring is back: the snapshot is written again, secure keeps its entry
	_, err = transact(t, NewTransactor(c, WithKeyRing(kr)), c, target, dsctx)
	require.NoError(t, err)
	snap := getSnapshot(t, c)
	assert.Equal(t, stored.Spec.Configs["secure"].Payload.PlainHash, snap.Spec.Configs["secure"].Payload.PlainHash)
	plain, err := kr.Decrypt(snap.Spec.Configs["base"].Payload)
	require.NoError(t, err)
	assert.Contains(t, string(plain), "disable", "base: what was applied while it was locked")
}

// #589 review (faebr): an entry that cannot be opened is kept until its
// Config is applied again or released. Here the key is retired and the
// Config with vars cannot be resent yet (its SensitiveConfig is not resolved
// for its new generation): its entry is carried through the snapshot write,
// while the Config without vars is adopted again on the current key.
func TestTransact_UnopenedEntryIsKeptUntilReplaced(t *testing.T) {
	ctx := context.Background()
	kr1 := testKeyRing(t)
	cfg := newVarsConfig("secure")
	c := newFakeConfigClient(t, nil, cfg, resolvedSC(t, kr1, cfg, cfg.Generation, "s3cret"), newTargetConfig("base", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}

	_, err := transact(t, NewTransactor(c, WithKeyRing(kr1)), c, target, newTestDatastore(ds))
	require.NoError(t, err)
	kept := getSnapshot(t, c).Spec.Configs["secure"]

	// k1 is retired, and secure moved on to a generation not resolved yet
	secure := getTargetConfig(t, c, "secure")
	secure.Generation = 2
	require.NoError(t, c.Update(ctx, secure))
	kr2 := testKeyRingKeys(t, "k2", "k2")

	_, err = transact(t, NewTransactor(c, WithKeyRing(kr2)), c, target, newTestDatastore(ds))
	require.NoError(t, err)
	snap := getSnapshot(t, c)
	assert.Equal(t, kept, snap.Spec.Configs["secure"], "kept as it is")
	assert.Equal(t, "k2", snap.Spec.Configs["base"].Payload.KeyID, "base: adopted again on the current key")
}

// newServiceTransactor returns a transactor with the config snapshot service on
// c, and makes ds write to it. kr may be nil.
func newServiceTransactor(t *testing.T, c client.Client, kr *keyring.KeyRing, ds *fakeDataServer) *Transactor {
	t.Helper()
	store, err := configsnapshot.NewStore(c, c, kr)
	require.NoError(t, err)
	ds.snapshots = configsnapshot.NewServer("", store)
	return NewTransactor(c, WithKeyRing(kr), WithSnapshots(store))
}

// With the service the snapshot is written before TransactionSet returns, with
// the fields of the Config, and never by the transactor: not after the confirm,
// and not when there is nothing to send.
func TestService_DataServerIsTheOnlyWriter(t *testing.T) {
	for name, kr := range map[string]*keyring.KeyRing{"keyring": testKeyRing(t), "no keyring": nil} {
		t.Run(name, func(t *testing.T) {
			target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
			c := newFakeConfigClient(t, nil, target.DeepCopy(), newTargetConfig("base", 10))
			ds := &fakeDataServer{}
			tr := newServiceTransactor(t, c, kr, ds)
			var atConfirm *configv1.TargetSnapshot
			ds.onConfirm = func() { atConfirm = getSnapshot(t, c) }

			_, err := transact(t, tr, c, target, newTestDatastore(ds))
			require.NoError(t, err)
			require.NotNil(t, atConfirm)
			assert.Equal(t, atConfirm, getSnapshot(t, c), "not written after the confirm")

			entry := atConfirm.Spec.Configs["base"]
			cfg := getTargetConfig(t, c, "base")
			hash, err := cfg.Spec.GetHash()
			require.NoError(t, err)
			assert.Equal(t, cfg.UID, entry.UID)
			assert.Equal(t, hash, entry.ConfigHash)
			assert.Equal(t, kr == nil, entry.Payload.KeyID == "", "in clear only without a keyring")
			plain, err := configsnapshot.Open(kr, entry.Payload)
			require.NoError(t, err)
			assert.Contains(t, string(plain), "admin-state")

			_, err = transact(t, tr, c, target, newTestDatastore(ds))
			require.NoError(t, err)
			assert.Len(t, ds.reqs, 1, "unchanged against the snapshot")
			assert.Equal(t, atConfirm, getSnapshot(t, c))

			deleteConfig(t, c, "base")
			_, err = transact(t, tr, c, target, newTestDatastore(ds))
			require.NoError(t, err)
			assert.Empty(t, getSnapshot(t, c).Spec.Configs, "removed by the data-server")
		})
	}
}

// A Config with vars is recorded with its resolved content, encrypted.
func TestService_ConfigWithVars(t *testing.T) {
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	kr := testKeyRing(t)
	cfg := newVarsConfig("secure")
	sc := resolvedSC(t, kr, cfg, cfg.Generation, "s3cret")
	c := newFakeConfigClient(t, nil, target.DeepCopy(), cfg, sc)
	ds := &fakeDataServer{}
	tr := newServiceTransactor(t, c, kr, ds)

	_, err := transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	entry := getSnapshot(t, c).Spec.Configs["secure"]
	assert.NotContains(t, string(entry.Payload.Data), "s3cret")
	plain, err := kr.Decrypt(entry.Payload)
	require.NoError(t, err)
	assert.Contains(t, string(plain), "s3cret")
	assert.Equal(t, sc.Spec.Payload.PlainHash, entry.Payload.PlainHash)
	assert.Equal(t, sc.Spec.SensitivePaths, entry.SensitivePaths)

	_, err = transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	assert.Len(t, ds.reqs, 1, "unchanged against the snapshot")
}

// An applied Config without an entry reaches the data-server: recovery replays
// it, and a transaction sends it. Nothing is sent again after that.
func TestService_AppliedConfigWithoutEntryIsRecorded(t *testing.T) {
	setup := func(t *testing.T) (client.Client, *configv1.Target, *fakeDataServer, *Transactor, *DatastoreHandle) {
		target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
		applied := newTargetConfig("applied", 10)
		applied.Status.AppliedConfig = applied.Spec.DeepCopy()
		applied.SetConditions(configv1.ConfigReady(applied.GetGeneration(), ""))
		c := newFakeConfigClient(t, nil, target.DeepCopy(), applied)
		ds := &fakeDataServer{}
		dsctx := newTestDatastore(ds)
		dsctx.MarkRecovered = func(bool) {}
		return c, target, ds, newServiceTransactor(t, c, testKeyRing(t), ds), dsctx
	}
	check := func(t *testing.T, c client.Client, target *configv1.Target, ds *fakeDataServer, tr *Transactor, dsctx *DatastoreHandle) {
		require.Len(t, ds.reqs, 1)
		assert.Contains(t, getSnapshot(t, c).Spec.Configs, "applied")
		_, err := transact(t, tr, c, target, dsctx)
		require.NoError(t, err)
		assert.Len(t, ds.reqs, 1, "unchanged against the snapshot")
	}
	t.Run("recovery", func(t *testing.T) {
		c, target, ds, tr, dsctx := setup(t)
		_, err := tr.RecoverConfigs(context.Background(), target, dsctx)
		require.NoError(t, err)
		check(t, c, target, ds, tr, dsctx)
	})
	t.Run("transaction", func(t *testing.T) {
		c, target, ds, tr, dsctx := setup(t)
		_, err := transact(t, tr, c, target, dsctx)
		require.NoError(t, err)
		check(t, c, target, ds, tr, dsctx)
	})
}

// With the service, an entry that cannot be opened (a lost key, or no keyring
// mounted) blocks the target: nothing is sent, by a transaction or by recovery,
// the entry stays, and the Configs name it.
func TestService_UnreadableSnapshotBlocksTarget(t *testing.T) {
	for name, kr := range map[string]*keyring.KeyRing{"key lost": testKeyRingKeys(t, "k2", "k2"), "no keyring": nil} {
		t.Run(name, func(t *testing.T) {
			target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
			c := newFakeConfigClient(t, nil, target.DeepCopy(), newTargetConfig("a", 10), newTargetConfig("b", 20))
			ds := &fakeDataServer{}
			dsctx := newTestDatastore(ds)
			recovered := true
			dsctx.MarkRecovered = func(b bool) { recovered = b }
			_, err := transact(t, newServiceTransactor(t, c, testKeyRing(t), ds), c, target, dsctx)
			require.NoError(t, err)
			stored := getSnapshot(t, c)
			deleteConfig(t, c, "a")

			tr := newServiceTransactor(t, c, kr, ds)
			retry, err := transact(t, tr, c, target, dsctx)
			require.ErrorIs(t, err, configsnapshot.ErrUnreadable)
			assert.True(t, retry, "retried until the key is back")
			assert.Len(t, ds.reqs, 1, "nothing sent, not even the delete")
			assert.False(t, recovered, "the Target reports it through recovery")
			for _, name := range []string{"a", "b"} {
				cfg := getTargetConfig(t, c, name)
				ready := cfg.GetCondition(condv1.ConditionTypeReady)
				assert.Equal(t, string(configv1.ConfigReasonSnapshotUnreadable), ready.Reason)
				assert.Contains(t, ready.Message, `b (key "k1"`)
				assert.True(t, cfg.GetCondition(configv1.ConditionTypeConfigReady).IsTrue(), "the last outcome is kept")
			}

			_, err = tr.RecoverConfigs(context.Background(), target, dsctx)
			require.ErrorIs(t, err, configsnapshot.ErrUnreadable)
			assert.Len(t, ds.reqs, 1)
			assert.Equal(t, stored, getSnapshot(t, c), "the snapshot is kept")
		})
	}
}
