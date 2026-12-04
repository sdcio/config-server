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

package targetdatastore

import (
	"testing"

	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	targetmanager "github.com/sdcio/config-server/pkg/sdc/target/manager"
	"github.com/stretchr/testify/assert"
)

func TestReadyFromRuntime(t *testing.T) {
	cases := map[string]struct {
		st          targetmanager.RuntimeStatus
		ready       bool
		reason      condv1.ConditionReason
		msgContains string
		requeue     bool
		datastoreUp bool
	}{
		"running": {
			st:    targetmanager.RuntimeStatus{Phase: targetmanager.PhaseRunning},
			ready: true, reason: condv1.ConditionReasonReady, datastoreUp: true,
		},
		"running with recovery warnings": {
			st:    targetmanager.RuntimeStatus{Phase: targetmanager.PhaseRunning, RecoveryMsg: "1 warning"},
			ready: true, reason: condv1.ConditionReasonReady, msgContains: "1 warning", datastoreUp: true,
		},
		"running, device not connected": {
			st: targetmanager.RuntimeStatus{Phase: targetmanager.PhaseRunning,
				TargetDisconnected: true, TargetStatusDetails: "connection not initialized"},
			reason: configv1.TargetReasonNotConnected, msgContains: "connection not initialized",
			requeue: true, datastoreUp: true,
		},
		"running, device not connected without details": {
			st:     targetmanager.RuntimeStatus{Phase: targetmanager.PhaseRunning, TargetDisconnected: true},
			reason: configv1.TargetReasonNotConnected, msgContains: "target not connected",
			requeue: true, datastoreUp: true,
		},
		"recovering": {
			st:     targetmanager.RuntimeStatus{Phase: targetmanager.PhaseRecovering, LastError: "not connected"},
			reason: configv1.TargetReasonRecovering, msgContains: "not connected", requeue: true, datastoreUp: true,
		},
		"recovery failed is terminal": {
			st:     targetmanager.RuntimeStatus{Phase: targetmanager.PhaseRecoveryFailed, LastError: "invalid value"},
			reason: configv1.TargetReasonRecoveryFailed, msgContains: configv1.AnnotationRecoveryRetry,
			requeue: false, datastoreUp: true,
		},
		"degraded": {
			st:     targetmanager.RuntimeStatus{Phase: targetmanager.PhaseDegraded, LastError: "create datastore"},
			reason: configv1.TargetReasonDatastoreFailed, msgContains: "create datastore", requeue: true,
		},
		"ensuring datastore": {
			st:     targetmanager.RuntimeStatus{Phase: targetmanager.PhaseEnsuringDatastore},
			reason: configv1.TargetReasonDatastoreNotReady, requeue: true,
		},
		"waiting for dataserver": {
			st:     targetmanager.RuntimeStatus{Phase: targetmanager.PhaseWaitingForDS},
			reason: configv1.TargetReasonDataServerNotReady, requeue: true,
		},
		"pending": {
			st:     targetmanager.RuntimeStatus{Phase: targetmanager.PhasePending},
			reason: configv1.TargetReasonInitializing, requeue: true,
		},
		"unknown phase": {
			st:     targetmanager.RuntimeStatus{Phase: "Bogus"},
			reason: condv1.ConditionReasonUnknown, msgContains: "Bogus", requeue: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cond, requeue, up := readyFromRuntime(tc.st)

			assert.Equal(t, string(condv1.ConditionTypeReady), cond.Type)
			assert.Equal(t, tc.ready, cond.IsTrue())
			assert.Equal(t, string(tc.reason), cond.Reason)
			if tc.msgContains != "" {
				assert.Contains(t, cond.Message, tc.msgContains)
			}
			assert.Equal(t, tc.requeue, requeue > 0)
			assert.Equal(t, tc.datastoreUp, up)
		})
	}
}
