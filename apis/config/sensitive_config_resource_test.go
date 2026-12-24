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

package config

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
)

// validSC is a SensitiveConfig as the resolver writes it.
func validSC() *SensitiveConfig {
	return &SensitiveConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels:    map[string]string{TargetNameKey: "dev1"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: GroupName + "/v1",
				Kind:       ConfigKind,
				Name:       "test",
				UID:        types.UID("uid"),
				Controller: ptr.To(true),
			}},
		},
		Spec: SensitiveConfigSpec{
			Priority:        10,
			ConfigHash:      "cfghash",
			SecretKeyHashes: map[string]string{"creds/password": "h"},
			Payload:         EncryptedPayload{KeyID: "key-1", PlainHash: "ph", Data: []byte("ct")},
			SensitivePaths:  []string{"/system/password"},
		},
	}
}

func hasErrorAt(errs field.ErrorList, path string) bool {
	for _, e := range errs {
		if strings.HasPrefix(e.Field, path) {
			return true
		}
	}
	return false
}

func TestSensitiveConfigValidateCreate(t *testing.T) {
	ctx := context.Background()
	if errs := (&SensitiveConfig{}).ValidateCreate(ctx, validSC()); len(errs) != 0 {
		t.Fatalf("valid SensitiveConfig rejected: %v", errs)
	}

	cases := map[string]struct {
		mutate  func(*SensitiveConfig)
		errPath string
	}{
		"no target label":      {func(sc *SensitiveConfig) { sc.Labels = nil }, "metadata.labels"},
		"no owner":             {func(sc *SensitiveConfig) { sc.OwnerReferences = nil }, "metadata.ownerReferences"},
		"owner not controller": {func(sc *SensitiveConfig) { sc.OwnerReferences[0].Controller = nil }, "metadata.ownerReferences"},
		"owner other name":     {func(sc *SensitiveConfig) { sc.OwnerReferences[0].Name = "other" }, "metadata.ownerReferences"},
		"owner other kind":     {func(sc *SensitiveConfig) { sc.OwnerReferences[0].Kind = "Target" }, "metadata.ownerReferences"},
		"owner other group":    {func(sc *SensitiveConfig) { sc.OwnerReferences[0].APIVersion = "inv.sdcio.dev/v1alpha1" }, "metadata.ownerReferences"},
		"no config hash":       {func(sc *SensitiveConfig) { sc.Spec.ConfigHash = "" }, "spec.configHash"},
		"no key ID":            {func(sc *SensitiveConfig) { sc.Spec.Payload.KeyID = "" }, "spec.payload.keyID"},
		"no plain hash":        {func(sc *SensitiveConfig) { sc.Spec.Payload.PlainHash = "" }, "spec.payload.plainHash"},
		"no data":              {func(sc *SensitiveConfig) { sc.Spec.Payload.Data = nil }, "spec.payload.data"},
		"bad secret ref":       {func(sc *SensitiveConfig) { sc.Spec.SecretKeyHashes = map[string]string{"nokey": "h"} }, "spec.secretKeyHashes"},
		"relative path":        {func(sc *SensitiveConfig) { sc.Spec.SensitivePaths = []string{"system/password"} }, "spec.sensitivePaths"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sc := validSC()
			tc.mutate(sc)
			errs := (&SensitiveConfig{}).ValidateCreate(ctx, sc)
			if !hasErrorAt(errs, tc.errPath) {
				t.Fatalf("errors = %v, want one at %s", errs, tc.errPath)
			}
		})
	}

	// The user-facing Config priority rule does not apply to SensitiveConfigs.
	sc := validSC()
	sc.Spec.Priority = 0
	if errs := (&SensitiveConfig{}).ValidateCreate(ctx, sc); len(errs) != 0 {
		t.Fatalf("priority rule applied to a SensitiveConfig: %v", errs)
	}
}

func TestSensitiveConfigValidateUpdate(t *testing.T) {
	ctx := context.Background()
	old := validSC()
	if errs := (&SensitiveConfig{}).ValidateUpdate(ctx, validSC(), old); len(errs) != 0 {
		t.Fatalf("valid update rejected: %v", errs)
	}
	noOwner := validSC()
	noOwner.OwnerReferences = nil
	if errs := (&SensitiveConfig{}).ValidateUpdate(ctx, noOwner, old); !hasErrorAt(errs, "metadata.ownerReferences") {
		t.Fatalf("update dropping the owner accepted: %v", errs)
	}
}
