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

// Package configresolver resolves Configs that declare spec.vars into a
// SensitiveConfig of the same name: every ${vars.<name>} reference is replaced
// by the value from the referenced Secret, the result is encrypted with the
// keyring, and the keyless paths of the substituted leaves are recorded so the
// data-server can redact them.
//
// The reconciler is registered as "resolver" and, like every reconciler, only
// runs when ENABLE_RESOLVER is set. It needs a mounted keyring and fails setup
// without one.
package configresolver

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/henderiw/logger/log"
	pkgerrors "github.com/pkg/errors"
	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	configv1apply "github.com/sdcio/config-server/pkg/generated/applyconfiguration/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	"github.com/sdcio/config-server/pkg/reconcilers"
	"github.com/sdcio/config-server/pkg/reconcilers/ctrlconfig"
	"github.com/sdcio/config-server/pkg/reconcilers/resource"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

func init() {
	reconcilers.Register(crName, &reconciler{})
}

const (
	crName         = "resolver"
	reconcilerName = "ConfigResolverController"
	// secretRefIndex indexes Configs by the Secret names their vars refer to,
	// so a Secret event maps to the Configs that use it with one indexed List.
	secretRefIndex = "spec.vars.secretRef.name"
	// requeueOnResolutionFailure is a safety net: the Config and Secret
	// watches normally re-trigger once the missing Secret or key appears.
	requeueOnResolutionFailure = 30 * time.Second
	errGetCr                   = "cannot get cr"
	errUpdateStatus            = "cannot update status"
)

type reconciler struct {
	client    client.Client
	apiReader client.Reader
	keyring   *keyring.KeyRing
	recorder  events.EventRecorder
}

// ── SetupWithManager ──────────────────────────────────────────────────────────

func (r *reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, c any) (map[schema.GroupVersionKind]chan event.GenericEvent, error) {
	cfg, ok := c.(*ctrlconfig.ControllerConfig)
	if !ok {
		return nil, fmt.Errorf("cannot initialize, expecting controllerConfig, got: %s", reflect.TypeOf(c).Name())
	}

	// The reconciler declares its own keyring dependency; the error names it.
	kr, err := cfg.RequireKeyRing(crName)
	if err != nil {
		return nil, err
	}
	// Installed together with the keyring by SetKeyRing, but source.Channel on
	// a nil channel blocks forever instead of failing, so check.
	if cfg.KeyRotationEvents == nil {
		return nil, fmt.Errorf("reconciler %q: keyring present but KeyRotationEvents channel is nil", crName)
	}

	if err := mgr.GetFieldIndexer().IndexField(ctx, &configv1.Config{}, secretRefIndex,
		func(o client.Object) []string {
			cfg, ok := o.(*configv1.Config)
			if !ok {
				return nil
			}
			return referencedSecretNames(cfg)
		}); err != nil {
		return nil, fmt.Errorf("cannot index configs by secretRef: %w", err)
	}

	r.keyring = kr
	r.client = mgr.GetClient()
	// Secrets are read uncached: this controller should not hold every Secret
	// in the cluster in memory. The Secret watch below is metadata-only.
	r.apiReader = mgr.GetAPIReader()
	r.recorder = mgr.GetEventRecorder(reconcilerName)

	return nil, ctrl.NewControllerManagedBy(mgr).
		Named(reconcilerName).
		// Generation only: our own status writes on the Config must not
		// re-trigger a reconcile.
		For(&configv1.Config{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&configv1.SensitiveConfig{}).
		WatchesRawSource(source.Channel(cfg.KeyRotationEvents,
			handler.EnqueueRequestsFromMapFunc(r.allNeedingReencryption))).
		WatchesMetadata(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.mapSecretToConfigs),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
		).
		Complete(r)
}

// ── Reconcile ─────────────────────────────────────────────────────────────────

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = ctrlconfig.InitContext(ctx, reconcilerName, req.NamespacedName)
	log := log.FromContext(ctx)
	log.Debug("reconcile")

	cfg := &configv1.Config{}
	if err := r.client.Get(ctx, req.NamespacedName, cfg); err != nil {
		if resource.IgnoreNotFound(err) != nil {
			log.Error(errGetCr, "error", err)
			return ctrl.Result{}, pkgerrors.Wrap(resource.IgnoreNotFound(err), errGetCr)
		}
		return ctrl.Result{}, nil
	}

	// The SensitiveConfig carries a controller reference to the Config, so it
	// is garbage-collected with it. Nothing to do on deletion, and no
	// finalizer is needed. Keeping the SensitiveConfig alive until the device
	// config is removed is the consumer's job (targetconfig holds its own
	// finalizer on it once it applies resolved configs).
	if !cfg.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, nil
	}

	existingSC := &configv1.SensitiveConfig{}
	err := r.client.Get(ctx, req.NamespacedName, existingSC)
	if err != nil && resource.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, pkgerrors.Wrap(r.handleError(ctx, cfg, "cannot get SensitiveConfig", err), errGetCr)
	}
	hasExistingSC := err == nil

	// ── Config without vars: nothing to resolve ───────────────────────────────
	// It is applied as written. Clean up what an earlier version with vars
	// left behind.
	if !cfg.Spec.HasVars() {
		return ctrl.Result{}, r.cleanup(ctx, cfg, existingSC, hasExistingSC)
	}

	// ── Detect change ─────────────────────────────────────────────────────────
	change, fetched, err := r.detectChange(ctx, cfg, existingSC, hasExistingSC)
	if err != nil {
		return ctrl.Result{Requeue: true},
			pkgerrors.Wrap(r.handleError(ctx, cfg, "cannot detect change", err), errUpdateStatus)
	}
	log.Debug("change detection",
		"configChanged", change.configChanged,
		"secretChanged", change.secretChanged,
		"keyringChanged", change.keyringChanged,
	)

	if change.noChange() {
		// Still report success: an earlier failure may have been fixed by an
		// event that changed nothing we track (e.g. a retry after a transient
		// API error). handleSuccess does not write when the condition is
		// already Ready for this generation.
		return ctrl.Result{}, pkgerrors.Wrap(r.handleSuccess(ctx, cfg), errUpdateStatus)
	}

	// ── Keyring rotation only: re-encrypt, no Secret fetch ────────────────────
	if change.needsReencryptionOnly() {
		err := r.reencrypt(ctx, existingSC)
		switch {
		case err == nil:
			return ctrl.Result{}, pkgerrors.Wrap(r.handleSuccess(ctx, cfg), errUpdateStatus)

		case stderrors.Is(err, keyring.ErrUnknownKeyID):
			// Either the old key was retired, or this replica's keyring is
			// behind. Refresh before deciding, so we never re-encrypt under an
			// old primary.
			if refreshErr := r.keyring.Refresh(); refreshErr != nil {
				log.Warn("cannot refresh keyring", "err", refreshErr)
			}
			if !r.keyring.NeedsReencryption(existingSC.Spec.Payload) {
				return ctrl.Result{}, pkgerrors.Wrap(r.handleSuccess(ctx, cfg), errUpdateStatus)
			}
			// The old key is gone. The plaintext can be rebuilt from the Config
			// and its Secrets, so fall through to full resolution: retiring a
			// key early is expensive, not irreversible.
			log.Info("cannot re-encrypt with retired key, falling back to full resolution",
				"keyID", existingSC.Spec.Payload.KeyID, "primary", r.keyring.PrimaryID())

		default:
			return ctrl.Result{Requeue: true},
				pkgerrors.Wrap(r.handleError(ctx, cfg, "cannot re-encrypt SensitiveConfig", err), errUpdateStatus)
		}
	}

	// ── Full resolution ───────────────────────────────────────────────────────
	configHash, err := cfg.Spec.GetHash()
	if err != nil {
		return ctrl.Result{Requeue: true},
			pkgerrors.Wrap(r.handleError(ctx, cfg, "cannot hash config", err), errUpdateStatus)
	}

	out, err := r.resolveConfig(ctx, cfg, fetched)
	if err != nil {
		// A referenced variable is undefined or unresolved, interpolation was
		// attempted, or encryption failed. Report it and keep the last good
		// SensitiveConfig.
		if serr := r.handleError(ctx, cfg, "cannot resolve config", err); serr != nil {
			return ctrl.Result{}, pkgerrors.Wrap(serr, errUpdateStatus)
		}
		return ctrl.Result{RequeueAfter: requeueOnResolutionFailure}, nil
	}

	if err := r.save(ctx, cfg, out, configHash, change, existingSC, hasExistingSC); err != nil {
		return ctrl.Result{Requeue: true},
			pkgerrors.Wrap(r.handleError(ctx, cfg, "cannot save SensitiveConfig", err), errUpdateStatus)
	}

	return ctrl.Result{}, pkgerrors.Wrap(r.handleSuccess(ctx, cfg), errUpdateStatus)
}

// cleanup handles a Config without vars: it deletes a SensitiveConfig left by
// an earlier generation and removes the resolver condition.
func (r *reconciler) cleanup(ctx context.Context, cfg *configv1.Config, sc *configv1.SensitiveConfig, hasSC bool) error {
	if hasSC && metav1.IsControlledBy(sc, cfg) {
		if err := r.client.Delete(ctx, sc); resource.IgnoreNotFound(err) != nil {
			return pkgerrors.Wrap(err, "cannot delete SensitiveConfig")
		}
	}
	if !cfg.Status.HasCondition(configv1.ConditionTypeConfigResolverReady) {
		return nil
	}
	// An apply that omits the condition removes it, since this field manager
	// is its only owner.
	return r.client.Status().Apply(ctx,
		configv1apply.Config(cfg.Name, cfg.Namespace).WithStatus(configv1apply.ConfigStatus()),
		&client.SubResourceApplyOptions{ApplyOptions: client.ApplyOptions{FieldManager: reconcilerName}},
	)
}

// ── save ──────────────────────────────────────────────────────────────────────

// save creates or updates the SensitiveConfig with the resolution result.
func (r *reconciler) save(
	ctx context.Context,
	cfg *configv1.Config,
	out resolveOutput,
	configHash string,
	change changeResult,
	existing *configv1.SensitiveConfig,
	hasExisting bool,
) error {
	labels := map[string]string{
		config.TargetNameKey: cfg.Labels[config.TargetNameKey],
		// Which key encrypted this payload. Makes key retirement checkable:
		//   kubectl get sensitiveconfigs -A -l config.sdcio.dev/keyid=<old-id>
		keyring.LabelKeyID: out.payload.KeyID,
	}
	annotations := map[string]string{
		config.AnnotationConfigChanged:  strconv.FormatBool(change.configChanged),
		config.AnnotationSecretChanged:  strconv.FormatBool(change.secretChanged),
		config.AnnotationKeyringChanged: strconv.FormatBool(change.keyringChanged),
	}
	spec := configv1.SensitiveConfigSpec{
		Lifecycle:       cfg.Spec.Lifecycle,
		Priority:        int64(cfg.Spec.Priority),
		Revertive:       cfg.Spec.Revertive,
		Generation:      cfg.Generation,
		ConfigHash:      configHash,
		SecretKeyHashes: out.secretKeyHashes,
		Payload:         out.payload,
		SensitivePaths:  out.sensitivePaths,
	}

	if !hasExisting {
		return r.client.Create(ctx, &configv1.SensitiveConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:        cfg.Name,
				Namespace:   cfg.Namespace,
				Labels:      labels,
				Annotations: annotations,
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(cfg, configv1.SchemeGroupVersion.WithKind(configv1.ConfigKind)),
				},
			},
			Spec: spec,
		})
	}

	// Update in place: keeps resourceVersion, finalizers held by consumers,
	// and the owner reference.
	for k, v := range labels {
		metav1.SetMetaDataLabel(&existing.ObjectMeta, k, v)
	}
	for k, v := range annotations {
		metav1.SetMetaDataAnnotation(&existing.ObjectMeta, k, v)
	}
	existing.Spec = spec
	return r.client.Update(ctx, existing)
}

// ── Conditions ────────────────────────────────────────────────────────────────

func (r *reconciler) handleSuccess(ctx context.Context, cfg *configv1.Config) error {
	return r.setResolverCondition(ctx, cfg, configv1.ConfigResolverReady(cfg.Generation))
}

func (r *reconciler) handleError(ctx context.Context, cfg *configv1.Config, msg string, err error) error {
	if err != nil {
		msg = fmt.Sprintf("%s: %s", msg, err.Error())
	}
	log.FromContext(ctx).Warn("config resolution failed", "msg", msg)
	if r.recorder != nil {
		reconcilers.RecordEvent(r.recorder, cfg, corev1.EventTypeWarning, "ResolveFailed", msg)
	}
	return r.setResolverCondition(ctx, cfg, configv1.ConfigResolverFailed(cfg.Generation, msg))
}

// setResolverCondition applies only the ConfigResolverReady condition, with
// this reconciler's field manager. The Ready and ConfigReady conditions belong
// to other controllers and are left alone.
//
// It skips the write when the Config already carries the same condition for
// this generation: every write bumps lastTransitionTime, and Secret or
// SensitiveConfig events would otherwise rewrite the status each time.
func (r *reconciler) setResolverCondition(ctx context.Context, cfg *configv1.Config, cond condv1.Condition) error {
	if conditionUnchanged(cfg.GetCondition(configv1.ConditionTypeConfigResolverReady), cond) {
		return nil
	}
	return r.client.Status().Apply(ctx,
		configv1apply.Config(cfg.Name, cfg.Namespace).
			WithStatus(configv1apply.ConfigStatus().WithConditions(cond)),
		&client.SubResourceApplyOptions{ApplyOptions: client.ApplyOptions{FieldManager: reconcilerName}},
	)
}

// conditionUnchanged reports whether current already says what next says,
// ignoring lastTransitionTime.
func conditionUnchanged(current, next condv1.Condition) bool {
	return current.Type == next.Type &&
		current.Status == next.Status &&
		current.Reason == next.Reason &&
		current.Message == next.Message &&
		current.ObservedGeneration == next.ObservedGeneration
}

// ── Event mappers ─────────────────────────────────────────────────────────────

// allNeedingReencryption enqueues every Config whose SensitiveConfig payload is
// not on the current primary key. Driven by the keyring rotation channel.
func (r *reconciler) allNeedingReencryption(ctx context.Context, _ client.Object) []reconcile.Request {
	log := log.FromContext(ctx)

	scList := &configv1.SensitiveConfigList{}
	if err := r.client.List(ctx, scList); err != nil {
		log.Error("cannot list SensitiveConfigs for rotation sweep", "err", err)
		return nil
	}

	reqs := make([]reconcile.Request, 0, len(scList.Items))
	for i := range scList.Items {
		if r.keyring.NeedsReencryption(scList.Items[i].Spec.Payload) {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&scList.Items[i]),
			})
		}
	}
	log.Info("keyring rotation sweep", "primary", r.keyring.PrimaryID(), "enqueued", len(reqs))
	return reqs
}

// mapSecretToConfigs maps a Secret event to the Configs in its namespace whose
// vars refer to it, using the secretRefIndex field index.
func (r *reconciler) mapSecretToConfigs(ctx context.Context, obj client.Object) []reconcile.Request {
	cfgList := &configv1.ConfigList{}
	if err := r.client.List(ctx, cfgList,
		client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{secretRefIndex: obj.GetName()},
	); err != nil {
		log.FromContext(ctx).Error("cannot list configs for secret", "secret", client.ObjectKeyFromObject(obj), "err", err)
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(cfgList.Items))
	for i := range cfgList.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&cfgList.Items[i])})
	}
	return reqs
}
