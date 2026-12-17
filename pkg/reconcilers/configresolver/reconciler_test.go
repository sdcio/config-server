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
	"reflect"
	"sort"
	"testing"

	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	"github.com/sdcio/config-server/pkg/reconcilers/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

func Test_save(t *testing.T) {
	ctx := context.Background()
	kr := newTestKeyRing(t, "v1", "v1")
	cfg := withMeta(mkConfig([]configv1.ConfigVar{mkVar("pw", "creds", "password")},
		blob("/system", `{"password":"${vars.pw}"}`)), "cfg1")
	out := resolveOutput{
		payload:         configv1.EncryptedPayload{KeyID: "v1", PlainHash: "ph", Data: []byte("x")},
		secretKeyHashes: map[string]string{"creds/password": "h"},
		sensitivePaths:  []string{"/system/password"},
	}

	t.Run("create sets owner, labels, annotations and spec", func(t *testing.T) {
		r := newTestReconciler(t, kr, cfg)
		if err := r.save(ctx, cfg, out, "cfghash", changeResult{configChanged: true}, nil, false); err != nil {
			t.Fatalf("save: %v", err)
		}
		sc := &configv1.SensitiveConfig{}
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(cfg), sc); err != nil {
			t.Fatalf("get: %v", err)
		}
		if !metav1.IsControlledBy(sc, cfg) {
			t.Error("SensitiveConfig is not controlled by the Config")
		}
		if sc.Labels[config.TargetNameKey] != "dev1" || sc.Labels[keyring.LabelKeyID] != "v1" {
			t.Errorf("labels = %v", sc.Labels)
		}
		if sc.Annotations[config.AnnotationConfigChanged] != "true" || sc.Annotations[config.AnnotationSecretChanged] != "false" {
			t.Errorf("annotations = %v", sc.Annotations)
		}
		want := configv1.SensitiveConfigSpec{
			Priority:        10,
			Generation:      3,
			ConfigHash:      "cfghash",
			SecretKeyHashes: out.secretKeyHashes,
			Payload:         out.payload,
			SensitivePaths:  out.sensitivePaths,
		}
		if !reflect.DeepEqual(sc.Spec, want) {
			t.Errorf("spec = %+v\nwant %+v", sc.Spec, want)
		}
	})

	t.Run("update keeps finalizers and foreign labels", func(t *testing.T) {
		existing := &configv1.SensitiveConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name: cfg.Name, Namespace: cfg.Namespace,
				Labels:     map[string]string{"keep": "me", keyring.LabelKeyID: "v0"},
				Finalizers: []string{"targetconfig.config.sdcio.dev/finalizer"},
			},
			Spec: configv1.SensitiveConfigSpec{ConfigHash: "old"},
		}
		r := newTestReconciler(t, kr, cfg, existing)
		cur := &configv1.SensitiveConfig{}
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(existing), cur); err != nil {
			t.Fatal(err)
		}
		if err := r.save(ctx, cfg, out, "cfghash", changeResult{secretChanged: true}, cur, true); err != nil {
			t.Fatalf("save: %v", err)
		}
		got := &configv1.SensitiveConfig{}
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(existing), got); err != nil {
			t.Fatal(err)
		}
		if got.Spec.ConfigHash != "cfghash" || got.Labels[keyring.LabelKeyID] != "v1" {
			t.Errorf("not updated: hash=%q keyid=%q", got.Spec.ConfigHash, got.Labels[keyring.LabelKeyID])
		}
		if got.Labels["keep"] != "me" {
			t.Error("foreign label dropped")
		}
		if len(got.Finalizers) != 1 {
			t.Errorf("finalizers = %v, want the consumer's finalizer kept", got.Finalizers)
		}
	})
}

func Test_cleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes the SensitiveConfig it owns", func(t *testing.T) {
		cfg := withMeta(mkConfig(nil), "cfg1")
		sc := &configv1.SensitiveConfig{ObjectMeta: metav1.ObjectMeta{
			Name: cfg.Name, Namespace: cfg.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(cfg, configv1.SchemeGroupVersion.WithKind(configv1.ConfigKind)),
			},
		}}
		r := newTestReconciler(t, nil, cfg, sc)
		if err := r.cleanup(ctx, cfg, sc, true); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		err := r.client.Get(ctx, client.ObjectKeyFromObject(sc), &configv1.SensitiveConfig{})
		if resource.IgnoreNotFound(err) != nil || err == nil {
			t.Fatalf("SensitiveConfig still present (err=%v)", err)
		}
	})

	t.Run("leaves a SensitiveConfig it does not own", func(t *testing.T) {
		cfg := withMeta(mkConfig(nil), "cfg1")
		sc := &configv1.SensitiveConfig{ObjectMeta: metav1.ObjectMeta{Name: cfg.Name, Namespace: cfg.Namespace}}
		r := newTestReconciler(t, nil, cfg, sc)
		if err := r.cleanup(ctx, cfg, sc, true); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(sc), &configv1.SensitiveConfig{}); err != nil {
			t.Fatalf("unowned SensitiveConfig was deleted: %v", err)
		}
	})
}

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

func Test_allNeedingReencryption(t *testing.T) {
	kr := newTestKeyRing(t, "v2", "v1", "v2")
	mk := func(name, keyID string) *configv1.SensitiveConfig {
		return &configv1.SensitiveConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS},
			Spec:       configv1.SensitiveConfigSpec{Payload: configv1.EncryptedPayload{KeyID: keyID, Data: []byte("x")}},
		}
	}
	r := newTestReconciler(t, kr, mk("old", "v1"), mk("current", "v2"), mk("unlabelled", ""))

	got := r.allNeedingReencryption(context.Background(), nil)
	var names []string
	for _, req := range got {
		names = append(names, req.Name)
	}
	sort.Strings(names)
	if want := []string{"old", "unlabelled"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("enqueued %v, want %v", names, want)
	}
}
