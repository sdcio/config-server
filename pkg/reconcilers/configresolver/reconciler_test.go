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

package configresolver

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"

	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// withMeta sets the fields the reconciler relies on beyond mkConfig.
func withMeta(cfg *configv1.Config, name string) *configv1.Config {
	cfg.Name = name
	cfg.UID = types.UID("uid-" + name)
	cfg.Generation = 3
	cfg.Labels = map[string]string{config.TargetNameKey: "dev1"}
	cfg.Spec.Priority = 10
	return cfg
}

func Test_referencedSecretNames(t *testing.T) {
	cfg := mkConfig([]configv1.ConfigVar{
		mkVar("a", "s1", "k1"),
		mkVar("b", "s2", "k1"),
		mkVar("c", "s1", "k2"), // same secret again
		{Name: "d"},            // no secretRef
	})
	got := referencedSecretNames(cfg)
	sort.Strings(got)
	if want := []string{"s1", "s2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("referencedSecretNames = %v, want %v", got, want)
	}
	if got := referencedSecretNames(mkConfig(nil)); len(got) != 0 {
		t.Fatalf("no vars: got %v, want none", got)
	}
}

func Test_mapSecretToConfigs(t *testing.T) {
	uses := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")}), "uses")
	other := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "unrelated", "password")}), "other")
	plain := withMeta(mkConfig(nil), "plain")
	otherNS := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")}), "elsewhere")
	otherNS.Namespace = "other-ns"

	r := newTestReconciler(t, nil, uses, other, plain, otherNS)
	secret := mkSecret("creds", nil)

	got := r.mapSecretToConfigs(context.Background(), secret)
	if len(got) != 1 || got[0].NamespacedName != client.ObjectKeyFromObject(uses) {
		t.Fatalf("mapSecretToConfigs = %v, want only %s", got, client.ObjectKeyFromObject(uses))
	}
}

func Test_conditionUnchanged(t *testing.T) {
	ready := configv1.ConfigResolverReady(3)
	again := configv1.ConfigResolverReady(3)
	again.LastTransitionTime = metav1.NewTime(ready.LastTransitionTime.Add(1e9))

	cases := map[string]struct {
		current condv1.Condition
		want    bool
	}{
		"same apart from time": {current: again, want: true},
		"absent":               {current: condv1.Condition{}, want: false},
		"older generation":     {current: configv1.ConfigResolverReady(2), want: false},
		"was failed":           {current: configv1.ConfigResolverFailed(3, "boom"), want: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := conditionUnchanged(tc.current, ready); got != tc.want {
				t.Fatalf("conditionUnchanged = %v, want %v", got, tc.want)
			}
		})
	}

	// A failure with a different message is a change.
	if conditionUnchanged(configv1.ConfigResolverFailed(3, "a"), configv1.ConfigResolverFailed(3, "b")) {
		t.Fatal("different failure messages reported as unchanged")
	}
}

func ownedSC(cfg *configv1.Config, spec configv1.SensitiveConfigSpec) *configv1.SensitiveConfig {
	return &configv1.SensitiveConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: cfg.Name, Namespace: cfg.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(cfg, configv1.SchemeGroupVersion.WithKind(configv1.ConfigKind)),
			},
		},
		Spec: spec,
	}
}

func getSC(t *testing.T, r *reconciler, key client.ObjectKey) *configv1.SensitiveConfig {
	t.Helper()
	sc := &configv1.SensitiveConfig{}
	if err := r.client.Get(context.Background(), key, sc); err != nil {
		t.Fatalf("get SensitiveConfig: %v", err)
	}
	return sc
}

// resolverCondition returns the Config's ConfigResolverReady condition and
// whether it is set. GetCondition alone cannot tell: for a missing type it
// returns a placeholder with Status False.
func resolverCondition(t *testing.T, r *reconciler, key client.ObjectKey) (condv1.Condition, bool) {
	t.Helper()
	cfg := &configv1.Config{}
	if err := r.client.Get(context.Background(), key, cfg); err != nil {
		t.Fatalf("get Config: %v", err)
	}
	return cfg.GetCondition(configv1.ConditionTypeConfigResolverReady),
		cfg.Status.HasCondition(configv1.ConditionTypeConfigResolverReady)
}

func Test_persist(t *testing.T) {
	ctx := context.Background()
	kr := newTestKeyRing(t, "v1", "v1")
	cfg := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")},
		blob("/system", `{"password":"${vars.pw}"}`)), "cfg1")
	spec := configv1.SensitiveConfigSpec{
		Priority:        10,
		Generation:      3,
		ConfigHash:      "cfghash",
		SecretKeyHashes: map[string]string{"creds/password": "h"},
		Payload:         configv1.EncryptedPayload{KeyID: "v1", PlainHash: "ph", Data: []byte("x")},
		SensitivePaths:  []string{"/system/password"},
	}

	t.Run("create sets owner, labels, annotations and spec", func(t *testing.T) {
		r := newTestReconciler(t, kr, cfg)
		if err := r.persist(ctx, cfg, nil, spec, reasons{config: true}); err != nil {
			t.Fatalf("persist: %v", err)
		}
		sc := getSC(t, r, client.ObjectKeyFromObject(cfg))
		if !metav1.IsControlledBy(sc, cfg) {
			t.Error("SensitiveConfig is not controlled by the Config")
		}
		if sc.Labels[config.TargetNameKey] != "dev1" || sc.Labels[config.EncryptionKeyIDKey] != "v1" {
			t.Errorf("labels = %v", sc.Labels)
		}
		if sc.Annotations[config.AnnotationConfigChanged] != "true" || sc.Annotations[config.AnnotationSecretChanged] != "false" {
			t.Errorf("annotations = %v", sc.Annotations)
		}
		if !reflect.DeepEqual(sc.Spec, spec) {
			t.Errorf("spec = %+v\nwant %+v", sc.Spec, spec)
		}
	})

	t.Run("update keeps finalizers and foreign labels", func(t *testing.T) {
		existing := ownedSC(cfg, configv1.SensitiveConfigSpec{ConfigHash: "old"})
		existing.Labels = map[string]string{"keep": "me", config.EncryptionKeyIDKey: "v0"}
		existing.Finalizers = []string{"targetconfig.config.sdcio.dev/finalizer"}
		r := newTestReconciler(t, kr, cfg, existing)

		cur := getSC(t, r, client.ObjectKeyFromObject(existing))
		if err := r.persist(ctx, cfg, cur, spec, reasons{secret: true}); err != nil {
			t.Fatalf("persist: %v", err)
		}
		got := getSC(t, r, client.ObjectKeyFromObject(existing))
		if got.Spec.ConfigHash != "cfghash" || got.Labels[config.EncryptionKeyIDKey] != "v1" {
			t.Errorf("not updated: hash=%q keyid=%q", got.Spec.ConfigHash, got.Labels[config.EncryptionKeyIDKey])
		}
		if got.Labels["keep"] != "me" || len(got.Finalizers) != 1 {
			t.Errorf("labels = %v, finalizers = %v", got.Labels, got.Finalizers)
		}
	})

	// Review #583 item 5: save used to overwrite a SensitiveConfig it did not own.
	t.Run("refuses to update a SensitiveConfig it does not control", func(t *testing.T) {
		foreign := &configv1.SensitiveConfig{
			ObjectMeta: metav1.ObjectMeta{Name: cfg.Name, Namespace: cfg.Namespace},
			Spec:       configv1.SensitiveConfigSpec{ConfigHash: "foreign"},
		}
		r := newTestReconciler(t, kr, cfg, foreign)
		cur := getSC(t, r, client.ObjectKeyFromObject(foreign))

		err := r.persist(ctx, cfg, cur, spec, reasons{config: true})
		if !errors.Is(err, errNotOwned) {
			t.Fatalf("err = %v, want errNotOwned", err)
		}
		if got := getSC(t, r, client.ObjectKeyFromObject(foreign)); got.Spec.ConfigHash != "foreign" {
			t.Fatal("unowned SensitiveConfig was overwritten")
		}
	})
}

func Test_cleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes the SensitiveConfig it controls", func(t *testing.T) {
		cfg := withMeta(mkConfig(nil), "cfg1")
		sc := ownedSC(cfg, configv1.SensitiveConfigSpec{})
		r := newTestReconciler(t, nil, cfg, sc)
		if err := r.cleanup(ctx, cfg, sc); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		err := r.client.Get(ctx, client.ObjectKeyFromObject(sc), &configv1.SensitiveConfig{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("SensitiveConfig still present (err=%v)", err)
		}
	})

	t.Run("leaves a SensitiveConfig it does not control", func(t *testing.T) {
		cfg := withMeta(mkConfig(nil), "cfg1")
		sc := &configv1.SensitiveConfig{ObjectMeta: metav1.ObjectMeta{Name: cfg.Name, Namespace: cfg.Namespace}}
		r := newTestReconciler(t, nil, cfg, sc)
		if err := r.cleanup(ctx, cfg, sc); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		getSC(t, r, client.ObjectKeyFromObject(sc))
	})

	t.Run("no SensitiveConfig, no condition: nothing to do", func(t *testing.T) {
		cfg := withMeta(mkConfig(nil), "cfg1")
		r := newTestReconciler(t, nil, cfg)
		if err := r.cleanup(ctx, cfg, nil); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
	})
}

// ── Reconcile ─────────────────────────────────────────────────────────────────

// A Config without vars, never resolved: Reconcile writes nothing at all. This
// is the path every existing Config takes if the resolver is enabled.
func Test_Reconcile_configWithoutVarsIsNoop(t *testing.T) {
	ctx := context.Background()
	cfg := withMeta(mkConfig(nil, blob("/system", `{"hostname":"r1"}`)), "plain")
	r := newTestReconciler(t, newTestKeyRing(t, "v1", "v1"), cfg)

	before := &configv1.Config{}
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(cfg), before); err != nil {
		t.Fatal(err)
	}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cfg)})
	if err != nil || res != (ctrl.Result{}) {
		t.Fatalf("Reconcile = %+v, %v; want empty result, nil", res, err)
	}
	after := &configv1.Config{}
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(cfg), after); err != nil {
		t.Fatal(err)
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Error("Config was written for a Config without vars")
	}
	scs := &configv1.SensitiveConfigList{}
	if err := r.client.List(ctx, scs); err != nil {
		t.Fatal(err)
	}
	if len(scs.Items) != 0 {
		t.Errorf("SensitiveConfigs created: %d", len(scs.Items))
	}
}

func Test_Reconcile_firstResolution(t *testing.T) {
	ctx := context.Background()
	kr := newTestKeyRing(t, "v1", "v1")
	cfg := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")},
		blob("/system", `{"password":"${vars.pw}"}`)), "cfg1")
	r := newTestReconciler(t, kr, cfg, mkSecret("creds", map[string]string{"password": "s3cret"}))
	key := client.ObjectKeyFromObject(cfg)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	sc := getSC(t, r, key)
	mustJSONEqual(t, decryptBlobs(t, kr, sc.Spec.Payload)[0].Value.Raw, `{"password":"s3cret"}`)
	if cond, ok := resolverCondition(t, r, key); !ok || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != cfg.Generation {
		t.Fatalf("condition = %+v, want True for generation %d", cond, cfg.Generation)
	}
}

// #589 review: generation 3 resolves, 4 fails, 5 reverts to 3. The content
// is unchanged, so nothing is resolved, but the SensitiveConfig must record
// generation 5: the transactor only uses one resolved for the current
// generation.
func Test_Reconcile_revertedSpecRecordsGeneration(t *testing.T) {
	ctx := context.Background()
	kr := newTestKeyRing(t, "v1", "v1")
	cfg := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")},
		blob("/system", `{"password":"${vars.pw}"}`)), "cfg1")
	r := newTestReconciler(t, kr, cfg, mkSecret("creds", map[string]string{"password": "s3cret"}))
	key := client.ObjectKeyFromObject(cfg)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	resolved := getSC(t, r, key)
	if resolved.Spec.Generation != 3 {
		t.Fatalf("generation = %d, want 3", resolved.Spec.Generation)
	}

	current := &configv1.Config{}
	if err := r.client.Get(ctx, key, current); err != nil {
		t.Fatal(err)
	}
	current.Generation = 5 // same spec as generation 3
	if err := r.client.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	sc := getSC(t, r, key)
	if sc.Spec.Generation != 5 {
		t.Fatalf("generation = %d, want 5", sc.Spec.Generation)
	}
	if !reflect.DeepEqual(sc.Spec.Payload, resolved.Spec.Payload) {
		t.Error("the payload was rewritten, want it kept")
	}
	if cond, ok := resolverCondition(t, r, key); !ok || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != 5 {
		t.Fatalf("condition = %+v, want True for generation 5", cond)
	}
}

// Review #583 test request: a payload on a retired key goes through Reconcile
// to full resolution under the current primary.
func Test_Reconcile_retiredKeyFallsBackToResolution(t *testing.T) {
	ctx := context.Background()
	kr := newTestKeyRing(t, "v2", "v2") // v1 is retired
	cfg := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")},
		blob("/system", `{"password":"${vars.pw}"}`)), "cfg1")
	configHash, err := cfg.Spec.GetHash()
	if err != nil {
		t.Fatal(err)
	}
	// Up to date in every way except the key: decide picks re-encryption.
	existing := ownedSC(cfg, configv1.SensitiveConfigSpec{
		Generation:      cfg.Generation,
		ConfigHash:      configHash,
		SecretKeyHashes: map[string]string{"creds/password": kr.Fingerprint([]byte("s3cret"))},
		Payload:         configv1.EncryptedPayload{KeyID: "v1", PlainHash: "ph", Data: []byte("undecryptable")},
	})
	r := newTestReconciler(t, kr, cfg, existing, mkSecret("creds", map[string]string{"password": "s3cret"}))
	key := client.ObjectKeyFromObject(cfg)

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil || res != (ctrl.Result{}) {
		t.Fatalf("Reconcile = %+v, %v", res, err)
	}
	sc := getSC(t, r, key)
	if sc.Spec.Payload.KeyID != "v2" || sc.Labels[config.EncryptionKeyIDKey] != "v2" {
		t.Fatalf("payload key = %q, label = %q; want v2", sc.Spec.Payload.KeyID, sc.Labels[config.EncryptionKeyIDKey])
	}
	mustJSONEqual(t, decryptBlobs(t, kr, sc.Spec.Payload)[0].Value.Raw, `{"password":"s3cret"}`)
	if cond, ok := resolverCondition(t, r, key); !ok || cond.Status != metav1.ConditionTrue {
		t.Fatalf("condition = %+v, want True", cond)
	}
}

// #579 follow-up: a payload written with key material that has since been
// replaced under the same key ID cannot be re-encrypted, so Reconcile resolves
// it again under the current key.
func Test_Reconcile_replacedKeyFallsBackToResolution(t *testing.T) {
	ctx := context.Background()
	kr := newTestKeyRing(t, "v1", "v1")
	cfg := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")},
		blob("/system", `{"password":"${vars.pw}"}`)), "cfg1")
	configHash, err := cfg.Spec.GetHash()
	if err != nil {
		t.Fatal(err)
	}
	stale := currentPayload(t, newTestKeyRingWithKeyByte(t, "v1", 0x7f))
	existing := ownedSC(cfg, configv1.SensitiveConfigSpec{
		Generation:      cfg.Generation,
		ConfigHash:      configHash,
		SecretKeyHashes: map[string]string{"creds/password": kr.Fingerprint([]byte("s3cret"))},
		Payload:         stale,
	})
	r := newTestReconciler(t, kr, cfg, existing, mkSecret("creds", map[string]string{"password": "s3cret"}))
	key := client.ObjectKeyFromObject(cfg)

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil || res != (ctrl.Result{}) {
		t.Fatalf("Reconcile = %+v, %v", res, err)
	}
	sc := getSC(t, r, key)
	if kr.NeedsReencryption(sc.Spec.Payload) {
		t.Fatal("payload still needs re-encryption after Reconcile")
	}
	mustJSONEqual(t, decryptBlobs(t, kr, sc.Spec.Payload)[0].Value.Raw, `{"password":"s3cret"}`)
	if cond, ok := resolverCondition(t, r, key); !ok || cond.Status != metav1.ConditionTrue {
		t.Fatalf("condition = %+v, want True", cond)
	}
}

// Review #583 items 3 and 4: a SensitiveConfig read error is retried, and only
// Configs with vars get a resolver condition.
func Test_Reconcile_sensitiveConfigReadError(t *testing.T) {
	ctx := context.Background()
	failSCGet := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*configv1.SensitiveConfig); ok {
				return errors.New("apiserver unavailable")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}

	t.Run("config with vars: error returned and condition False", func(t *testing.T) {
		cfg := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")},
			blob("/system", `{"password":"${vars.pw}"}`)), "cfg1")
		r := newTestReconcilerWithFuncs(t, newTestKeyRing(t, "v1", "v1"), failSCGet, cfg)
		key := client.ObjectKeyFromObject(cfg)

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil {
			t.Fatal("Reconcile swallowed a transient error; the request would not be retried")
		}
		if cond, ok := resolverCondition(t, r, key); !ok || cond.Status != metav1.ConditionFalse {
			t.Fatalf("condition = %+v, want False", cond)
		}
	})

	t.Run("config without vars: error returned, no condition", func(t *testing.T) {
		cfg := withMeta(mkConfig(nil, blob("/system", `{"hostname":"r1"}`)), "plain")
		r := newTestReconcilerWithFuncs(t, newTestKeyRing(t, "v1", "v1"), failSCGet, cfg)
		key := client.ObjectKeyFromObject(cfg)

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil {
			t.Fatal("Reconcile swallowed a transient error")
		}
		if cond, ok := resolverCondition(t, r, key); ok {
			t.Fatalf("Config without vars got a resolver condition: %+v", cond)
		}
	})
}

func Test_Reconcile_unownedSensitiveConfigIsReported(t *testing.T) {
	ctx := context.Background()
	cfg := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")},
		blob("/system", `{"password":"${vars.pw}"}`)), "cfg1")
	foreign := &configv1.SensitiveConfig{
		ObjectMeta: metav1.ObjectMeta{Name: cfg.Name, Namespace: cfg.Namespace},
		Spec:       configv1.SensitiveConfigSpec{ConfigHash: "foreign"},
	}
	r := newTestReconciler(t, newTestKeyRing(t, "v1", "v1"), cfg, foreign,
		mkSecret("creds", map[string]string{"password": "s3cret"}))
	key := client.ObjectKeyFromObject(cfg)

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil || res.RequeueAfter != requeueOnResolutionFailure {
		t.Fatalf("Reconcile = %+v, %v; want RequeueAfter %s", res, err, requeueOnResolutionFailure)
	}
	if got := getSC(t, r, key); got.Spec.ConfigHash != "foreign" {
		t.Fatal("unowned SensitiveConfig was overwritten")
	}
	if cond, ok := resolverCondition(t, r, key); !ok || cond.Status != metav1.ConditionFalse {
		t.Fatalf("condition = %+v, want False", cond)
	}
}

func Test_allNeedingReencryption(t *testing.T) {
	kr := newTestKeyRing(t, "v2", "v1", "v2")
	mk := func(name string, p configv1.EncryptedPayload) *configv1.SensitiveConfig {
		return &configv1.SensitiveConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS},
			Spec:       configv1.SensitiveConfigSpec{Payload: p},
		}
	}
	r := newTestReconciler(t, kr,
		mk("old", configv1.EncryptedPayload{KeyID: "v1", Data: []byte("x")}),
		mk("current", currentPayload(t, kr)),
		mk("unlabelled", configv1.EncryptedPayload{Data: []byte("x")}),
		mk("replaced", currentPayload(t, newTestKeyRingWithKeyByte(t, "v2", 0x7f))),
	)

	got := r.allNeedingReencryption(context.Background(), nil)
	var names []string
	for _, req := range got {
		names = append(names, req.Name)
	}
	sort.Strings(names)
	if want := []string{"old", "replaced", "unlabelled"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("enqueued %v, want %v", names, want)
	}
}
