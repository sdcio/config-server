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
	"context"
	"slices"
	"testing"
	"time"

	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	internalconfig "github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	configv1apply "github.com/sdcio/config-server/pkg/generated/applyconfiguration/config/v1"
	dsclient "github.com/sdcio/config-server/pkg/sdc/dataserver/client"
	targetmanager "github.com/sdcio/config-server/pkg/sdc/target/manager"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestConfigChanged(t *testing.T) {
	old := &configv1.Config{ObjectMeta: metav1.ObjectMeta{
		Name: "c", Namespace: "default", Generation: 1, ResourceVersion: "1",
		Labels: map[string]string{internalconfig.TargetNameKey: "dev1"},
	}}
	now := metav1.Now()
	cases := map[string]struct {
		mutate func(c *configv1.Config)
		want   bool
	}{
		"status only": {
			mutate: func(c *configv1.Config) {
				c.ResourceVersion = "2"
				c.SetConditions(configv1.ConfigFailedUnrecoverable(1, "device says no"))
			},
			want: false,
		},
		"spec": {
			mutate: func(c *configv1.Config) { c.Generation = 2 },
			want:   true,
		},
		"target label": {
			mutate: func(c *configv1.Config) { c.Labels = map[string]string{internalconfig.TargetNameKey: "dev2"} },
			want:   true,
		},
		"deletion": {
			mutate: func(c *configv1.Config) { c.DeletionTimestamp = &now },
			want:   true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			updated := old.DeepCopy()
			tc.mutate(updated)
			assert.Equal(t, tc.want, configChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: updated}))
		})
	}
	assert.True(t, configChanged.Create(event.CreateEvent{Object: old}), "create")
	assert.True(t, configChanged.Delete(event.DeleteEvent{Object: old}), "delete")
}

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

// While the runtime reports the device as not connected, a reconcile that
// leaves Ready at TargetNotConnected requeues, with a per-target backoff: a
// short disconnect may never show on the Target, so no Target event would
// follow the reconnect. A connected device resets the backoff.
func TestNotConnectedRequeue(t *testing.T) {
	running := targetmanager.RuntimeStatus{
		Phase: targetmanager.PhaseRunning, DSReady: true, DSStoreReady: true,
	}
	disconnected := running
	disconnected.TargetDisconnected = true
	connectedH := &targetmanager.DatastoreHandle{Status: running}
	disconnectedH := &targetmanager.DatastoreHandle{Status: disconnected}

	dev1 := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	dev2 := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev2"}}
	after := func(d time.Duration) ctrl.Result { return ctrl.Result{RequeueAfter: d} }

	r := &reconciler{notConnectedBackoff: newNotConnectedBackoff()}

	// backs off per target, capped
	assert.Equal(t, after(5*time.Second), r.notConnectedRequeue(dev1, disconnectedH))
	assert.Equal(t, after(10*time.Second), r.notConnectedRequeue(dev1, disconnectedH))
	assert.Equal(t, after(20*time.Second), r.notConnectedRequeue(dev1, disconnectedH))
	assert.Equal(t, after(5*time.Second), r.notConnectedRequeue(dev2, disconnectedH), "dev2: own backoff")
	assert.Equal(t, after(40*time.Second), r.notConnectedRequeue(dev1, disconnectedH))
	assert.Equal(t, after(notConnectedRequeueMax), r.notConnectedRequeue(dev1, disconnectedH), "capped")
	assert.Equal(t, after(notConnectedRequeueMax), r.notConnectedRequeue(dev1, disconnectedH), "stays capped")

	// connected: no requeue, and the next disconnect starts over
	assert.Equal(t, ctrl.Result{}, r.notConnectedRequeue(dev1, connectedH))
	assert.Equal(t, after(notConnectedRequeueBase), r.notConnectedRequeue(dev1, disconnectedH), "reset")

	// no handle: nothing known about the connection, no requeue
	assert.Equal(t, ctrl.Result{}, r.notConnectedRequeue(dev1, nil))
}

// --- reconcileConfigs: a target whose device is not connected ---

const testConfigFinalizer = "config.config.sdcio.dev/finalizer"

// fakeDataServer answers TransactionSet with err when set, and commits
// otherwise. The dataserver decides per transaction: one rejection covers
// every intent of it.
type fakeDataServer struct {
	dsclient.Client
	err   error
	calls [][]string // intent names per TransactionSet
}

func (f *fakeDataServer) TransactionSet(_ context.Context, req *sdcpb.TransactionSetRequest, _ ...grpc.CallOption) (*sdcpb.TransactionSetResponse, error) {
	names := make([]string, 0, len(req.GetIntents()))
	for _, i := range req.GetIntents() {
		names = append(names, i.GetIntent())
	}
	slices.Sort(names)
	f.calls = append(f.calls, names)
	if f.err != nil {
		return nil, f.err
	}
	rsp := &sdcpb.TransactionSetResponse{
		Status:  sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS,
		Intents: make(map[string]*sdcpb.TransactionSetResponseIntent, len(names)),
	}
	for _, name := range names {
		rsp.Intents[name] = &sdcpb.TransactionSetResponseIntent{
			Status: sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_SUCCESS,
		}
	}
	return rsp, nil
}

func (f *fakeDataServer) TransactionConfirm(context.Context, *sdcpb.TransactionConfirmRequest, ...grpc.CallOption) (*sdcpb.TransactionConfirmResponse, error) {
	return &sdcpb.TransactionConfirmResponse{}, nil
}

// newFakeClient models what the transactor applies: the Config finalizer and
// the status conditions (merged by type; a resourceVersion makes the apply
// conditional, as for server-side apply). Other status fields are not
// modelled, the tests do not read them.
func newFakeClient(t *testing.T, objs ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.AddToScheme(scheme))
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&configv1.Config{}, &configv1.Target{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				ac, ok := obj.(*configv1apply.ConfigApplyConfiguration)
				if !ok || ac.Spec != nil || ac.Status != nil {
					return c.Apply(ctx, obj, opts...)
				}
				current := &configv1.Config{}
				if err := c.Get(ctx, types.NamespacedName{Namespace: *ac.Namespace, Name: *ac.Name}, current); err != nil {
					return err
				}
				if slices.Contains(ac.Finalizers, testConfigFinalizer) {
					controllerutil.AddFinalizer(current, testConfigFinalizer)
				} else {
					controllerutil.RemoveFinalizer(current, testConfigFinalizer)
				}
				return c.Update(ctx, current)
			},
			SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				ac, ok := obj.(*configv1apply.ConfigApplyConfiguration)
				if !ok || sub != "status" {
					return c.SubResource(sub).Apply(ctx, obj, opts...)
				}
				current := &configv1.Config{}
				if err := c.Get(ctx, types.NamespacedName{Namespace: *ac.Namespace, Name: *ac.Name}, current); err != nil {
					return err
				}
				if ac.ResourceVersion != nil && *ac.ResourceVersion != current.ResourceVersion {
					return apierrors.NewConflict(configv1.SchemeGroupVersion.WithResource("configs").GroupResource(),
						current.Name, nil)
				}
				if ac.Status != nil {
					current.SetConditions(ac.Status.Conditions...)
				}
				return c.Status().Update(ctx, current)
			},
		}).
		Build()
}

func newConfig(name string) *configv1.Config {
	return &configv1.Config{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  "default",
			Generation: 1,
			Labels:     map[string]string{internalconfig.TargetNameKey: "dev1"},
		},
		Spec: configv1.ConfigSpec{
			Priority: 10,
			Config: []configv1.ConfigBlob{{
				Path:  "/interface[name=ethernet-1/1]",
				Value: runtime.RawExtension{Raw: []byte(`{"admin-state":"enable"}`)},
			}},
		},
	}
}

// newAppliedConfig: applied and unchanged since.
func newAppliedConfig(name string) *configv1.Config {
	cfg := newConfig(name)
	cfg.Status.AppliedConfig = cfg.Spec.DeepCopy()
	cfg.SetConditions(configv1.ConfigReady(cfg.GetGeneration(), ""))
	return cfg
}

// newOrphanConfig: deleting (see deleteConfigs) with deletion policy Orphan.
func newOrphanConfig(name string) *configv1.Config {
	cfg := newConfig(name)
	cfg.Spec.Lifecycle = &configv1.Lifecycle{DeletionPolicy: configv1.DeletionOrphan}
	cfg.Finalizers = []string{testConfigFinalizer}
	return cfg
}

func newTargetWithReady(reason condv1.ConditionReason) *configv1.Target {
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	target.SetConditions(condv1.Condition{Condition: metav1.Condition{
		Type:    string(condv1.ConditionTypeReady),
		Status:  metav1.ConditionFalse,
		Reason:  string(reason),
		Message: "target not connected: connection refused",
	}})
	return target
}

// TestReconcileConfigs_TargetNotConnected: the target exists, its device is
// not connected (Target Ready NotConnected, runtime Running and
// disconnected). The transaction still goes to the dataserver; while the
// device is not connected Ready is TargetNotConnected whatever the outcome,
// and the reconcile requeues so a reconnect is noticed.
func TestReconcileConfigs_TargetNotConnected(t *testing.T) {
	errNotConnected := status.Error(codes.Unavailable, "default.dev1: not connected: connection refused")
	// first not connected requeue of the target: the backoff base
	requeue := ctrl.Result{RequeueAfter: notConnectedRequeueBase}

	type check func(t *testing.T, c client.Client)
	gone := func(name string) check {
		return func(t *testing.T, c client.Client) {
			err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &configv1.Config{})
			assert.True(t, apierrors.IsNotFound(err), "%s: released, got %v", name, err)
		}
	}
	ready := func(name string, reason condv1.ConditionReason) check {
		return func(t *testing.T, c client.Client) {
			cfg := &configv1.Config{}
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, cfg))
			cond := cfg.GetCondition(condv1.ConditionTypeReady)
			assert.False(t, cond.IsTrue(), "%s: Ready", name)
			assert.Equal(t, string(reason), cond.Reason, "%s: Ready reason", name)
			outcome := cfg.GetCondition(configv1.ConditionTypeConfigReady).Reason
			assert.NotEqual(t, string(condv1.ConditionReasonFailed), outcome, "%s: no failed outcome", name)
			assert.NotEqual(t, string(condv1.ConditionReasonUnrecoverable), outcome, "%s: no unrecoverable outcome", name)
		}
	}
	held := func(name string) check {
		return func(t *testing.T, c client.Client) {
			cfg := &configv1.Config{}
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, cfg))
			assert.Contains(t, cfg.Finalizers, testConfigFinalizer, "%s: held by its finalizer", name)
		}
	}

	cases := map[string]struct {
		targetReason condv1.ConditionReason
		cfgs         []*configv1.Config
		deleting     []string
		dsErr        error
		wantCalls    [][]string
		wantResult   ctrl.Result
		checks       []check
	}{
		"orphan delete alone is committed": {
			targetReason: configv1.TargetReasonNotConnected,
			cfgs:         []*configv1.Config{newOrphanConfig("orphan")},
			deleting:     []string{"orphan"},
			wantCalls:    [][]string{{"default.orphan"}},
			wantResult:   requeue,
			checks:       []check{gone("orphan")},
		},
		// per transaction, not per config: the update needs the device, so
		// the dataserver rejects the whole transaction, the orphan delete too
		"orphan delete with a changed config waits": {
			targetReason: configv1.TargetReasonNotConnected,
			cfgs:         []*configv1.Config{newOrphanConfig("orphan"), newConfig("changed")},
			deleting:     []string{"orphan"},
			dsErr:        errNotConnected,
			wantCalls:    [][]string{{"default.changed", "default.orphan"}},
			wantResult:   requeue,
			checks: []check{
				held("orphan"),
				ready("orphan", configv1.ConfigReasonTargetNotConnected),
				ready("changed", configv1.ConfigReasonTargetNotConnected),
			},
		},
		"nothing to transact": {
			targetReason: configv1.TargetReasonNotConnected,
			cfgs:         []*configv1.Config{newAppliedConfig("applied")},
			wantCalls:    nil,
			wantResult:   requeue,
			checks:       []check{ready("applied", configv1.ConfigReasonTargetNotConnected)},
		},
		// any other target stage still blocks before the transaction
		"other target stage blocks": {
			targetReason: configv1.TargetReasonDatastoreNotReady,
			cfgs:         []*configv1.Config{newConfig("changed")},
			wantCalls:    nil,
			wantResult:   ctrl.Result{},
			checks:       []check{ready("changed", configv1.ConfigReasonTargetNotReady)},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			objs := make([]client.Object, 0, len(tc.cfgs))
			for _, cfg := range tc.cfgs {
				objs = append(objs, cfg)
			}
			c := newFakeClient(t, objs...)
			for _, n := range tc.deleting {
				cfg := &configv1.Config{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: n}, cfg))
				require.NoError(t, c.Delete(ctx, cfg))
			}
			target := newTargetWithReady(tc.targetReason)
			cfgs, err := targetmanager.ListTargetConfigs(ctx, c, target)
			require.NoError(t, err)

			ds := &fakeDataServer{err: tc.dsErr}
			dsctx := &targetmanager.DatastoreHandle{
				DatastoreName: "default.dev1",
				Client:        ds,
				Schema:        &configv1.ConfigStatusLastKnownGoodSchema{},
				Status: targetmanager.RuntimeStatus{
					Phase: targetmanager.PhaseRunning, DSReady: true, DSStoreReady: true,
					TargetDisconnected: true, TargetStatusDetails: "connection refused",
				},
			}
			r := &reconciler{
				transactor:          targetmanager.NewTransactor(c),
				notConnectedBackoff: newNotConnectedBackoff(),
			}

			res, err := r.reconcileConfigs(ctx, target, cfgs, dsctx, true)
			require.NoError(t, err)
			assert.Equal(t, tc.wantResult, res)
			assert.Equal(t, tc.wantCalls, ds.calls)
			for _, chk := range tc.checks {
				chk(t, c)
			}
		})
	}
}
