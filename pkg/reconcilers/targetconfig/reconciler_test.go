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

package targetconfigserver

import (
	"testing"

	targetmanager "github.com/sdcio/config-server/pkg/sdc/target/manager"
	"github.com/stretchr/testify/assert"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestRuntimeNotReadyMsg(t *testing.T) {
	running := targetmanager.RuntimeStatus{
		Phase: targetmanager.PhaseRunning, DSReady: true, DSStoreReady: true, Recovered: true,
	}
	cases := map[string]struct {
		handle *targetmanager.DatastoreHandle
		want   string
	}{
		"no runtime": {
			handle: nil,
			want:   "target runtime not ready",
		},
		// a disconnected device no longer gates GetDatastore: a Running
		// runtime is only refused without a dataserver client
		"no dataserver client": {
			handle: &targetmanager.DatastoreHandle{Status: running},
			want:   "target runtime not ready: dataserver client unavailable",
		},
		"runtime not running": {
			handle: &targetmanager.DatastoreHandle{Status: targetmanager.RuntimeStatus{
				Phase: targetmanager.PhaseRecovering, DSReady: true, DSStoreReady: true, LastError: "locked"}},
			want: "target runtime not ready: phase=Recovering dsReady=true dsStoreReady=true recovered=false: locked",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, runtimeNotReadyMsg(tc.handle))
		})
	}
}

// While the runtime reports the device disconnected, a reconcile that leaves
// Ready at TargetNotConnected requeues: a short disconnect may never show on
// the Target, so no Target event would follow the reconnect.
func TestDisconnectedRequeue(t *testing.T) {
	running := targetmanager.RuntimeStatus{
		Phase: targetmanager.PhaseRunning, DSReady: true, DSStoreReady: true,
	}
	disconnected := running
	disconnected.TargetDisconnected = true

	cases := map[string]struct {
		handle *targetmanager.DatastoreHandle
		want   ctrl.Result
	}{
		"connected":    {handle: &targetmanager.DatastoreHandle{Status: running}, want: ctrl.Result{}},
		"disconnected": {handle: &targetmanager.DatastoreHandle{Status: disconnected}, want: ctrl.Result{RequeueAfter: runtimeRequeue}},
		"no handle":    {handle: nil, want: ctrl.Result{}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, disconnectedRequeue(tc.handle))
		})
	}
}
