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
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/henderiw/logger/log"
	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	configv1apply "github.com/sdcio/config-server/pkg/generated/applyconfiguration/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	"github.com/sdcio/config-server/pkg/reconcilers"
	"github.com/sdcio/config-server/pkg/reconcilers/ctrlconfig"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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
	// secretRefIndex indexes Configs by the Secret names their vars refer to.
	secretRefIndex = "spec.vars.secretRef.name"
	// requeueOnResolutionFailure retries a Config whose vars cannot be resolved yet.
	requeueOnResolutionFailure = 30 * time.Second
)

// errNotOwned is returned when a SensitiveConfig of the Config's name exists
// but is controlled by something else. It is never overwritten.
var errNotOwned = errors.New("SensitiveConfig exists and is not controlled by this Config")

type reconciler struct {
	client    client.Client
	apiReader client.Reader
	keyring   *keyring.KeyRing
	recorder  events.EventRecorder
}

// ── SetupWithManager ──────────────────────────────────────────────────────────

// SetupWithManager requires a keyring, indexes Configs by the Secrets they
// reference, and watches Configs (generation changes only, so the resolver's
// own status writes do not re-trigger it), owned SensitiveConfigs, keyring
// rotations and Secret metadata. Secrets themselves are read uncached, and the
// manager caches Secret metadata without kubectl's last-applied annotation (see
// ctrlconfig.CacheOptions), so the values of a Secret applied client-side do
// not end up in the cache either.
func (r *reconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, c any) (map[schema.GroupVersionKind]chan event.GenericEvent, error) {
	cfg, ok := c.(*ctrlconfig.ControllerConfig)
	if !ok {
		return nil, fmt.Errorf("cannot initialize, expecting controllerConfig, got: %s", reflect.TypeOf(c).Name())
	}
	kr, err := cfg.RequireKeyRing(crName)
	if err != nil {
		return nil, err
	}
	// source.Channel on a nil channel blocks forever instead of failing.
	rotation := cfg.KeyRotationEvents()
	if rotation == nil {
		return nil, fmt.Errorf("reconciler %q: keyring present but no rotation channel", crName)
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
	r.apiReader = mgr.GetAPIReader()
	r.recorder = mgr.GetEventRecorder(reconcilerName)

	return nil, ctrl.NewControllerManagedBy(mgr).
		Named(reconcilerName).
		For(&configv1.Config{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&configv1.SensitiveConfig{}).
		WatchesRawSource(source.Channel(rotation,
			handler.EnqueueRequestsFromMapFunc(r.allNeedingReencryption))).
		WatchesMetadata(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.mapSecretToConfigs),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
		).
		Complete(r)
}

// ── Reconcile ─────────────────────────────────────────────────────────────────

// Reconcile brings the SensitiveConfig of a Config with vars up to date, and
// removes it once the Config no longer has vars.
//
// Transient failures (API reads and writes) return an error so the request is
// retried with backoff. A Config whose vars cannot be resolved (missing
// Secret, undefined variable) is reported through ConfigResolverReady=False
// and retried after requeueOnResolutionFailure; the last good SensitiveConfig
// is kept. Configs without vars never get a resolver condition.
func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = ctrlconfig.InitContext(ctx, reconcilerName, req.NamespacedName)
	log := log.FromContext(ctx)

	cfg := &configv1.Config{}
	if err := r.client.Get(ctx, req.NamespacedName, cfg); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// The SensitiveConfig is garbage-collected through its owner reference.
	if !cfg.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, nil
	}

	existing, getErr := r.getSensitiveConfig(ctx, req.NamespacedName)

	if !cfg.Spec.HasVars() {
		if getErr != nil {
			return ctrl.Result{}, fmt.Errorf("get SensitiveConfig: %w", getErr)
		}
		return ctrl.Result{}, r.cleanup(ctx, cfg, existing)
	}
	if getErr != nil {
		return ctrl.Result{}, r.fail(ctx, cfg, "cannot get SensitiveConfig", getErr)
	}

	secrets := newSecretLoader(r.apiReader, cfg.Namespace)
	d, err := r.decide(ctx, cfg, existing, secrets)
	if err != nil {
		return ctrl.Result{}, r.fail(ctx, cfg, "cannot detect change", err)
	}
	log.Debug("change decision", "action", d.action, "config", d.why.config, "secret", d.why.secret, "keyring", d.why.keyring)

	switch d.action {
	case actionNone:
		// The content is what was resolved, but the generation may have moved:
		// a spec reverted to one that resolved (3 resolves, 4 fails, 5 is 3
		// again). The transactor only uses a SensitiveConfig resolved for the
		// Config's current generation, so record it.
		if existing.Spec.Generation != cfg.Generation {
			spec := existing.Spec
			spec.Generation = cfg.Generation
			if err := r.persist(ctx, cfg, existing, spec, reasons{config: true}); err != nil {
				return ctrl.Result{}, r.fail(ctx, cfg, "cannot save SensitiveConfig", err)
			}
		}
		return ctrl.Result{}, r.succeed(ctx, cfg)

	case actionReencrypt:
		payload, err := r.reencrypt(existing.Spec.Payload)
		if err == nil {
			spec := existing.Spec
			spec.Payload = payload
			// the content is current (see decide), so is the generation
			spec.Generation = cfg.Generation
			if err := r.persist(ctx, cfg, existing, spec, d.why); err != nil {
				return ctrl.Result{}, r.fail(ctx, cfg, "cannot save SensitiveConfig", err)
			}
			return ctrl.Result{}, r.succeed(ctx, cfg)
		}
		switch {
		case errors.Is(err, keyring.ErrUnknownKeyID):
			// Decrypt already re-read the keyring, so the key was retired.
			log.Info("payload key retired, resolving again", "keyID", existing.Spec.Payload.KeyID, "primary", r.keyring.PrimaryID())
		case errors.Is(err, keyring.ErrKeyChanged):
			// The key was replaced under the same ID; the payload cannot be decrypted.
			log.Info("payload key material replaced, resolving again", "keyID", existing.Spec.Payload.KeyID, "primary", r.keyring.PrimaryID())
		default:
			return ctrl.Result{}, r.fail(ctx, cfg, "cannot re-encrypt SensitiveConfig", err)
		}
		// Either way the payload cannot be rewrapped: rebuild it from source.
	}

	configHash, err := cfg.Spec.GetHash()
	if err != nil {
		return ctrl.Result{}, r.fail(ctx, cfg, "cannot hash config", err)
	}
	out, err := r.resolveConfig(ctx, cfg, secrets)
	if err != nil {
		if serr := r.report(ctx, cfg, "cannot resolve config", err); serr != nil {
			return ctrl.Result{}, serr
		}
		return ctrl.Result{RequeueAfter: requeueOnResolutionFailure}, nil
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
	if err := r.persist(ctx, cfg, existing, spec, d.why); err != nil {
		if errors.Is(err, errNotOwned) {
			if serr := r.report(ctx, cfg, "cannot save SensitiveConfig", err); serr != nil {
				return ctrl.Result{}, serr
			}
			return ctrl.Result{RequeueAfter: requeueOnResolutionFailure}, nil
		}
		return ctrl.Result{}, r.fail(ctx, cfg, "cannot save SensitiveConfig", err)
	}
	return ctrl.Result{}, r.succeed(ctx, cfg)
}

// getSensitiveConfig returns the SensitiveConfig named key, nil if there is
// none, or the read error.
func (r *reconciler) getSensitiveConfig(ctx context.Context, key types.NamespacedName) (*configv1.SensitiveConfig, error) {
	sc := &configv1.SensitiveConfig{}
	if err := r.client.Get(ctx, key, sc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return sc, nil
}

// cleanup handles a Config without vars: it deletes the SensitiveConfig it
// controls, if any, and removes the resolver condition. A SensitiveConfig it
// does not control is left alone.
func (r *reconciler) cleanup(ctx context.Context, cfg *configv1.Config, existing *configv1.SensitiveConfig) error {
	if existing != nil && metav1.IsControlledBy(existing, cfg) {
		if err := r.client.Delete(ctx, existing); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete SensitiveConfig: %w", err)
		}
	}
	if !cfg.Status.HasCondition(configv1.ConditionTypeConfigResolverReady) {
		return nil
	}
	// This field manager is the condition's only owner, so applying without it removes it.
	return r.client.Status().Apply(ctx,
		configv1apply.Config(cfg.Name, cfg.Namespace).WithStatus(configv1apply.ConfigStatus()),
		&client.SubResourceApplyOptions{ApplyOptions: client.ApplyOptions{FieldManager: reconcilerName}},
	)
}

// ── Persistence ───────────────────────────────────────────────────────────────

// persist is the only place a SensitiveConfig is written. It creates it with a
// controller reference to cfg, or updates the existing one in place, keeping
// finalizers and labels other controllers set. It refuses (errNotOwned) to
// update a SensitiveConfig that cfg does not control.
//
// The keyid label makes key retirement checkable with a label selector; the
// change annotations record what triggered the write.
func (r *reconciler) persist(ctx context.Context, cfg *configv1.Config, existing *configv1.SensitiveConfig, spec configv1.SensitiveConfigSpec, why reasons) error {
	labels := map[string]string{
		config.TargetNameKey:      cfg.Labels[config.TargetNameKey],
		config.EncryptionKeyIDKey: spec.Payload.KeyID,
	}
	annotations := map[string]string{
		config.AnnotationConfigChanged:  strconv.FormatBool(why.config),
		config.AnnotationSecretChanged:  strconv.FormatBool(why.secret),
		config.AnnotationKeyringChanged: strconv.FormatBool(why.keyring),
	}

	if existing == nil {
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

	if !metav1.IsControlledBy(existing, cfg) {
		return fmt.Errorf("%w: %s", errNotOwned, client.ObjectKeyFromObject(existing))
	}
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

// succeed reports ConfigResolverReady=True for the Config's generation.
func (r *reconciler) succeed(ctx context.Context, cfg *configv1.Config) error {
	return r.setResolverCondition(ctx, cfg, configv1.ConfigResolverReady(cfg.Generation))
}

// report records a failure that needs a change to the Config or its Secrets:
// a Warning event and ConfigResolverReady=False. It returns only the error of
// writing the condition, so the caller decides how to retry.
func (r *reconciler) report(ctx context.Context, cfg *configv1.Config, msg string, err error) error {
	msg = fmt.Sprintf("%s: %s", msg, err)
	log.FromContext(ctx).Warn("config resolution failed", "msg", msg)
	if r.recorder != nil {
		reconcilers.RecordEvent(r.recorder, cfg, corev1.EventTypeWarning, "ResolveFailed", msg)
	}
	return r.setResolverCondition(ctx, cfg, configv1.ConfigResolverFailed(cfg.Generation, msg))
}

// fail reports a transient failure like report, and returns the failure itself
// (joined with any error writing the condition) so the request is retried
// with backoff.
func (r *reconciler) fail(ctx context.Context, cfg *configv1.Config, msg string, err error) error {
	return errors.Join(fmt.Errorf("%s: %w", msg, err), r.report(ctx, cfg, msg, err))
}

// setResolverCondition applies only the ConfigResolverReady condition, with
// this reconciler's field manager; Ready and ConfigReady belong to other
// controllers. It skips the write when the Config already carries the same
// condition for this generation, since every write bumps lastTransitionTime.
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
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&scList.Items[i])})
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
