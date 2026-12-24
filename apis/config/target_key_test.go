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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidateNamedAfterTarget(t *testing.T) {
	cases := map[string]struct {
		name, namespace, target string
		wantErr                 string
	}{
		"named after its target": {name: "dev1", namespace: "default", target: "dev1"},
		"other name":             {name: "dev1", namespace: "default", target: "dev2", wantErr: `must be named after its target "dev2"`},
		"no target label":        {name: "dev1", namespace: "default", wantErr: TargetNameKey},
		"no namespace":           {name: "dev1", target: "dev1", wantErr: TargetNameKey},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			obj := &metav1.ObjectMeta{Name: tc.name, Namespace: tc.namespace}
			if tc.target != "" {
				obj.Labels = map[string]string{TargetNameKey: tc.target}
			}
			err := ValidateNamedAfterTarget(obj)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}
