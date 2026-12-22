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
	"encoding/base64"
	"encoding/json"
	"testing"

	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	internalconfig "github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
	assert.Equal(t, sc.Spec, snap.Spec.Configs["secure"], "the SensitiveConfig spec is recorded as is")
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
		pending(t, c, "waiting for the resolver")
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
		pending(t, c, "waiting for the resolver")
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
// Config with vars. A Config without vars that has no entry (applied before
// the snapshot existed) falls back on its appliedConfig.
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

	fallback := lastIntent(t, ds, "legacy")
	assert.True(t, fallback.GetPreviouslyApplied())
	assert.JSONEq(t, `{"admin-state":"enable"}`, string(fallback.GetUpdate()[0].GetValue().GetJsonVal()), "replayed from appliedConfig")

	for _, name := range []string{"secure", "legacy"} {
		assert.True(t, getTargetConfig(t, c, name).GetCondition(configv1.ConditionTypeConfigReady).IsTrue(), "%s: recovered", name)
	}
}

// A Config with vars and no snapshot entry has nothing to replay: its
// appliedConfig has the references, not the values.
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