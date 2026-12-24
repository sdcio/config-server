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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func secretVar(name, secret, key string) ConfigVar {
	return ConfigVar{Name: name, SecretRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: secret},
		Key:                  key,
	}}
}

func TestValidateConfigVars(t *testing.T) {
	path := field.NewPath("spec", "vars")

	cases := map[string]struct {
		vars    []ConfigVar
		errPath string // "" means valid
		errType field.ErrorType
	}{
		"none":             {},
		"valid":            {vars: []ConfigVar{secretVar("admin-password", "device-credentials", "password"), secretVar("snmp_v3.auth", "snmp", "auth.key")}},
		"empty name":       {vars: []ConfigVar{secretVar("", "s", "k")}, errPath: "spec.vars[0].name", errType: field.ErrorTypeRequired},
		"name with brace":  {vars: []ConfigVar{secretVar("a}b", "s", "k")}, errPath: "spec.vars[0].name", errType: field.ErrorTypeInvalid},
		"name with dollar": {vars: []ConfigVar{secretVar("a$b", "s", "k")}, errPath: "spec.vars[0].name", errType: field.ErrorTypeInvalid},
		"name too long":    {vars: []ConfigVar{secretVar(strings.Repeat("a", 254), "s", "k")}, errPath: "spec.vars[0].name", errType: field.ErrorTypeTooLong},
		"duplicate name":   {vars: []ConfigVar{secretVar("pw", "s", "k"), secretVar("pw", "s", "k2")}, errPath: "spec.vars[1].name", errType: field.ErrorTypeDuplicate},
		"no secretRef":     {vars: []ConfigVar{{Name: "pw"}}, errPath: "spec.vars[0].secretRef", errType: field.ErrorTypeRequired},
		"no secret name":   {vars: []ConfigVar{secretVar("pw", "", "k")}, errPath: "spec.vars[0].secretRef.name", errType: field.ErrorTypeRequired},
		"bad secret name":  {vars: []ConfigVar{secretVar("pw", "Bad_Name", "k")}, errPath: "spec.vars[0].secretRef.name", errType: field.ErrorTypeInvalid},
		"no secret key":    {vars: []ConfigVar{secretVar("pw", "s", "")}, errPath: "spec.vars[0].secretRef.key", errType: field.ErrorTypeRequired},
		"bad secret key":   {vars: []ConfigVar{secretVar("pw", "s", "a/b")}, errPath: "spec.vars[0].secretRef.key", errType: field.ErrorTypeInvalid},
		"optional":         {vars: []ConfigVar{optionalVar(true)}, errPath: "spec.vars[0].secretRef.optional", errType: field.ErrorTypeForbidden},
		"optional false":   {vars: []ConfigVar{optionalVar(false)}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			errs := ValidateConfigVars(tc.vars, path)
			if tc.errPath == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			for _, e := range errs {
				if e.Field == tc.errPath && e.Type == tc.errType {
					return
				}
			}
			t.Fatalf("errors = %v, want %s at %s", errs, tc.errType, tc.errPath)
		})
	}
}

func TestConfigAdmissionChecksVars(t *testing.T) {
	ctx := context.Background()
	cfg := func(vars ...ConfigVar) *Config {
		return &Config{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", Labels: map[string]string{TargetNameKey: "dev1"}},
			Spec:       ConfigSpec{Priority: 10, Vars: vars},
		}
	}
	bad := cfg(secretVar("pw", "s", "k"), secretVar("pw", "s", "k"))

	if errs := (&Config{}).ValidateCreate(ctx, cfg(secretVar("pw", "s", "k"))); len(errs) != 0 {
		t.Fatalf("valid Config rejected: %v", errs)
	}
	if errs := (&Config{}).ValidateCreate(ctx, bad); len(errs) == 0 {
		t.Fatal("create with duplicate vars accepted")
	}
	if errs := (&Config{}).ValidateUpdate(ctx, bad, cfg()); len(errs) == 0 {
		t.Fatal("update with duplicate vars accepted")
	}
}

// optionalVar is a valid variable with secretRef.optional set.
func optionalVar(optional bool) ConfigVar {
	v := secretVar("pw", "s", "k")
	v.SecretRef.Optional = &optional
	return v
}
