// Copyright 2026 Nokia
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package configset

import (
	"testing"

	condv1alpha1 "github.com/sdcio/config-server/apis/condition/v1alpha1"
	configv1alpha1 "github.com/sdcio/config-server/apis/config/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestReadyOf(t *testing.T) {
	cases := map[string]struct {
		generation int64
		ready      *condv1alpha1.Condition
		wantStatus metav1.ConditionStatus
		wantReason condv1alpha1.ConditionReason
		wantGen    int64
	}{
		"no condition yet -> pending": {
			generation: 1,
			wantStatus: metav1.ConditionFalse,
			wantReason: configv1alpha1.ConfigReasonPending,
			wantGen:    1,
		},
		"ready for current generation -> ready": {
			generation: 5,
			ready:      ptr.To(configv1alpha1.ReadyFromConfigReady(configv1alpha1.ConfigReady(5, ""))),
			wantStatus: metav1.ConditionTrue,
			wantReason: condv1alpha1.ConditionReasonReady,
			wantGen:    5,
		},
		"ready for previous generation -> pending": {
			generation: 5,
			ready:      ptr.To(configv1alpha1.ReadyFromConfigReady(configv1alpha1.ConfigReady(4, ""))),
			wantStatus: metav1.ConditionFalse,
			wantReason: configv1alpha1.ConfigReasonPending,
			wantGen:    5,
		},
		"ready without observedGeneration (legacy object) -> pending": {
			generation: 5,
			ready:      ptr.To(configv1alpha1.ReadyFromConfigReady(configv1alpha1.ConfigReady(0, ""))),
			wantStatus: metav1.ConditionFalse,
			wantReason: configv1alpha1.ConfigReasonPending,
			wantGen:    5,
		},
		"ready for newer generation than the config -> ready": {
			generation: 5,
			ready:      ptr.To(configv1alpha1.ReadyFromConfigReady(configv1alpha1.ConfigReady(6, ""))),
			wantStatus: metav1.ConditionTrue,
			wantReason: condv1alpha1.ConditionReasonReady,
			wantGen:    6,
		},
		"failed for previous generation -> pending": {
			generation: 5,
			ready:      ptr.To(configv1alpha1.ReadyFromConfigReady(configv1alpha1.ConfigFailed(4, "boom"))),
			wantStatus: metav1.ConditionFalse,
			wantReason: configv1alpha1.ConfigReasonPending,
			wantGen:    5,
		},
		"failed for current generation -> failed": {
			generation: 5,
			ready:      ptr.To(configv1alpha1.ReadyFromConfigReady(configv1alpha1.ConfigFailed(5, "boom"))),
			wantStatus: metav1.ConditionFalse,
			wantReason: condv1alpha1.ConditionReasonFailed,
			wantGen:    5,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := &configv1alpha1.Config{}
			cfg.SetGeneration(tc.generation)
			if tc.ready != nil {
				cfg.SetConditions(*tc.ready)
			}

			got := readyOf(cfg)
			if got.Status != tc.wantStatus {
				t.Errorf("status = %s, want %s", got.Status, tc.wantStatus)
			}
			if condv1alpha1.ConditionReason(got.Reason) != tc.wantReason {
				t.Errorf("reason = %s, want %s", got.Reason, tc.wantReason)
			}
			if got.ObservedGeneration != tc.wantGen {
				t.Errorf("observedGeneration = %d, want %d", got.ObservedGeneration, tc.wantGen)
			}
		})
	}
}
