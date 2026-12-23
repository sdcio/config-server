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

package targetconfigserver

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/henderiw/apiserver-store/pkg/storebackend"
	"github.com/henderiw/logger/log"
	"github.com/pkg/errors"
	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	configv1apply "github.com/sdcio/config-server/pkg/generated/applyconfiguration/config/v1"
	"github.com/sdcio/config-server/pkg/reconcilers"
	"github.com/sdcio/config-server/pkg/reconcilers/ctrlconfig"
	"github.com/sdcio/config-server/pkg/reconcilers/eventhandler"
	"github.com/sdcio/config-server/pkg/reconcilers/resource"
	targetmanager "github.com/sdcio/config-server/pkg/sdc/target/manager"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

func init() {
	reconcilers.Register(crName, &reconciler{})
}

const (
	crName                = "targetconfig"
	fieldmanagerfinalizer = "TargetConfigController-finalizer"
	reconcilerName        = "TargetConfigController"
	finalizer             = "targetconfig.inv.sdcio.dev/finalizer"
	// errors
	errGetCr = "cannot get cr"

	// runtimeRequeue polls the target runtime, its transitions are not watched
	runtimeRequeue = 5 * time.Second

	// While the device is not connected the reconcile requeues with a
	// per-target exponential backoff (5s, 10s, ... capped), reset once the
	// device is connected. A reconnect normally triggers through the Target
	// Ready change; the requeue is the fallback for one the Target never
	// showed, so the cap bounds how late such a reconnect is noticed.
	notConnectedRequeueBase = 5 * time.Second
	notConnectedRequeueMax  = 60 * time.Second
)

// SetupWithManager sets up the controller with the Manager.
func (r *reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, c interface{}) (map[schema.GroupVersionKind]chan event.GenericEvent, error) {
	cfg, ok := c.(*ctrlconfig.ControllerConfig)
	if !ok {
		return nil, fmt.Errorf("cannot initialize, expecting controllerConfig, got: %s", reflect.TypeOf(c).Name())
	}
	var err error
	r.discoveryClient, err = ctrlconfig.GetDiscoveryClient(mgr)
	if err != nil {
		return nil, fmt.Errorf("cannot get discoveryClient from manager")
	}

	if cfg.TargetManager == nil {
		return nil, fmt.Errorf("TargetManager is nil: set LOCAL_DATASERVER=true or disable TargetConfigServerController")
	}

	r.client = mgr.GetClient()
	r.finalizer = resource.NewAPIFinalizer(
		mgr.GetClient(),
		finalizer,
		fieldmanagerfinalizer,
		func(name, namespace string, finalizers ...string) runtime.ApplyConfiguration {
			ac := configv1apply.Target(name, namespace)
			if len(finalizers) > 0 {
				ac.WithFinalizers(finalizers...)
			}
			return ac
		},
	)
	r.targetMgr = cfg.TargetManager
	r.recorder = mgr.GetEventRecorder(reconcilerName)
	// Both are optional: without a keyring, Configs with vars are held (Pending);
	// without Snapshots the transactor writes the TargetSnapshot itself, see
	// targetmanager/desired.go.
	r.transactor = targetmanager.NewTransactor(r.client,
		targetmanager.WithKeyRing(cfg.KeyRing()),
		targetmanager.WithSnapshots(cfg.Snapshots))
	r.notConnectedBackoff = newNotConnectedBackoff()

	return nil, ctrl.NewControllerManagedBy(mgr).
		Named(reconcilerName).
		WithOptions(controller.Options{
			// Recoverable failures are returned as errors;
			// Use custom rate limiter to cap the backoff max to 60s
			// instead of the default ~1000s cap.
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](
				1*time.Second, 60*time.Second),
		}).
		For(&configv1.Target{}).
		// Config events are mapped onto the Target named in the Config's labels.
		// This controller is therefore the only one that sees a Config whose
		// Target does not exist, and must report it (sdcio/config-server#469).
		Watches(&configv1.Config{},
			&eventhandler.TargetLabelEventHandler{
				Client:         mgr.GetClient(),
				ControllerName: reconcilerName,
				EventSource:    "config-event",
			},
			builder.WithPredicates(configChanged)).
		// A Config with vars is transacted from its SensitiveConfig, which the
		// resolver writes after the Config changed: its writes trigger the
		// transaction. It carries the target label of its Config.
		Watches(&configv1.SensitiveConfig{},
			&eventhandler.TargetLabelEventHandler{
				Client:         mgr.GetClient(),
				ControllerName: reconcilerName,
				EventSource:    "sensitiveconfig-event",
			}).
		Complete(r)
}

// configChanged filters the Config watch only; Target events and requeues
// still trigger the reconcile. It passes create/delete/generic events and
// updates that change the generation (spec), the deletion timestamp (a
// deletion starting) or any label (the Target is chosen by label).
// Status-only and other metadata updates are dropped: this reconciler writes
// Config status itself, and reacting to its own writes would bypass the
// backoff of a failing transaction.
var configChanged = predicate.Or(
	predicate.GenerationChangedPredicate{},
	predicate.LabelChangedPredicate{},
	predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp())
	}},
)

type reconciler struct {
	client          client.Client
	discoveryClient *discovery.DiscoveryClient
	finalizer       *resource.APIFinalizer
	targetMgr       *targetmanager.TargetManager
	recorder        events.EventRecorder
	transactor      *targetmanager.Transactor // also writes the Config status this reconciler decides
	// notConnectedBackoff spaces the requeues per target while the device is
	// not connected, see notConnectedRequeue
	notConnectedBackoff workqueue.TypedRateLimiter[ctrl.Request]
}

func newNotConnectedBackoff() workqueue.TypedRateLimiter[ctrl.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](
		notConnectedRequeueBase, notConnectedRequeueMax)
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = ctrlconfig.InitContext(ctx, reconcilerName, req.NamespacedName)
	log := log.FromContext(ctx)
	log.Info("reconcile")

	if _, err := r.discoveryClient.ServerResourcesForGroupVersion(configv1.SchemeGroupVersion.String()); err != nil {
		log.Info("API group not available, retrying...", "groupversion", configv1.SchemeGroupVersion.String())
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	targetKey := storebackend.KeyFromNSN(req.NamespacedName)

	// The Configs of the target, listed once: every path below decides their
	// Ready on this list (the transactor writes it), and the transaction runs
	// on it. A Config that changes afterwards triggers a new reconcile.
	cfgs, err := targetmanager.ListTargetConfigs(ctx, r.client, &configv1.Target{
		ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: req.Name},
	})
	if err != nil {
		return ctrl.Result{}, errors.Wrap(err, "cannot list configs")
	}

	target := &configv1.Target{}
	if err := r.client.Get(ctx, req.NamespacedName, target); err != nil {
		if !apierrors.IsNotFound(err) {
			log.Error(errGetCr, "error", err)
			return ctrl.Result{}, errors.Wrap(err, errGetCr)
		}
		// The Target does not exist: never created, or already deleted.
		// Configs referencing it are only reconciled through this controller,
		// so they would otherwise keep an empty (or stale) status.
		// No requeue: creating the Target triggers this controller through
		// For(&Target{}), and the normal path takes over.
		r.notConnectedBackoff.Forget(req)
		return ctrl.Result{}, r.targetGone(ctx, cfgs,
			configv1.ConfigReasonTargetNotFound, fmt.Sprintf("target %s not found", req.NamespacedName))
	}

	if !target.GetDeletionTimestamp().IsZero() {
		r.resetNotConnectedBackoff(target)
		if err := r.targetGone(ctx, cfgs,
			configv1.ConfigReasonTargetDeleting, "target is being deleted",
		); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.finalizer.RemoveFinalizer(ctx, target); err != nil {
			return ctrl.Result{}, errors.Wrap(err, "cannot remove finalizer")
		}
		log.Debug("Successfully deleted resource")
		return ctrl.Result{}, nil
	}

	if err := r.finalizer.AddFinalizer(ctx, target); err != nil {
		return ctrl.Result{}, errors.Wrap(err, "cannot add finalizer")
	}

	dsctx, ok := r.targetMgr.GetDatastore(ctx, targetKey)
	return r.reconcileConfigs(ctx, target, cfgs, dsctx, ok)
}

// reconcileConfigs decides the status of the Configs of a target that exists
// and is not being deleted: the first target stage that blocks sets the
// Config Ready reason, otherwise the transaction does. dsctx and ok are what
// GetDatastore returned.
func (r *reconciler) reconcileConfigs(
	ctx context.Context,
	target *configv1.Target,
	cfgs *configv1.ConfigList,
	dsctx *targetmanager.DatastoreHandle,
	ok bool,
) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	// 1) Target Ready, owned by the target datastore controller. Its reason
	// (the blocking target pipeline stage) goes into the message.
	// No requeue: Target status changes trigger this controller (For(&Target{})).
	// A device that is not connected does not block (see Transactor.Transact).
	if !target.IsReady() && !target.IsNotConnected() {
		return ctrl.Result{}, r.transactor.UpdateConfigsReady(ctx, cfgs,
			targetmanager.NotReady(configv1.ConfigReasonTargetNotReady, target.NotReadyReason()))
	}

	// 2) runtime: Target Ready can lag the runtime (or the runtime moved on
	// since), and runtime transitions do not trigger this controller -> requeue.
	if !ok || dsctx == nil {
		msg := runtimeNotReadyMsg(dsctx)
		return ctrl.Result{RequeueAfter: runtimeRequeue}, r.transactor.UpdateConfigsReady(ctx, cfgs,
			targetmanager.NotReady(configv1.ConfigReasonTargetRuntimeNotReady, msg))
	}

	// 3) transact, also while the device is not connected: the transaction
	// writes the status of the configs, see Transactor.Transact.
	retry, err := r.transactor.Transact(ctx, target, dsctx, cfgs)
	if errors.Is(err, targetmanager.ErrTargetNotConnected) {
		// rejected, nothing committed: wait for the device. Backoff whatever
		// the runtime status says: it can lag the dataserver.
		res := r.waitForConnection(target)
		log.Info("config transaction waits for the target connection",
			"err", err, "requeueAfter", res.RequeueAfter)
		return res, nil
	}
	if err != nil {
		log.Warn("config transaction failed", "retry", retry, "err", err)
		if !retry {
			// non recoverable: the failure is reported on the Configs by the
			// transaction; retrying does not help.
			return r.notConnectedRequeue(target, dsctx), nil
		}
		// recoverable: back off and retry
		return ctrl.Result{}, err
	}
	log.Info("config transaction success", "retry", retry)

	if retry {
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, nil
	}
	return r.notConnectedRequeue(target, dsctx), nil
}

// notConnectedRequeue requeues while the runtime reports the device as not
// connected, so Ready is TargetNotConnected (see Transactor.Transact). The
// reconnect usually changes Target Ready, which triggers this controller,
// but the runtime can be ahead of the Target: a short disconnect may never
// show on the Target, and the Config writes stop once Ready no longer
// changes. Once the device is connected the backoff is reset.
func (r *reconciler) notConnectedRequeue(target *configv1.Target, dsctx *targetmanager.DatastoreHandle) ctrl.Result {
	if dsctx != nil && dsctx.Status.TargetDisconnected {
		return r.waitForConnection(target)
	}
	r.resetNotConnectedBackoff(target)
	return ctrl.Result{}
}

// waitForConnection requeues the target after the next not connected backoff.
func (r *reconciler) waitForConnection(target *configv1.Target) ctrl.Result {
	return ctrl.Result{RequeueAfter: r.notConnectedBackoff.When(notConnectedKey(target))}
}

// resetNotConnectedBackoff forgets the backoff of the target: its device is
// connected, or the target is gone.
func (r *reconciler) resetNotConnectedBackoff(target *configv1.Target) {
	r.notConnectedBackoff.Forget(notConnectedKey(target))
}

func notConnectedKey(target *configv1.Target) ctrl.Request {
	return ctrl.Request{NamespacedName: target.GetNamespacedName()}
}

// targetGone handles the Configs of a Target that is not found or being
// deleted. No transaction will run for them anymore, so deleting Configs are
// released without one, whatever their deletion policy: a deletion must not
// wait on a Target that is gone (sdcio/config-server#529). The other Configs
// are not ready with the reason. A failure is returned, so the request is
// retried with backoff.
//
// While the Target is only not ready, deleting Configs wait: the next
// transaction removes their intent from the device.
func (r *reconciler) targetGone(ctx context.Context, cfgs *configv1.ConfigList, reason condv1.ConditionReason, msg string) error {
	if err := r.transactor.ReleaseDeletingConfigs(ctx, cfgs); err != nil {
		return errors.Wrap(err, "cannot release deleting configs")
	}
	return r.transactor.UpdateConfigsReady(ctx, cfgs, targetmanager.NotReady(reason, msg))
}

// runtimeNotReadyMsg explains why GetDatastore refused the handle.
func runtimeNotReadyMsg(dsctx *targetmanager.DatastoreHandle) string {
	if dsctx == nil {
		return "target runtime not ready"
	}
	st := dsctx.Status
	if st.Phase == targetmanager.PhaseRunning && st.DSReady && st.DSStoreReady {
		// all the runtime gates pass: GetDatastore had no dataserver client
		return "target runtime not ready: dataserver client unavailable"
	}
	msg := fmt.Sprintf("target runtime not ready: phase=%s dsReady=%t dsStoreReady=%t recovered=%t",
		st.Phase, st.DSReady, st.DSStoreReady, st.Recovered)
	if st.LastError != "" {
		msg += ": " + st.LastError
	}
	return msg
}
