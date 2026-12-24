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
	"github.com/henderiw/apiserver-store/pkg/storebackend"
	"github.com/prometheus/client_golang/prometheus"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	// snapshotLocked is 1 while the TargetSnapshot of a target holds
	// encrypted entries and no keyring is mounted: the snapshot is not
	// written, Configs with vars are not applied, and recovery cannot replay
	// them. It means the config-keyring Secret is missing from this pod.
	//
	// Alert on: max(sdc_targetsnapshot_locked) > 0
	snapshotLocked = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "sdc_targetsnapshot_locked",
		Help: "1 while a TargetSnapshot holds encrypted entries and no keyring is mounted.",
	}, []string{"namespace", "target"})

	// snapshotUnopened is the number of entries of a TargetSnapshot that
	// cannot be opened: no keyring, or a key that is not held. They are kept
	// until their Config is applied again or released.
	snapshotUnopened = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "sdc_targetsnapshot_unopened_entries",
		Help: "Entries of a TargetSnapshot that cannot be opened.",
	}, []string{"namespace", "target"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(snapshotLocked, snapshotUnopened)
}

// recordSnapshotState publishes what loadApplied found for target.
func recordSnapshotState(target *configv1.Target, state *desiredState) {
	locked := 0.0
	if state.locked {
		locked = 1
	}
	snapshotLocked.WithLabelValues(target.GetNamespace(), target.GetName()).Set(locked)
	snapshotUnopened.WithLabelValues(target.GetNamespace(), target.GetName()).Set(float64(len(state.carried)))
}

// forgetSnapshotState removes the gauges of a target that is gone, so a
// target deleted while its snapshot was locked does not keep the alert firing.
func forgetSnapshotState(key storebackend.Key) {
	snapshotLocked.DeleteLabelValues(key.Namespace, key.Name)
	snapshotUnopened.DeleteLabelValues(key.Namespace, key.Name)
}
