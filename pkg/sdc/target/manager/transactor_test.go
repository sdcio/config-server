/*
Copyright 2024 Nokia.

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
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	internalconfig "github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	configv1apply "github.com/sdcio/config-server/pkg/generated/applyconfiguration/config/v1"
	"github.com/sdcio/config-server/pkg/sdc/configsnapshot"
	dsclient "github.com/sdcio/config-server/pkg/sdc/dataserver/client"
	"github.com/sdcio/sdc-protos/config_read"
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
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// These tests exercise the status a failed transaction builds
// (failedResult -> applyTo -> ReadyFromApplied) and the internal
// Config.IsRecoverable(ctx) the transaction classification relies on.
func newConfigWithPriorSuccess(name string) *configv1.Config {
	cfg := &configv1.Config{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  "default",
			Generation: 10,
		},
	}
	cfg.SetConditions(configv1.ConfigReady(10, ""))
	cfg.SetConditions(cfg.ReadyFromApplied())
	return cfg
}

func TestFailedResult_NonRecoverable(t *testing.T) {
	cfg := newConfigWithPriorSuccess("cfg-nonrecoverable")
	ctx := context.Background()

	failedResult(ctx, toInternalConfig(t, cfg), "apply failed: malformed intent", nil, false).applyTo(cfg)
	cfg.SetConditions(cfg.ReadyFromApplied())

	applied := cfg.GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, metav1.ConditionFalse, applied.Status)
	assert.Equal(t, string(condv1.ConditionReasonUnrecoverable), applied.Reason)
	assert.Equal(t, int64(10), applied.ObservedGeneration)
	assert.Equal(t, ptr.To[int64](0), cfg.Status.DeviationGeneration)

	ready := cfg.GetCondition(condv1.ConditionTypeReady)
	assert.Equal(t, metav1.ConditionFalse, ready.Status, "Ready must not stay True after the failure")
	assert.Equal(t, string(condv1.ConditionReasonUnrecoverable), ready.Reason)
	assert.Equal(t, "apply failed: malformed intent", ready.Message)

	internalCfg := toInternalConfig(t, cfg)
	assert.False(t, internalCfg.IsRecoverable(ctx), "same generation: not recoverable")

	// a spec edit bumps the generation: recoverable again
	internalCfg.Generation = 11
	assert.True(t, internalCfg.IsRecoverable(ctx), "new generation: recoverable")
}

func TestFailedResult_Recoverable(t *testing.T) {
	cfg := newConfigWithPriorSuccess("cfg-recoverable")
	ctx := context.Background()

	failedResult(ctx, toInternalConfig(t, cfg), "apply failed: transient EOF", nil, true).applyTo(cfg)
	cfg.SetConditions(cfg.ReadyFromApplied())

	ready := cfg.GetCondition(condv1.ConditionTypeReady)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, string(condv1.ConditionReasonFailed), ready.Reason)
	assert.Nil(t, cfg.Status.DeviationGeneration)

	internalCfg := toInternalConfig(t, cfg)
	assert.True(t, internalCfg.IsRecoverable(ctx))
	assert.False(t, internalCfg.IsConfigConditionReady(), "a failed config is retried")
}

// A target outage only changes Ready: the transaction state survives, so an
// unrecoverable config stays out of the next transaction.
func TestTargetNotReady_KeepsUnrecoverable(t *testing.T) {
	cfg := newConfigWithPriorSuccess("cfg-target-down")
	cfg.SetConditions(configv1.ConfigFailedUnrecoverable(cfg.GetGeneration(), "malformed intent"))
	cfg.SetConditions(configv1.ConfigNotReady(cfg.GetGeneration(), configv1.ConfigReasonTargetNotReady, "Recovering: recovering configs"))

	assert.Equal(t, string(configv1.ConfigReasonTargetNotReady),
		cfg.GetCondition(condv1.ConditionTypeReady).Reason)
	assert.False(t, toInternalConfig(t, cfg).IsRecoverable(context.Background()))
}

// toInternalConfig converts a versioned configv1.Config to the internal
// config.Config type, mirroring the conversion the apiserver performs before
// getConfigsToTransact operates on it, so tests exercise the exact
// Config.IsRecoverable(ctx) implementation the transactor relies on.
func toInternalConfig(t *testing.T, in *configv1.Config) *internalconfig.Config {
	t.Helper()
	out := &internalconfig.Config{}
	require.NoError(t, configv1.Convert_v1_Config_To_config_Config(in, out, nil))
	return out
}

// fakeDataServer models a target where secondary needs a leaf that base
// sets. It answers like the data-server: an outcome for every intent of the
// request and one for the transaction. An intent that fails makes the others
// ABORTED; a failure that is no intent's own (abort) makes every intent
// ABORTED. The first script set wins: err, rsp, abort, fail.
type fakeDataServer struct {
	dsclient.Client
	calls []sets.Set[string]
	reqs  []*sdcpb.TransactionSetRequest // every request, in order
	onSet func()
	fail  sets.Set[string] // intents that are FAILED with "rejected"
	abort string           // every intent is ABORTED with this reason
	err   error            // request-level error, no response
	// rsp, if set, replaces the scripted response
	rsp func(intents sets.Set[string]) *sdcpb.TransactionSetResponse

	// snapshots, if set, gets every committed intent before TransactionSet
	// returns, like the config snapshot service does from the data-server
	snapshots *configsnapshot.Server

	confirms   []string // transaction IDs confirmed
	onConfirm  func()
	confirmErr error
}

func (f *fakeDataServer) TransactionSet(ctx context.Context, req *sdcpb.TransactionSetRequest, _ ...grpc.CallOption) (*sdcpb.TransactionSetResponse, error) {
	if f.onSet != nil {
		f.onSet()
	}
	intents := sets.New[string]()
	for _, i := range req.GetIntents() {
		intents.Insert(i.GetIntent())
	}
	f.calls = append(f.calls, intents)
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return nil, f.err
	}
	if f.rsp != nil {
		return f.rsp(intents), nil
	}
	if f.abort != "" {
		return outcomeResponse(intents, nil, f.abort), nil
	}
	if failed := intents.Intersection(f.fail); failed.Len() > 0 {
		return outcomeResponse(intents, failedWith(failed, "rejected"), ""), nil
	}
	if intents.Has("default.secondary") && !intents.Has("default.base") {
		return outcomeResponse(intents, failedWith(sets.New("default.secondary"), "mandatory leaf missing"), ""), nil
	}
	if err := f.writeSnapshots(ctx, req); err != nil {
		return nil, err
	}
	return outcomeResponse(intents, nil, ""), nil
}

func (f *fakeDataServer) writeSnapshots(ctx context.Context, req *sdcpb.TransactionSetRequest) error {
	if f.snapshots == nil {
		return nil
	}
	namespace, target, _ := strings.Cut(req.GetDatastoreName(), ".")
	for _, intent := range req.GetIntents() {
		_, name, _ := strings.Cut(intent.GetIntent(), ".")
		if intent.GetDelete() {
			if _, err := f.snapshots.Delete(ctx, &config_read.DeleteConfigRequest{
				TargetNamespace: namespace, TargetName: target, Name: name,
			}); err != nil {
				return err
			}
			continue
		}
		entry := &config_read.ConfigEntry{
			Name: name, Namespace: namespace, Priority: intent.GetPriority(),
			NonRevertive: intent.GetNonRevertive(), SensitivePaths: intent.GetSensitivePaths(),
		}
		for _, u := range intent.GetUpdate() {
			entry.Config = append(entry.Config, &config_read.ConfigBlob{
				Path: u.GetPath().ToXPath(false), Value: u.GetValue().GetJsonVal(),
			})
		}
		if _, err := f.snapshots.Modify(ctx, &config_read.ModifyConfigRequest{
			TargetNamespace: namespace, TargetName: target, Config: entry,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeDataServer) TransactionConfirm(_ context.Context, req *sdcpb.TransactionConfirmRequest, _ ...grpc.CallOption) (*sdcpb.TransactionConfirmResponse, error) {
	if f.onConfirm != nil {
		f.onConfirm()
	}
	if f.confirmErr != nil {
		return nil, f.confirmErr
	}
	f.confirms = append(f.confirms, req.GetTransactionId())
	return &sdcpb.TransactionConfirmResponse{}, nil
}

func failedWith(names sets.Set[string], reason string) map[string]string {
	out := make(map[string]string, names.Len())
	for name := range names {
		out[name] = reason
	}
	return out
}

// outcomeResponse reports every intent: FAILED with its reason in failed,
// otherwise ABORTED when an intent failed or abort is set, otherwise SUCCESS.
func outcomeResponse(intents sets.Set[string], failed map[string]string, abort string) *sdcpb.TransactionSetResponse {
	if abort == "" && len(failed) > 0 {
		abort = "aborted, the transaction failed on " + strings.Join(sets.List(sets.KeySet(failed)), ", ")
	}
	rsp := &sdcpb.TransactionSetResponse{
		Status:  sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS,
		Intents: make(map[string]*sdcpb.TransactionSetResponseIntent, intents.Len()),
	}
	for name := range intents {
		switch reason, ok := failed[name]; {
		case ok:
			rsp.Intents[name] = &sdcpb.TransactionSetResponseIntent{
				Status: sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_FAILED,
				Errors: []string{reason},
			}
		case abort != "":
			rsp.Intents[name] = &sdcpb.TransactionSetResponseIntent{
				Status: sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_ABORTED,
				Errors: []string{abort},
			}
		default:
			rsp.Intents[name] = &sdcpb.TransactionSetResponseIntent{
				Status: sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_SUCCESS,
			}
		}
	}
	if abort != "" {
		rsp.Status = sdcpb.TransactionStatus_TRANSACTION_STATUS_FAILED
	}
	return rsp
}

func newTargetConfig(name string, priority int32) *configv1.Config {
	return &configv1.Config{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  "default",
			UID:        types.UID("uid-" + name), // set by the api-server
			Generation: 1,
			Labels: map[string]string{
				internalconfig.TargetNameKey: "dev1",
			},
		},
		Spec: configv1.ConfigSpec{
			Priority: priority,
			Config: []configv1.ConfigBlob{{
				Path:  "/interface[name=ethernet-1/1]",
				Value: runtime.RawExtension{Raw: []byte(`{"admin-state":"enable"}`)},
			}},
		},
	}
}

func getTargetConfig(t *testing.T, c client.Client, name string) *configv1.Config {
	t.Helper()
	cfg := &configv1.Config{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, cfg))
	return cfg
}

func assertConfigApplied(t *testing.T, c client.Client, name string) {
	t.Helper()
	cfg := getTargetConfig(t, c, name)
	assert.True(t, cfg.GetCondition(configv1.ConditionTypeConfigReady).IsTrue(), "%s: ConfigReady", name)
	assert.NotNil(t, cfg.Status.AppliedConfig, "%s: appliedConfig", name)
	assert.Nil(t, cfg.Status.DeviationGeneration, "%s: deviationGeneration", name)
}

// newFakeConfigClient returns a fake client for Configs; list, if set,
// intercepts List.
//
// The generated applyconfiguration schema is empty, so the fake has no schema
// for Config and its server-side apply does not match the apiserver's (lists
// are atomic, the finalizer apply conflicts on spec). The applies Config
// takes are therefore modelled here the way the apiserver handles them:
//   - main resource: only the finalizer apply, which adds or removes our entry
//     of the finalizers set;
//   - status: per field manager, conditions are keyed on type and every other
//     status field is owned as a whole; an apply removes what the manager
//     applied before and leaves out now, a resourceVersion is a precondition
//     (409 on mismatch), and an update that changes nothing is dropped.
func newFakeConfigClient(t *testing.T, list func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error, objs ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.AddToScheme(scheme))
	status := newStatusApplier()
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&configv1.Config{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: list,
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				ac, ok := obj.(*configv1apply.ConfigApplyConfiguration)
				if !ok || ac.Spec != nil || ac.Status != nil {
					return c.Apply(ctx, obj, opts...)
				}
				current := &configv1.Config{}
				if err := c.Get(ctx, types.NamespacedName{Namespace: *ac.Namespace, Name: *ac.Name}, current); err != nil {
					return err
				}
				if slices.Contains(ac.Finalizers, finalizer) {
					controllerutil.AddFinalizer(current, finalizer)
				} else {
					controllerutil.RemoveFinalizer(current, finalizer)
				}
				return c.Update(ctx, current)
			},
			SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				ac, ok := obj.(*configv1apply.ConfigApplyConfiguration)
				if !ok || sub != "status" {
					return c.SubResource(sub).Apply(ctx, obj, opts...)
				}
				applyOpts := &client.SubResourceApplyOptions{}
				applyOpts.ApplyOpts(opts)
				return status.apply(ctx, c, ac, applyOpts.FieldManager)
			},
		}).
		Build()
}

// statusApplier models server-side apply of the Config status, see
// newFakeConfigClient.
type statusApplier struct {
	// owned is, per Config and field manager, what the manager applied:
	// "conditions/<type>" or a status field name
	owned map[types.NamespacedName]map[string]sets.Set[string]
}

func newStatusApplier() *statusApplier {
	return &statusApplier{owned: map[types.NamespacedName]map[string]sets.Set[string]{}}
}

func (a *statusApplier) apply(ctx context.Context, c client.Client, ac *configv1apply.ConfigApplyConfiguration, manager string) error {
	key := types.NamespacedName{Namespace: *ac.Namespace, Name: *ac.Name}
	current := &configv1.Config{}
	if err := c.Get(ctx, key, current); err != nil {
		return err
	}
	if ac.ResourceVersion != nil && *ac.ResourceVersion != current.ResourceVersion {
		return apierrors.NewConflict(configv1.Resource("configs"), key.Name,
			errors.New("the object has been modified"))
	}

	applied, err := toMap(ac.Status)
	if err != nil {
		return err
	}
	cur, err := toMap(current.Status)
	if err != nil {
		return err
	}
	before, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	appliedConds, _ := applied["conditions"].([]any)
	curConds, _ := cur["conditions"].([]any)
	delete(applied, "conditions")

	now := sets.New[string]()
	for k := range applied {
		now.Insert(k)
	}
	for _, cond := range appliedConds {
		now.Insert("conditions/" + condType(cond))
	}

	// what the manager owned and leaves out now is removed
	if a.owned[key] == nil {
		a.owned[key] = map[string]sets.Set[string]{}
	}
	for k := range a.owned[key][manager].Difference(now) {
		if typ, ok := strings.CutPrefix(k, "conditions/"); ok {
			curConds = slices.DeleteFunc(curConds, func(c any) bool { return condType(c) == typ })
			continue
		}
		delete(cur, k)
	}
	a.owned[key][manager] = now

	for k, v := range applied {
		cur[k] = v
	}
	for _, cond := range appliedConds {
		i := slices.IndexFunc(curConds, func(c any) bool { return condType(c) == condType(cond) })
		if i < 0 {
			curConds = append(curConds, cond)
		} else {
			curConds[i] = cond
		}
	}
	cur["conditions"] = curConds

	data, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	// like the apiserver: a status update that changes nothing is dropped
	if string(data) == string(before) {
		return nil
	}
	current.Status = configv1.ConfigStatus{}
	if err := json.Unmarshal(data, &current.Status); err != nil {
		return err
	}
	return c.Status().Update(ctx, current)
}

func toMap(v any) (map[string]any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if string(data) == "null" {
		return m, nil
	}
	return m, json.Unmarshal(data, &m)
}

func condType(c any) string {
	m, _ := c.(map[string]any)
	t, _ := m["type"].(string)
	return t
}

// transact lists the Configs of the target, as the reconciler does, and
// transacts them.
func transact(t *testing.T, tr *Transactor, c client.Client, target *configv1.Target, dsctx *DatastoreHandle) (bool, error) {
	t.Helper()
	cfgs, err := ListTargetConfigs(context.Background(), c, target)
	require.NoError(t, err)
	return tr.Transact(context.Background(), target, dsctx, cfgs)
}

func newTestDatastore(ds *fakeDataServer) *DatastoreHandle {
	return &DatastoreHandle{
		DatastoreName: "default.dev1",
		Client:        ds,
		Schema:        &configv1.ConfigStatusLastKnownGoodSchema{Type: "srl", Vendor: "nokia", Version: "24.10.1"},
	}
}

// sdcio/config-server#533: secondary fails unrecoverably on its own, is
// retried together with base and succeeds. A Ready update from a cache that
// has not seen the success yet must not write the old failure back.
func TestTransact_RetriedUnrecoverableSurvivesStaleCache(t *testing.T) {
	ctx := context.Background()

	// once stale is set, every Config List returns the first snapshot taken
	stale := false
	staleLists := 0
	var snapshot *configv1.ConfigList
	c := newFakeConfigClient(t,
		func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			cl, ok := list.(*configv1.ConfigList)
			if !ok || !stale {
				return c.List(ctx, list, opts...)
			}
			staleLists++
			if snapshot == nil {
				if err := c.List(ctx, cl, opts...); err != nil {
					return err
				}
				snapshot = cl.DeepCopy()
				return nil
			}
			snapshot.DeepCopyInto(cl)
			return nil
		},
		newTargetConfig("secondary", 20))

	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	tr := NewTransactor(c)

	// secondary alone: the intent error is reported on the Config
	_, _ = transact(t, tr, c, target, dsctx)
	require.False(t, getTargetConfig(t, c, "secondary").IsRecoverable(), "secondary must be unrecoverable")

	require.NoError(t, c.Create(ctx, newTargetConfig("base", 10)))
	stale = true

	// no conflict: a transaction result is written once, unconditionally
	retry, err := transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	assert.False(t, retry)
	assert.Equal(t, 1, staleLists, "one List per transaction")
	require.Len(t, ds.calls, 2)
	assert.Equal(t, sets.New("default.base", "default.secondary"), ds.calls[1], "secondary is retried with base")
	assertConfigApplied(t, c, "secondary")
	assertConfigApplied(t, c, "base")
	// Ready follows the outcome just written, not the stale list
	assert.True(t, getTargetConfig(t, c, "secondary").GetCondition(condv1.ConditionTypeReady).IsTrue(), "secondary: Ready")
	assert.True(t, getTargetConfig(t, c, "base").GetCondition(condv1.ConditionTypeReady).IsTrue(), "base: Ready")
}

// The finalizer is on the Config before the dataserver has its intent, and
// other finalizers are left alone on add and remove.
func TestTransact_FinalizerBeforeTransaction(t *testing.T) {
	ctx := context.Background()
	const other = "example.com/other"

	cfg := newTargetConfig("base", 10)
	cfg.Finalizers = []string{other}
	c := newFakeConfigClient(t, nil, cfg)

	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	ds.onSet = func() {
		assert.Contains(t, getTargetConfig(t, c, "base").Finalizers, finalizer, "finalizer before the intent")
	}
	tr := NewTransactor(c)

	_, err := transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.calls, 1)
	assert.ElementsMatch(t, []string{other, finalizer}, getTargetConfig(t, c, "base").Finalizers)
	assertConfigApplied(t, c, "base")
	deviationKey := types.NamespacedName{Namespace: "default", Name: configv1.DeviationName(configv1.DeviationType_CONFIG, "base")}
	require.NoError(t, c.Get(ctx, deviationKey, &configv1.Deviation{}))

	ds.onSet = nil
	require.NoError(t, c.Delete(ctx, getTargetConfig(t, c, "base")))
	_, err = transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.calls, 2)
	assert.Equal(t, []string{other}, getTargetConfig(t, c, "base").Finalizers)
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, deviationKey, &configv1.Deviation{})), "deviation deleted")
}

// A failed transaction writes ConfigReady only: appliedConfig, which recovery
// replays, survives even when the failure is written from a cache that has
// not seen the earlier success.
func TestTransact_FailureKeepsAppliedConfig(t *testing.T) {
	// once stale is set, every Config List returns the first snapshot taken:
	// the Config before its first success
	stale := false
	var snapshot *configv1.ConfigList
	c := newFakeConfigClient(t,
		func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			cl, ok := list.(*configv1.ConfigList)
			if ok && stale {
				snapshot.DeepCopyInto(cl)
				return nil
			}
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if ok && snapshot == nil {
				snapshot = cl.DeepCopy()
			}
			return nil
		},
		newTargetConfig("base", 10))

	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	tr := NewTransactor(c)

	_, err := transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	assertConfigApplied(t, c, "base")

	// the stale cache has not seen the success: base is transacted again and fails
	stale = true
	ds.fail = sets.New("default.base")
	_, _ = transact(t, tr, c, target, dsctx)
	require.Len(t, ds.calls, 2)

	cfg := getTargetConfig(t, c, "base")
	assert.Equal(t, string(condv1.ConditionReasonUnrecoverable),
		cfg.GetCondition(configv1.ConditionTypeConfigReady).Reason)
	assert.Equal(t, ptr.To[int64](0), cfg.Status.DeviationGeneration)
	assert.NotNil(t, cfg.Status.AppliedConfig, "appliedConfig survives the failure")
	assert.Equal(t, dsctx.Schema, cfg.Status.LastKnownGoodSchema, "lastKnownGoodSchema survives the failure")
	assert.NotNil(t, cfg.Status.LastAppliedTime, "lastAppliedTime survives the failure")
}

// newDeletingConfig returns a Config that holds the transactor finalizer, so
// deleting it only sets the deletion timestamp.
func newDeletingConfig(name string) *configv1.Config {
	cfg := newTargetConfig(name, 10)
	cfg.Finalizers = []string{finalizer}
	return cfg
}

func deleteConfig(t *testing.T, c client.Client, name string) {
	t.Helper()
	require.NoError(t, c.Delete(context.Background(), getTargetConfig(t, c, name)))
}

func assertConfigGone(t *testing.T, c client.Client, name string) {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &configv1.Config{})
	assert.True(t, apierrors.IsNotFound(err), "%s: released, got %v", name, err)
}

// Without a transaction (target not ready, ...), deleting Configs are
// released and the others are left alone (sdcio/config-server#529).
func TestReleaseDeletingConfigs(t *testing.T) {
	ctx := context.Background()
	c := newFakeConfigClient(t, nil, newDeletingConfig("gone"), newDeletingConfig("kept"))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	tr := NewTransactor(c)

	deleteConfig(t, c, "gone")
	cfgs, err := ListTargetConfigs(ctx, c, target)
	require.NoError(t, err)
	require.NoError(t, tr.ReleaseDeletingConfigs(ctx, cfgs))

	assertConfigGone(t, c, "gone")
	assert.Equal(t, []string{finalizer}, getTargetConfig(t, c, "kept").Finalizers)
}

// The delete intent does not depend on the spec: an unrecoverable Config is
// still deleted.
func TestTransact_DeletesUnrecoverable(t *testing.T) {
	cfg := newDeletingConfig("bad")
	cfg.SetConditions(configv1.ConfigFailedUnrecoverable(cfg.GetGeneration(), "malformed intent"))
	c := newFakeConfigClient(t, nil, cfg)
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	tr := NewTransactor(c)

	deleteConfig(t, c, "bad")
	_, err := transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.calls, 1)
	assert.Equal(t, sets.New("default.bad"), ds.calls[0])
	assertConfigGone(t, c, "bad")
}

// A deleting orphan Config is part of the regular transaction: the
// dataserver handles the orphan delete policy, and the Config is released
// once the transaction succeeds.
func TestTransact_OrphanDeletedInTransaction(t *testing.T) {
	orphan := newDeletingConfig("orphan")
	orphan.Spec.Lifecycle = &configv1.Lifecycle{DeletionPolicy: configv1.DeletionOrphan}
	c := newFakeConfigClient(t, nil, orphan, newTargetConfig("base", 10))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	tr := NewTransactor(c)

	deleteConfig(t, c, "orphan")
	_, err := transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.calls, 1, "orphan in the regular transaction")
	assert.True(t, ds.calls[0].Has("default.orphan"))
	assertConfigGone(t, c, "orphan")
}

// A committed transaction is confirmed before anything is released: deleting
// and orphan-deleted Configs keep their finalizer while the confirm fails,
// and the updated Config is not marked ready.
func TestTransact_ReleasedOnlyAfterConfirm(t *testing.T) {
	orphan := newDeletingConfig("orphan")
	orphan.Spec.Lifecycle = &configv1.Lifecycle{DeletionPolicy: configv1.DeletionOrphan}
	c := newFakeConfigClient(t, nil, orphan, newDeletingConfig("plain"), newTargetConfig("base", 10))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{confirmErr: errors.New("confirm failed")}
	tr := NewTransactor(c)

	deleteConfig(t, c, "orphan")
	deleteConfig(t, c, "plain")
	retry, err := transact(t, tr, c, target, newTestDatastore(ds))
	assert.True(t, retry, "a failed confirm is retried")
	assert.Error(t, err)
	require.Len(t, ds.calls, 1)
	assert.Equal(t, sets.New("default.orphan", "default.plain", "default.base"), ds.calls[0])
	for _, name := range []string{"orphan", "plain"} {
		assert.Equal(t, []string{finalizer}, getTargetConfig(t, c, name).Finalizers, "%s: held until confirmed", name)
	}
	assert.Nil(t, getTargetConfig(t, c, "base").Status.AppliedConfig, "base: not applied before the confirm")

	ds.confirmErr = nil
	ds.onConfirm = func() {
		for _, name := range []string{"orphan", "plain"} {
			assert.Equal(t, []string{finalizer}, getTargetConfig(t, c, name).Finalizers, "%s: held until confirmed", name)
		}
	}
	retry, err = transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	assert.False(t, retry)
	require.Len(t, ds.calls, 2)
	require.Len(t, ds.confirms, 1, "the committed transaction is confirmed")
	assertConfigGone(t, c, "orphan")
	assertConfigGone(t, c, "plain")
	assertConfigApplied(t, c, "base")
}

// A failure that is no intent's own (e.g. the intended store cannot be
// written) aborts every intent: every Config is retryable with the reason,
// a deleting one keeps its finalizer, and nothing is confirmed.
func TestTransact_AllAbortedRetryable(t *testing.T) {
	c := newFakeConfigClient(t, nil, newTargetConfig("base", 10), newDeletingConfig("gone"))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{abort: "intended store write failed"}
	tr := NewTransactor(c)

	deleteConfig(t, c, "gone")
	retry, err := transact(t, tr, c, target, newTestDatastore(ds))
	assert.True(t, retry)
	assert.Error(t, err)
	assert.Empty(t, ds.confirms)

	for _, name := range []string{"base", "gone"} {
		cfg := getTargetConfig(t, c, name)
		configReady := cfg.GetCondition(configv1.ConditionTypeConfigReady)
		assert.Equal(t, metav1.ConditionFalse, configReady.Status, name)
		assert.Equal(t, string(condv1.ConditionReasonFailed), configReady.Reason, "%s: retryable", name)
		assert.Contains(t, configReady.Message, "intended store write failed", name)
	}
	assert.Equal(t, []string{finalizer}, getTargetConfig(t, c, "gone").Finalizers)

	ds.abort = ""
	_, err = transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	require.Len(t, ds.calls, 2, "retried")
	assertConfigApplied(t, c, "base")
	assertConfigGone(t, c, "gone")
}

// A response that breaks the transaction contract is a dataserver error for
// the whole transaction: every Config fails unrecoverably with it, a deleting
// one keeps its finalizer and is retried, nothing is confirmed.
func TestTransact_DataServerContractError(t *testing.T) {
	success := sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS
	failed := sdcpb.TransactionStatus_TRANSACTION_STATUS_FAILED
	intentSuccess := &sdcpb.TransactionSetResponseIntent{Status: sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_SUCCESS}
	intentFailed := &sdcpb.TransactionSetResponseIntent{Status: sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_FAILED, Errors: []string{"rejected"}}

	cases := map[string]struct {
		rsp  *sdcpb.TransactionSetResponse
		want string
	}{
		"outcome for an intent not sent": {
			rsp: &sdcpb.TransactionSetResponse{Status: success, Intents: map[string]*sdcpb.TransactionSetResponseIntent{
				"default.base": intentSuccess, "default.gone": intentSuccess, "default.other": intentSuccess,
			}},
			want: "intent default.other that was not sent",
		},
		"no outcome for an intent sent": {
			rsp: &sdcpb.TransactionSetResponse{Status: success, Intents: map[string]*sdcpb.TransactionSetResponseIntent{
				"default.base": intentSuccess,
			}},
			want: "no outcome for intent default.gone",
		},
		"unspecified intent status": {
			rsp: &sdcpb.TransactionSetResponse{Status: success, Intents: map[string]*sdcpb.TransactionSetResponseIntent{
				"default.base": intentSuccess, "default.gone": {},
			}},
			want: "no outcome for intent default.gone",
		},
		"unspecified transaction status": {
			rsp: &sdcpb.TransactionSetResponse{Intents: map[string]*sdcpb.TransactionSetResponseIntent{
				"default.base": intentSuccess, "default.gone": intentSuccess,
			}},
			want: "transaction status TRANSACTION_STATUS_UNSPECIFIED",
		},
		"failed intent in a committed transaction": {
			rsp: &sdcpb.TransactionSetResponse{Status: success, Intents: map[string]*sdcpb.TransactionSetResponseIntent{
				"default.base": intentFailed, "default.gone": intentSuccess,
			}},
			want: "intent default.base TRANSACTION_INTENT_STATUS_FAILED in a TRANSACTION_STATUS_SUCCESS transaction",
		},
		"successful intent in a failed transaction": {
			rsp: &sdcpb.TransactionSetResponse{Status: failed, Intents: map[string]*sdcpb.TransactionSetResponseIntent{
				"default.base": intentFailed, "default.gone": intentSuccess,
			}},
			want: "intent default.gone TRANSACTION_INTENT_STATUS_SUCCESS in a TRANSACTION_STATUS_FAILED transaction",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newFakeConfigClient(t, nil, newTargetConfig("base", 10), newDeletingConfig("gone"))
			target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
			ds := &fakeDataServer{rsp: func(sets.Set[string]) *sdcpb.TransactionSetResponse { return tc.rsp }}
			tr := NewTransactor(c)

			deleteConfig(t, c, "gone")
			retry, err := transact(t, tr, c, target, newTestDatastore(ds))
			assert.True(t, retry, "the delete is retried")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, ds.confirms)

			for _, name := range []string{"base", "gone"} {
				configReady := getTargetConfig(t, c, name).GetCondition(configv1.ConditionTypeConfigReady)
				assert.Equal(t, string(condv1.ConditionReasonUnrecoverable), configReady.Reason, name)
				assert.Contains(t, configReady.Message, tc.want, name)
			}
			assert.Equal(t, []string{finalizer}, getTargetConfig(t, c, "gone").Finalizers)
		})
	}
}

// A request-level error (nothing attempted) has no outcome per intent: every
// Config gets the error, classified by its gRPC code. A transient one is
// retried; any other only when deletes are waiting.
func TestTransact_RequestLevelError(t *testing.T) {
	cases := map[string]struct {
		err       error
		deleting  bool
		retry     bool
		wantReady condv1.ConditionReason
	}{
		"transient":               {err: status.Error(codes.Aborted, "transaction ongoing"), retry: true, wantReady: condv1.ConditionReasonFailed},
		"transient with a delete": {err: status.Error(codes.Unavailable, "dataserver unreachable"), deleting: true, retry: true, wantReady: condv1.ConditionReasonFailed},
		"permanent":               {err: status.Error(codes.Unknown, "boom"), retry: false, wantReady: condv1.ConditionReasonUnrecoverable},
		"permanent with a delete": {err: status.Error(codes.Unknown, "boom"), deleting: true, retry: true, wantReady: condv1.ConditionReasonUnrecoverable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			objs := []client.Object{newTargetConfig("base", 10)}
			if tc.deleting {
				objs = append(objs, newDeletingConfig("gone"))
			}
			c := newFakeConfigClient(t, nil, objs...)
			target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
			ds := &fakeDataServer{err: tc.err}
			tr := NewTransactor(c)

			if tc.deleting {
				deleteConfig(t, c, "gone")
			}
			retry, err := transact(t, tr, c, target, newTestDatastore(ds))
			assert.Equal(t, tc.retry, retry)
			require.Error(t, err)
			assert.Empty(t, ds.confirms)

			names := []string{"base"}
			if tc.deleting {
				names = append(names, "gone")
				assert.Equal(t, []string{finalizer}, getTargetConfig(t, c, "gone").Finalizers)
			}
			for _, name := range names {
				configReady := getTargetConfig(t, c, name).GetCondition(configv1.ConditionTypeConfigReady)
				assert.Equal(t, string(tc.wantReady), configReady.Reason, name)
				assert.Contains(t, configReady.Message, tc.err.Error(), name)
			}
		})
	}
}

// The warnings of a failed intent stay on its own Config.
func TestTransact_FailedIntentWarnings(t *testing.T) {
	c := newFakeConfigClient(t, nil, newTargetConfig("bad", 10), newTargetConfig("good", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{rsp: func(intents sets.Set[string]) *sdcpb.TransactionSetResponse {
		rsp := outcomeResponse(intents, failedWith(sets.New("default.bad"), "rejected"), "")
		rsp.Intents["default.bad"].Warnings = []string{"deprecated leaf"}
		return rsp
	}}
	tr := NewTransactor(c)

	_, _ = transact(t, tr, c, target, newTestDatastore(ds))

	bad := getTargetConfig(t, c, "bad").GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, `warning: "deprecated leaf" err rejected`, bad.Message)
	good := getTargetConfig(t, c, "good").GetCondition(configv1.ConditionTypeConfigReady)
	assert.NotContains(t, good.Message, "deprecated leaf")
}

// A FAILED intent marks its Config unrecoverable with the intent's errors;
// the Config aborted with it is retryable and shows the abort reason, but
// the transaction does not retry. Nothing is confirmed. A spec change of the
// FAILED Config sends both again, and both are applied.
func TestTransact_FailedUnrecoverableAbortedRetryable(t *testing.T) {
	c := newFakeConfigClient(t, nil, newTargetConfig("bad", 10), newTargetConfig("good", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{fail: sets.New("default.bad")}
	tr := NewTransactor(c)

	retry, err := transact(t, tr, c, target, newTestDatastore(ds))
	assert.False(t, retry, "a FAILED intent is re-sent with the aborted one, so retry waits for its spec change")
	assert.Error(t, err)
	require.Len(t, ds.calls, 1)
	assert.Empty(t, ds.confirms, "a failed transaction is not confirmed")

	bad := getTargetConfig(t, c, "bad")
	badReady := bad.GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, metav1.ConditionFalse, badReady.Status)
	assert.Equal(t, string(condv1.ConditionReasonUnrecoverable), badReady.Reason)
	assert.Contains(t, badReady.Message, "rejected")
	assert.Equal(t, ptr.To[int64](0), bad.Status.DeviationGeneration)
	assert.False(t, bad.IsRecoverable(), "bad waits for a spec change")

	good := getTargetConfig(t, c, "good")
	goodReady := good.GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, metav1.ConditionFalse, goodReady.Status)
	assert.Equal(t, string(condv1.ConditionReasonFailed), goodReady.Reason, "aborted: retryable")
	assert.Contains(t, goodReady.Message, "aborted, the transaction failed on default.bad")
	assert.Nil(t, good.Status.DeviationGeneration)
	assert.True(t, good.IsRecoverable())
	assert.Nil(t, good.Status.AppliedConfig, "not applied")

	ready := good.GetCondition(condv1.ConditionTypeReady)
	assert.Equal(t, metav1.ConditionFalse, ready.Status, "Ready follows the abort")
	assert.Equal(t, goodReady.Message, ready.Message)

	// the spec change triggers the reconcile; the fixed spec is accepted
	bad.Spec.Config[0].Value = runtime.RawExtension{Raw: []byte(`{"admin-state":"disable"}`)}
	bad.Generation = 2
	require.NoError(t, c.Update(context.Background(), bad))
	ds.fail = nil
	retry, err = transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	assert.False(t, retry)
	require.Len(t, ds.calls, 2)
	assert.Equal(t, sets.New("default.bad", "default.good"), ds.calls[1])
	assertConfigApplied(t, c, "bad")
	assertConfigApplied(t, c, "good")
}

// After a failed transaction, the transactor asks for a retry when every
// intent was aborted, or when a delete is waiting: a deleting Config has no
// spec change to wait for. A FAILED update alone waits for its spec change.
func TestTransact_FailedTransactionRetry(t *testing.T) {
	cases := map[string]struct {
		fail     string // the FAILED intent, if any
		abort    string // every intent is ABORTED with this reason
		deleting bool
		retry    bool
	}{
		"failed update":               {fail: "default.bad", retry: false},
		"failed update with a delete": {fail: "default.bad", deleting: true, retry: true},
		"all aborted":                 {abort: "intended store write failed", retry: true},
		"all aborted with a delete":   {abort: "intended store write failed", deleting: true, retry: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			objs := []client.Object{newTargetConfig("bad", 10), newTargetConfig("good", 20)}
			if tc.deleting {
				objs = append(objs, newDeletingConfig("gone"))
			}
			c := newFakeConfigClient(t, nil, objs...)
			target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
			ds := &fakeDataServer{abort: tc.abort}
			if tc.fail != "" {
				ds.fail = sets.New(tc.fail)
			}
			tr := NewTransactor(c)

			if tc.deleting {
				deleteConfig(t, c, "gone")
			}
			retry, err := transact(t, tr, c, target, newTestDatastore(ds))
			assert.Equal(t, tc.retry, retry)
			require.Error(t, err, "a failed transaction backs off")
			require.Len(t, ds.calls, 1)
			assert.Empty(t, ds.confirms)
			if tc.deleting {
				assert.True(t, ds.calls[0].Has("default.gone"))
				gone := getTargetConfig(t, c, "gone")
				assert.Equal(t, []string{finalizer}, gone.Finalizers, "held until the delete succeeds")
				configReady := gone.GetCondition(configv1.ConditionTypeConfigReady)
				assert.Equal(t, string(condv1.ConditionReasonFailed), configReady.Reason, "aborted: recoverable")
				assert.True(t, strings.HasPrefix(configReady.Message, deletingPrefix), "ConfigReady message: %q", configReady.Message)
			}
		})
	}
}

// An intent the dataserver reports without errors still gives its Config a
// message: an ABORTED one names the FAILED intents, if any.
func TestTransact_OutcomeWithoutErrors(t *testing.T) {
	aborted := sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_ABORTED
	failed := sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_FAILED
	cases := map[string]struct {
		bad, good sdcpb.TransactionIntentStatus
		wantBad   string
		wantGood  string
	}{
		"failed and aborted": {bad: failed, good: aborted,
			wantBad: "intent failed, no reason reported", wantGood: "intent aborted, the transaction failed on default.bad"},
		"all aborted": {bad: aborted, good: aborted,
			wantBad: "intent aborted, no reason reported", wantGood: "intent aborted, no reason reported"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newFakeConfigClient(t, nil, newTargetConfig("bad", 10), newTargetConfig("good", 20))
			target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
			ds := &fakeDataServer{rsp: func(sets.Set[string]) *sdcpb.TransactionSetResponse {
				return &sdcpb.TransactionSetResponse{
					Status: sdcpb.TransactionStatus_TRANSACTION_STATUS_FAILED,
					Intents: map[string]*sdcpb.TransactionSetResponseIntent{
						"default.bad":  {Status: tc.bad},
						"default.good": {Status: tc.good},
					},
				}
			}}
			tr := NewTransactor(c)

			_, err := transact(t, tr, c, target, newTestDatastore(ds))
			require.Error(t, err)
			bad := getTargetConfig(t, c, "bad").GetCondition(configv1.ConditionTypeConfigReady)
			assert.Contains(t, bad.Message, tc.wantBad)
			good := getTargetConfig(t, c, "good").GetCondition(configv1.ConditionTypeConfigReady)
			assert.Contains(t, good.Message, tc.wantGood)
		})
	}
}

// The warnings of a committed intent stay on its own Config.
func TestTransact_SucceededIntentWarnings(t *testing.T) {
	c := newFakeConfigClient(t, nil, newTargetConfig("warned", 10), newTargetConfig("clean", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{rsp: func(intents sets.Set[string]) *sdcpb.TransactionSetResponse {
		rsp := outcomeResponse(intents, nil, "")
		rsp.Intents["default.warned"].Warnings = []string{"deprecated leaf"}
		return rsp
	}}
	tr := NewTransactor(c)

	_, err := transact(t, tr, c, target, newTestDatastore(ds))
	require.NoError(t, err)
	assertConfigApplied(t, c, "warned")
	assertConfigApplied(t, c, "clean")

	warned := getTargetConfig(t, c, "warned")
	assert.Equal(t, `warning: "deprecated leaf"`, warned.GetCondition(configv1.ConditionTypeConfigReady).Message)
	assert.Equal(t, `warning: "deprecated leaf"`, warned.GetCondition(condv1.ConditionTypeReady).Message)
	assert.Empty(t, getTargetConfig(t, c, "clean").GetCondition(configv1.ConditionTypeConfigReady).Message)
}

// A FAILED delete is reported on the deleting Config, prefixed "deleting:",
// on ConfigReady and Ready: the finalizer holds it until the delete succeeds.
// Unlike an update it has no spec change to wait for, so it is retried with
// backoff although it is unrecoverable.
func TestTransact_DeleteFailureReported(t *testing.T) {
	c := newFakeConfigClient(t, nil, newDeletingConfig("bad"))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{fail: sets.New("default.bad")}
	tr := NewTransactor(c)

	deleteConfig(t, c, "bad")
	retry, err := transact(t, tr, c, target, newTestDatastore(ds))
	assert.True(t, retry, "a failed delete is retried")
	assert.Error(t, err)
	require.Len(t, ds.calls, 1)
	assert.Empty(t, ds.confirms)

	cfg := getTargetConfig(t, c, "bad")
	assert.Equal(t, []string{finalizer}, cfg.Finalizers, "held until the delete succeeds")

	configReady := cfg.GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, metav1.ConditionFalse, configReady.Status)
	assert.Equal(t, string(condv1.ConditionReasonUnrecoverable), configReady.Reason)
	assert.True(t, strings.HasPrefix(configReady.Message, deletingPrefix), "ConfigReady message: %q", configReady.Message)
	assert.Contains(t, configReady.Message, "rejected")

	ready := cfg.GetCondition(condv1.ConditionTypeReady)
	assert.Equal(t, metav1.ConditionFalse, ready.Status, "Ready follows the failed delete")
	assert.Equal(t, configReady.Message, ready.Message)
}

// A delete that another config depends on fails on that config (e.g. a
// leafref to what is deleted); the deleting one is aborted with it. The
// deleting Config shows the abort reason, keeps its finalizer and is retried.
func TestTransact_DeleteAbortedReported(t *testing.T) {
	c := newFakeConfigClient(t, nil, newDeletingConfig("base"), newTargetConfig("dependent", 10))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{fail: sets.New("default.dependent")}
	tr := NewTransactor(c)

	deleteConfig(t, c, "base")
	retry, err := transact(t, tr, c, target, newTestDatastore(ds))
	assert.True(t, retry, "the waiting delete is retried despite the FAILED update")
	assert.Error(t, err)
	require.Len(t, ds.calls, 1)
	require.True(t, ds.calls[0].Has("default.base"))
	assert.Empty(t, ds.confirms)

	cfg := getTargetConfig(t, c, "base")
	assert.Equal(t, []string{finalizer}, cfg.Finalizers, "held until the delete succeeds")

	configReady := cfg.GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, metav1.ConditionFalse, configReady.Status)
	assert.Equal(t, string(condv1.ConditionReasonFailed), configReady.Reason, "aborted: recoverable")
	assert.True(t, strings.HasPrefix(configReady.Message, deletingPrefix), "ConfigReady message: %q", configReady.Message)
	assert.Contains(t, configReady.Message, "aborted, the transaction failed on default.dependent")
	assert.Nil(t, cfg.Status.DeviationGeneration)

	ready := cfg.GetCondition(condv1.ConditionTypeReady)
	assert.Equal(t, metav1.ConditionFalse, ready.Status, "Ready follows the aborted delete")
	assert.Equal(t, configReady.Message, ready.Message)

	dependent := getTargetConfig(t, c, "dependent").GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, string(condv1.ConditionReasonUnrecoverable), dependent.Reason, "the dependent keeps its own failure")
	assert.False(t, strings.HasPrefix(dependent.Message, deletingPrefix))
}

// Only a deleting Config gets the prefix.
func TestFailedResult_DeletingPrefix(t *testing.T) {
	ctx := context.Background()
	cfg := newConfigWithPriorSuccess("cfg-deleting")

	res := failedResult(ctx, toInternalConfig(t, cfg), "", errors.New("device timeout"), false)
	assert.False(t, strings.HasPrefix(res.configReady.Message, deletingPrefix), "not deleting: %q", res.configReady.Message)

	cfg.DeletionTimestamp = ptr.To(metav1.Now())
	res = failedResult(ctx, toInternalConfig(t, cfg), "", errors.New("device timeout"), false)
	assert.Equal(t, "deleting: err device timeout", res.configReady.Message)
}

func TestDeleteRetry(t *testing.T) {
	deleting := map[string]*internalconfig.Config{"default.customer-sr1": {}}
	nonRecoverable := errors.New("errTimeoutError: channel timeout sending input to device")

	retry, err := deleteRetry(deleting, false, nonRecoverable) // deletes: retried even if non recoverable
	assert.True(t, retry)
	assert.ErrorIs(t, err, nonRecoverable)

	retry, err = deleteRetry(deleting, false, nil) // intent errors only: still backs off
	assert.True(t, retry)
	assert.Error(t, err)

	retry, err = deleteRetry(nil, false, nonRecoverable) // no deletes: unchanged
	assert.False(t, retry)
	assert.ErrorIs(t, err, nonRecoverable)
}

// setConfigReadyTime moves the ConfigReady transition of a stored Config to
// ts: timestamps have second precision, so the test cannot rely on two
// applies landing in different seconds.
func setConfigReadyTime(t *testing.T, c client.Client, name string, ts metav1.Time) {
	t.Helper()
	cfg := getTargetConfig(t, c, name)
	found := false
	for i := range cfg.Status.Conditions {
		if cfg.Status.Conditions[i].Type == string(configv1.ConditionTypeConfigReady) {
			cfg.Status.Conditions[i].LastTransitionTime = ts
			found = true
		}
	}
	require.True(t, found, "%s: ConfigReady", name)
	require.NoError(t, c.Status().Update(context.Background(), cfg))
}

// setLastAppliedTime sets status.lastAppliedTime of a stored Config to ts,
// like setConfigReadyTime.
func setLastAppliedTime(t *testing.T, c client.Client, name string, ts metav1.Time) {
	t.Helper()
	cfg := getTargetConfig(t, c, name)
	cfg.Status.LastAppliedTime = &ts
	require.NoError(t, c.Status().Update(context.Background(), cfg))
}

// sdcio/config-server#556: status.lastAppliedTime is the time of the last
// apply of new content. A config sent unchanged with it (every config of the
// target goes out when one changes) keeps its time, and its status is not
// written. ConfigReady keeps the Kubernetes meaning: its lastTransitionTime
// only moves when its status flips.
func TestTransact_LastAppliedTimeOnlyOnNewContent(t *testing.T) {
	ctx := context.Background()
	c := newFakeConfigClient(t, nil, newTargetConfig("base", 10), newTargetConfig("secondary", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	tr := NewTransactor(c)

	_, err := transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	assertConfigApplied(t, c, "base")
	assertConfigApplied(t, c, "secondary")
	require.NotNil(t, getTargetConfig(t, c, "base").Status.LastAppliedTime, "base: first apply sets the time")
	require.NotNil(t, getTargetConfig(t, c, "secondary").Status.LastAppliedTime, "secondary: first apply sets the time")

	old := metav1.NewTime(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	for _, name := range []string{"base", "secondary"} {
		setConfigReadyTime(t, c, name, old)
		setLastAppliedTime(t, c, name, old)
	}
	secondaryRV := getTargetConfig(t, c, "secondary").ResourceVersion

	// only base changes
	base := getTargetConfig(t, c, "base")
	base.Spec.Config[0].Value = runtime.RawExtension{Raw: []byte(`{"admin-state":"disable"}`)}
	require.NoError(t, c.Update(ctx, base))

	_, err = transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.calls, 2)
	assert.Equal(t, sets.New("default.base", "default.secondary"), ds.calls[1], "unchanged secondary is sent with base")

	base = getTargetConfig(t, c, "base")
	require.NotNil(t, base.Status.LastAppliedTime)
	assert.True(t, base.Status.LastAppliedTime.After(old.Time), "base: new content moves lastAppliedTime")
	baseReady := base.GetCondition(configv1.ConditionTypeConfigReady)
	assert.True(t, baseReady.IsTrue())
	assert.True(t, baseReady.LastTransitionTime.Time.Equal(old.Time), "base: ConfigReady stays True, lastTransitionTime stays")
	assert.Equal(t, base.GetGeneration(), baseReady.ObservedGeneration)

	secondary := getTargetConfig(t, c, "secondary")
	require.NotNil(t, secondary.Status.LastAppliedTime)
	assert.True(t, secondary.Status.LastAppliedTime.Time.Equal(old.Time), "secondary: sent unchanged, keeps lastAppliedTime")
	assert.Equal(t, secondaryRV, secondary.ResourceVersion, "secondary: status not written")
}

// sdcio/config-server#556: a recovery replays the applied config into a
// target that comes back under sdc management, so lastAppliedTime moves for
// the replayed configs. appliedConfig is carried, and ConfigReady stays True
// with its lastTransitionTime. A config that was never applied is not
// replayed and gets no time.
func TestRecoverConfigs_MovesLastAppliedTime(t *testing.T) {
	ctx := context.Background()
	c := newFakeConfigClient(t, nil, newTargetConfig("base", 10), newTargetConfig("secondary", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{}
	dsctx := newTestDatastore(ds)
	recovered := false
	dsctx.MarkRecovered = func(b bool) { recovered = b }
	tr := NewTransactor(c)

	_, err := transact(t, tr, c, target, dsctx)
	require.NoError(t, err)

	old := metav1.NewTime(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	for _, name := range []string{"base", "secondary"} {
		setConfigReadyTime(t, c, name, old)
		setLastAppliedTime(t, c, name, old)
	}
	appliedBefore := getTargetConfig(t, c, "base").Status.AppliedConfig
	// never applied: not part of the recovery
	require.NoError(t, c.Create(ctx, newTargetConfig("fresh", 30)))

	msg, err := tr.RecoverConfigs(ctx, target, dsctx)
	require.NoError(t, err)
	assert.Nil(t, msg)
	assert.True(t, recovered, "datastore marked recovered")
	require.Len(t, ds.calls, 2)
	assert.Equal(t, sets.New("default.base", "default.secondary"), ds.calls[1], "recovery replays the applied configs")
	require.Len(t, ds.confirms, 2)
	assert.Equal(t, "recovery", ds.confirms[1], "a committed recovery is confirmed")

	for _, name := range []string{"base", "secondary"} {
		cfg := getTargetConfig(t, c, name)
		require.NotNil(t, cfg.Status.LastAppliedTime, "%s: lastAppliedTime", name)
		assert.True(t, cfg.Status.LastAppliedTime.After(old.Time), "%s: recovery moves lastAppliedTime", name)
		ready := cfg.GetCondition(configv1.ConditionTypeConfigReady)
		assert.True(t, ready.IsTrue(), "%s: ConfigReady", name)
		assert.True(t, ready.LastTransitionTime.Time.Equal(old.Time), "%s: ConfigReady stays True, lastTransitionTime stays", name)
	}
	assert.Equal(t, appliedBefore, getTargetConfig(t, c, "base").Status.AppliedConfig, "appliedConfig carried")
	assert.Nil(t, getTargetConfig(t, c, "fresh").Status.LastAppliedTime, "fresh: not recovered, no time")
}

// errDeviceNotConnected is what the dataserver returns when a transaction
// needs a device that is not connected (ErrNotConnected -> Unavailable).
var errDeviceNotConnected = status.Error(codes.Unavailable, "default.dev1: not connected: dial tcp 10.0.0.1:57400: i/o timeout")

// A transaction is sent while the device is disconnected. When the dataserver
// rejects it as not connected, the configs are not ready with
// TargetNotConnected, their outcome is kept, and nothing is retried with
// backoff: the reconnect triggers the next transaction.
func TestTransact_TargetNotConnected(t *testing.T) {
	// applied before, then its spec changed: an update to transact
	prior := newTargetConfig("applied", 10)
	prior.Status.AppliedConfig = prior.Spec.DeepCopy()
	prior.SetConditions(configv1.ConfigReady(prior.GetGeneration(), ""))
	prior.Spec.Config[0].Value = runtime.RawExtension{Raw: []byte(`{"admin-state":"disable"}`)}
	prior.Generation = 2
	c := newFakeConfigClient(t, nil, prior, newDeletingConfig("deleting"))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{err: errDeviceNotConnected}
	tr := NewTransactor(c)

	deleteConfig(t, c, "deleting")
	retry, err := transact(t, tr, c, target, newTestDatastore(ds))
	require.ErrorIs(t, err, ErrTargetNotConnected)
	assert.Contains(t, err.Error(), "i/o timeout", "the dataserver details are kept")
	assert.False(t, retry, "no backoff retry, the reconnect triggers")
	require.Len(t, ds.calls, 1, "the transaction went to the dataserver")
	assert.Equal(t, sets.New("default.applied", "default.deleting"), ds.calls[0], "assembled as when connected")

	for _, name := range []string{"applied", "deleting"} {
		cfg := getTargetConfig(t, c, name)
		ready := cfg.GetCondition(condv1.ConditionTypeReady)
		assert.False(t, ready.IsTrue(), "%s: Ready", name)
		assert.Equal(t, string(configv1.ConfigReasonTargetNotConnected), ready.Reason, "%s: Ready reason", name)
		assert.NotEqual(t, string(condv1.ConditionReasonFailed),
			cfg.GetCondition(configv1.ConditionTypeConfigReady).Reason, "%s: no failed outcome", name)
		assert.NotEqual(t, string(condv1.ConditionReasonUnrecoverable),
			cfg.GetCondition(configv1.ConditionTypeConfigReady).Reason, "%s: no unrecoverable outcome", name)
	}
	assert.True(t, getTargetConfig(t, c, "applied").IsRecoverable(), "applied: still recoverable")
	assert.Equal(t, []string{finalizer}, getTargetConfig(t, c, "deleting").Finalizers, "deleting: held until connected")
	assert.NotNil(t, getTargetConfig(t, c, "applied").Status.AppliedConfig, "applied: appliedConfig kept")
}

// The dataserver commits an orphan delete that needs no device change while
// the device is disconnected: for config-server it is a regular success, the
// Config is released.
func TestTransact_OrphanDeleteWhileDisconnected(t *testing.T) {
	orphan := newDeletingConfig("orphan")
	orphan.Spec.Lifecycle = &configv1.Lifecycle{DeletionPolicy: configv1.DeletionOrphan}
	c := newFakeConfigClient(t, nil, orphan)
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	ds := &fakeDataServer{} // commits: no device change needed
	dsctx := newTestDatastore(ds)
	dsctx.Status = RuntimeStatus{Phase: PhaseRunning, DSReady: true, DSStoreReady: true, TargetDisconnected: true}
	tr := NewTransactor(c)

	deleteConfig(t, c, "orphan")
	_, err := transact(t, tr, c, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.calls, 1)
	assertConfigGone(t, c, "orphan")
}

// While the device is not connected, Ready shows it on every Config, also
// when the transaction succeeds or has nothing to do; the outcome is still
// written (configs must not show Ready=True while the device is down).
func TestTransact_NotConnectedKeepsReadyNotConnected(t *testing.T) {
	disconnected := RuntimeStatus{Phase: PhaseRunning, DSReady: true, DSStoreReady: true,
		TargetDisconnected: true, TargetStatusDetails: "connection not initialized"}
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}

	assertNotConnected := func(t *testing.T, c client.Client, name string) {
		t.Helper()
		ready := getTargetConfig(t, c, name).GetCondition(condv1.ConditionTypeReady)
		assert.False(t, ready.IsTrue(), "%s: Ready", name)
		assert.Equal(t, string(configv1.ConfigReasonTargetNotConnected), ready.Reason, "%s: Ready reason", name)
		assert.Contains(t, ready.Message, "connection not initialized", "%s: Ready message", name)
	}

	t.Run("nothing to transact", func(t *testing.T) {
		// applied and unchanged: the device drops, the reconcile has nothing to do
		applied := newTargetConfig("applied", 10)
		applied.Status.AppliedConfig = applied.Spec.DeepCopy()
		applied.SetConditions(configv1.ConfigReady(applied.GetGeneration(), ""))
		applied.SetConditions(applied.ReadyFromApplied())
		c := newFakeConfigClient(t, nil, applied)
		ds := &fakeDataServer{}
		dsctx := newTestDatastore(ds)
		dsctx.Status = disconnected

		_, err := transact(t, NewTransactor(c), c, target, dsctx)
		require.NoError(t, err)
		assert.Empty(t, ds.calls, "nothing to transact")
		assertNotConnected(t, c, "applied")
		assert.True(t, getTargetConfig(t, c, "applied").GetCondition(configv1.ConditionTypeConfigReady).IsTrue(),
			"applied: outcome kept")
	})

	t.Run("committed without the device", func(t *testing.T) {
		c := newFakeConfigClient(t, nil, newTargetConfig("new", 10))
		ds := &fakeDataServer{} // commits
		dsctx := newTestDatastore(ds)
		dsctx.Status = disconnected

		_, err := transact(t, NewTransactor(c), c, target, dsctx)
		require.NoError(t, err)
		require.Len(t, ds.calls, 1)
		assertConfigApplied(t, c, "new") // the outcome is written as usual
		assertNotConnected(t, c, "new")
	})
}

// newRecoveryTarget applies base and secondary, so both are replayed by a
// recovery, and returns the client, target and datastore for it, plus
// whether the datastore was marked recovered.
func newRecoveryTarget(t *testing.T, ds *fakeDataServer) (client.Client, *configv1.Target, *DatastoreHandle, *bool) {
	t.Helper()
	c := newFakeConfigClient(t, nil, newTargetConfig("base", 10), newTargetConfig("secondary", 20))
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	dsctx := newTestDatastore(ds)
	recovered := false
	dsctx.MarkRecovered = func(b bool) { recovered = b }
	_, err := transact(t, NewTransactor(c), c, target, dsctx)
	require.NoError(t, err)
	require.Len(t, ds.confirms, 1)
	return c, target, dsctx, &recovered
}

func assertConfigReadyReason(t *testing.T, c client.Client, name string, reason condv1.ConditionReason, msg string) {
	t.Helper()
	configReady := getTargetConfig(t, c, name).GetCondition(configv1.ConditionTypeConfigReady)
	assert.Equal(t, metav1.ConditionFalse, configReady.Status, name)
	assert.Equal(t, string(reason), configReady.Reason, name)
	assert.Contains(t, configReady.Message, msg, name)
}

// A replayed intent that is FAILED marks its Config unrecoverable with the
// intent's errors; the one aborted with it is retryable with the abort
// reason. Nothing is confirmed, the target is not recovered, and the
// recovery is not retried: the same applied configs fail again.
func TestRecoverConfigs_FailedAndAborted(t *testing.T) {
	ds := &fakeDataServer{}
	c, target, dsctx, recovered := newRecoveryTarget(t, ds)
	ds.fail = sets.New("default.base")

	_, err := NewTransactor(c).RecoverConfigs(context.Background(), target, dsctx)
	require.Error(t, err)
	var txErr *TransactionError
	require.ErrorAs(t, err, &txErr)
	assert.False(t, txErr.Recoverable, "a FAILED replay waits for a human")
	assert.Len(t, ds.confirms, 1, "a failed recovery is not confirmed")
	assert.False(t, *recovered)

	assertConfigReadyReason(t, c, "base", condv1.ConditionReasonUnrecoverable, "rejected")
	assertConfigReadyReason(t, c, "secondary", condv1.ConditionReasonFailed, "aborted, the transaction failed on default.base")
}

// A recovery where every replayed intent is ABORTED is retried: every
// Config is retryable with the reason, nothing is confirmed.
func TestRecoverConfigs_AllAborted(t *testing.T) {
	ds := &fakeDataServer{}
	c, target, dsctx, recovered := newRecoveryTarget(t, ds)
	ds.abort = "intended store write failed"

	_, err := NewTransactor(c).RecoverConfigs(context.Background(), target, dsctx)
	require.Error(t, err)
	var txErr *TransactionError
	require.ErrorAs(t, err, &txErr)
	assert.True(t, txErr.Recoverable, "an aborted recovery is retried")
	assert.Len(t, ds.confirms, 1)
	assert.False(t, *recovered)

	for _, name := range []string{"base", "secondary"} {
		assertConfigReadyReason(t, c, name, condv1.ConditionReasonFailed, "intended store write failed")
	}
}

// A recovery answer that breaks the transaction contract is a dataserver
// error for the whole recovery: every replayed Config is unrecoverable,
// nothing is confirmed and the recovery is not retried.
func TestRecoverConfigs_DataServerContractError(t *testing.T) {
	ds := &fakeDataServer{}
	c, target, dsctx, recovered := newRecoveryTarget(t, ds)
	ds.rsp = func(intents sets.Set[string]) *sdcpb.TransactionSetResponse {
		rsp := outcomeResponse(intents, nil, "")
		rsp.Intents["default.other"] = rsp.Intents["default.base"]
		return rsp
	}

	_, err := NewTransactor(c).RecoverConfigs(context.Background(), target, dsctx)
	require.Error(t, err)
	var txErr *TransactionError
	require.ErrorAs(t, err, &txErr)
	assert.False(t, txErr.Recoverable)
	assert.Contains(t, err.Error(), "intent default.other that was not sent")
	assert.Len(t, ds.confirms, 1)
	assert.False(t, *recovered)

	for _, name := range []string{"base", "secondary"} {
		assertConfigReadyReason(t, c, name, condv1.ConditionReasonUnrecoverable, "intent default.other that was not sent")
	}
}

// A replay the dataserver rejects as not connected committed nothing and is
// not an outcome of the configs: it returns ErrTargetNotConnected, writes no
// Config status, and nothing is confirmed.
func TestRecoverConfigs_TargetNotConnected(t *testing.T) {
	ds := &fakeDataServer{}
	c, target, dsctx, recovered := newRecoveryTarget(t, ds)
	before := map[string]*configv1.Config{}
	for _, name := range []string{"base", "secondary"} {
		before[name] = getTargetConfig(t, c, name)
	}
	ds.err = errDeviceNotConnected

	_, err := NewTransactor(c).RecoverConfigs(context.Background(), target, dsctx)
	require.ErrorIs(t, err, ErrTargetNotConnected)
	var txErr *TransactionError
	assert.False(t, errors.As(err, &txErr), "not a transaction failure")
	assert.Contains(t, err.Error(), "target not connected: default.dev1: not connected")
	assert.Len(t, ds.confirms, 1, "a rejected recovery is not confirmed")
	assert.False(t, *recovered)

	for name, cfg := range before {
		assert.Equal(t, cfg.Status, getTargetConfig(t, c, name).Status, "%s: status untouched", name)
	}
}

// A request-level error has no outcome per intent: every replayed Config
// is retryable with it, and the recovery's retry follows the gRPC code.
func TestRecoverConfigs_RequestLevelError(t *testing.T) {
	cases := map[string]struct {
		err         error
		recoverable bool
	}{
		"transient":        {err: status.Error(codes.Unavailable, "dataserver unreachable"), recoverable: true},
		"datastore locked": {err: status.Error(codes.Aborted, "datastore locked"), recoverable: true},
		"permanent":        {err: status.Error(codes.Unknown, "boom"), recoverable: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ds := &fakeDataServer{}
			c, target, dsctx, recovered := newRecoveryTarget(t, ds)
			ds.err = tc.err

			_, err := NewTransactor(c).RecoverConfigs(context.Background(), target, dsctx)
			require.Error(t, err)
			var txErr *TransactionError
			require.ErrorAs(t, err, &txErr)
			assert.Equal(t, tc.recoverable, txErr.Recoverable)
			assert.Len(t, ds.confirms, 1)
			assert.False(t, *recovered)

			for _, name := range []string{"base", "secondary"} {
				assertConfigReadyReason(t, c, name, condv1.ConditionReasonFailed, tc.err.Error())
			}
		})
	}
}
