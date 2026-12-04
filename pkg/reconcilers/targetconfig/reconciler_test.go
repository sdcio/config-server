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
)

func TestRuntimeNotReadyMsg(t *testing.T) {
	running := targetmanager.RuntimeStatus{
		Phase: targetmanager.PhaseRunning, DSReady: true, DSStoreReady: true, Recovered: true,
	}
	disconnected := running
	disconnected.TargetDisconnected = true
	disconnected.TargetStatusDetails = "connection not initialized"

	cases := map[string]struct {
		handle *targetmanager.DatastoreHandle
		want   string
	}{
		"no runtime": {
			handle: nil,
			want:   "target runtime not ready",
		},
		"device not connected": {
			handle: &targetmanager.DatastoreHandle{Status: disconnected},
			want:   "target not connected: connection not initialized",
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
