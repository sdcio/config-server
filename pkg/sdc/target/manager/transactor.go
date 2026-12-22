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
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/henderiw/apiserver-store/pkg/storebackend"
	"github.com/henderiw/logger/log"
	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	configv1apply "github.com/sdcio/config-server/pkg/generated/applyconfiguration/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	"github.com/sdcio/config-server/pkg/reconcilers/resource"
	"github.com/sdcio/config-server/pkg/sdc/configsnapshot"
	dsclient "github.com/sdcio/config-server/pkg/sdc/dataserver/client"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"google.golang.org/protobuf/encoding/prototext"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	reconcilerName = "ConfigController"
	finalizer      = "config.config.sdcio.dev/finalizer"
	// finalizerFieldManager owns the Config finalizer (SSA, like the
	// TargetConfigController-finalizer on the Target)
	finalizerFieldManager = "transactor-finalizer"
	// deletingPrefix marks the failure message of a deleting Config
	deletingPrefix = "deleting: "
)

type Transactor struct {
	client client.Client // k8s client
	// finalizer holds the Config while the dataserver has its intent
	finalizer *resource.APIFinalizer
	// status writes every Config status field, see configstatus.go
	status *configStatus
	// keyring reads SensitiveConfigs and encrypts the TargetSnapshot entries;
	// nil when no keyring is mounted, see desired.go
	keyring *keyring.KeyRing
	// snapshots is the store of the config snapshot service, which then writes
	// the TargetSnapshot; nil when the service is not enabled
	snapshots *configsnapshot.Store
	// failed is, per Config with vars that failed unrecoverably, the
	// fingerprint of what failed, see retryUnrecoverable
	mu     sync.Mutex
	failed map[string]string
}

func NewTransactor(c client.Client, opts ...TransactorOption) *Transactor {
	t := &Transactor{
		client: c,
		finalizer: resource.NewAPIFinalizer(c, finalizer, finalizerFieldManager,
			func(name, namespace string, finalizers ...string) runtime.ApplyConfiguration {
				ac := configv1apply.Config(name, namespace)
				if len(finalizers) > 0 {
					ac.WithFinalizers(finalizers...)
				}
				return ac
			},
		),
		status: newConfigStatus(c),
		failed: map[string]string{},
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// RecoverConfigs replays what was last applied for the Configs of the target
// into the datastore and writes the recovery outcome on them. It runs on the
// target runtime, when the datastore needs recovery, so it lists the Configs
// itself: once, for both the replay and the status.
//
// What is replayed is the TargetSnapshot and nothing else (see desired.go):
// a Config without an entry is transacted once the target is recovered. With
// the config snapshot service, a snapshot with entries that cannot be opened is
// returned as an error before anything is sent.
func (r *Transactor) RecoverConfigs(ctx context.Context, target *configv1.Target, dsctx *DatastoreHandle) (*string, error) {
	log := log.FromContext(ctx)
	log.Debug("RecoverConfigs")
	cfgs, err := ListTargetConfigs(ctx, r.client, target)
	if err != nil {
		return nil, err
	}

	// the replay uses the internal type; a copy, as the conversion shares
	// memory with cfgs
	configList := &config.ConfigList{}
	if err := configv1.Convert_v1_ConfigList_To_config_ConfigList(cfgs.DeepCopy(), configList, nil); err != nil {
		return nil, err
	}
	// what was last applied: the snapshot, brought up to date (applied
	// Configs without an entry are adopted) and saved first, so what is
	// replayed is what is recorded
	state, err := r.loadDesired(ctx, target, cfgs, configList.Items)
	if err != nil {
		return nil, err
	}
	if r.snapshots != nil {
		if err := r.adoptApplied(ctx, state, configList.Items); err != nil {
			return nil, err
		}
	}
	if err := r.saveSnapshot(ctx, target, state, schemaIfNew(state, dsctx)); err != nil {
		return nil, err
	}
	configs := []*config.Config{}
	intents := []*sdcpb.TransactionIntent{}
	replayed := sets.New[string]()
	for i := range configList.Items {
		cfg := &configList.Items[i]
		intent, ok := r.replayIntent(ctx, state, cfg)
		if !ok {
			continue
		}
		configs = append(configs, cfg)
		intents = append(intents, intent)
		replayed.Insert(config.GetGVKNSN(cfg))
	}

	log.Info("recovering target config", "count", len(configs))
	targetKey := storebackend.KeyFromNSN(target.GetNamespacedName())
	withdraw := r.announce(target, state.entries, dsctx.Schema)
	msg, results, err := r.recoverIntents(ctx, dsctx, targetKey, configs, intents)
	withdraw()
	if errors.Is(err, ErrTargetNotConnected) {
		// nothing was committed: the configs keep their last outcome
		return nil, err
	}
	if err != nil {
		// a config shows its intent's outcome, or the error when there is none
		msg = err.Error()
		if serr := r.setRecoveredConfigs(ctx, cfgs, replayed, func(cfg *configv1.Config) condv1.Condition {
			if result, ok := results[config.GetGVKNSN(cfg)]; ok {
				return result.configReady
			}
			return configv1.ConfigFailed(cfg.GetGeneration(), msg)
		}); serr != nil {
			return ptr.To("recovery failed, and failed to update config status"), serr
		}

		return &msg, err
	}
	dsctx.MarkRecovered(true)
	log.Debug("recovered configs", "count", len(configs))

	// the target is back under sdc management: the replayed configs are
	// applied again, so their lastAppliedTime moves (sdcio/config-server#556)
	if err := errors.Join(
		r.setRecoveredApplied(ctx, cfgs, replayed, metav1.Now()),
		r.setRecoveredConfigs(ctx, cfgs, replayed, func(cfg *configv1.Config) condv1.Condition {
			return configv1.ConfigReady(cfg.GetGeneration(), "target recovered")
		}),
	); err != nil {
		// recovery succeeded but we failed to patch status -> surface it
		return ptr.To("recovered, but failed to update config status"), err
	}
	return nil, nil
}

// recoverIntents replays intents, one per config of configs, into the
// datastore and confirms the replay only when the dataserver commits it. It returns
// the warnings, or a TransactionError that is recoverable for a transient
// request-level error and for a replay in which every intent is ABORTED: a
// FAILED intent fails again on every replay of the same applied config.
// When the dataserver reported outcomes, the result per config is its own:
// FAILED is unrecoverable, ABORTED is retryable. A replay rejected as not
// connected returns ErrTargetNotConnected and no result: nothing was
// committed.
func (r *Transactor) recoverIntents(
	ctx context.Context,
	dsctx *DatastoreHandle,
	key storebackend.Key,
	configs []*config.Config,
	intents []*sdcpb.TransactionIntent,
) (string, map[string]txResult, error) {
	log := log.FromContext(ctx).With("target", key.String())

	if len(configs) == 0 {
		return "", nil, nil
	}

	byName := make(map[string]*config.Config, len(configs))
	for _, cfg := range configs {
		byName[config.GetGVKNSN(cfg)] = cfg
	}

	log.Debug("device intent recovery")

	req := &sdcpb.TransactionSetRequest{
		TransactionId: "recovery",
		DatastoreName: key.String(),
		DryRun:        false,
		Timeout:       ptr.To(int32(120)),
		Intents:       intents,
	}
	rsp, err := dsctx.Client.TransactionSet(ctx, req)
	if err == nil {
		log.Debug("recovery response", "rsp", prototext.Format(rsp))
	}
	res := dsclient.ClassifyTransactionResult(rsp, err, sets.KeySet(byName))
	switch res.Kind {
	case dsclient.TransactionNotConnected:
		log.Info("recovery needs the device, target not connected", "err", res.Err)
		return "", nil, targetNotConnectedError(res.Details)
	case dsclient.TransactionRequestError:
		return "", nil, requestError(res.Err, res.Retryable)
	case dsclient.TransactionContractBroken:
		log.Error("recovery dataserver error", "err", res.Err)
		return "", failAll(ctx, byName, nil, res.Err, false), NewTransactionError(res.Err, false)
	case dsclient.TransactionFailed:
		results, _, err := failedOutcomes(ctx, res.Intents, byName, nil)
		recoverable := true
		for _, intent := range res.Intents {
			if intent.Status == sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_FAILED {
				recoverable = false
			}
		}
		log.Warn("recovery failed", "recoverable", recoverable, "err", err)
		return "", results, NewTransactionError(err, recoverable)
	case dsclient.TransactionCommitted:
		if _, err := dsctx.Client.TransactionConfirm(ctx, &sdcpb.TransactionConfirmRequest{
			DatastoreName: req.DatastoreName,
			TransactionId: req.TransactionId,
		}); err != nil {
			return "", nil, err
		}
		return transactionWarnings(res), nil, nil
	default:
		return "", nil, fmt.Errorf("unhandled transaction result %s", res.Kind)
	}
}

// Transact applies the changed configs of the target and writes their
// status: the outcome (ConfigReady, applied config) of the configs it
// transacted, then Ready of every config. cfgs are the Configs of the
// target as the caller listed them.
//
// The device connection does not gate the transaction. The dataserver
// decides per transaction, not per config: it commits a transaction that
// needs no device change (e.g. orphan deletes no other intent overlaps, or
// configs sent unchanged) and rejects the whole transaction as not
// connected as soon as one of its intents needs the device. So an orphan
// delete sent together with a changed config waits for the device, like
// that config. A rejection returns ErrTargetNotConnected with retry false:
// nothing was committed, so no outcome is written.
//
// Ready: while the device is not connected (the dataserver rejected the
// transaction, or the runtime reports it), every config is not ready with
// ConfigReasonTargetNotConnected, whatever the outcome; the caller requeues
// so a reconnect is noticed. Otherwise Ready follows the outcome: the one
// just written, or the last one as listed.
//
// With the config snapshot service, a TargetSnapshot with entries that cannot
// be opened blocks every config of the target: nothing is sent, and every config
// is not ready with ConfigReasonSnapshotUnreadable until the key is back or the
// snapshot is deleted.
func (r *Transactor) Transact(
	ctx context.Context,
	target *configv1.Target,
	dsctx *DatastoreHandle,
	cfgs *configv1.ConfigList,
) (bool, error) {
	results, retry, err := r.transact(ctx, target, dsctx, cfgs)
	if errors.Is(err, ErrTargetNotConnected) {
		// nothing was committed: no outcome, ConfigReady is kept
		if serr := r.UpdateConfigsReady(ctx, cfgs, notConnected(err.Error())); serr != nil {
			return true, errors.Join(err, serr)
		}
		return false, err
	}
	if errors.Is(err, configsnapshot.ErrUnreadable) {
		// nothing was sent: no outcome, ConfigReady is kept. Recovery needs the
		// snapshot too: back in recovery, the Target shows the same error until
		// the snapshot is readable again.
		if dsctx.MarkRecovered != nil {
			dsctx.MarkRecovered(false)
		}
		return true, errors.Join(err, r.UpdateConfigsReady(ctx, cfgs,
			NotReady(configv1.ConfigReasonSnapshotUnreadable, err.Error())))
	}
	outcomes, serr := r.writeStatus(ctx, cfgs, results)
	ready := readyFromOutcomes(outcomes)
	if dsctx.Status.TargetDisconnected {
		// committed without the device, or nothing to transact: the outcome
		// is written, Ready shows that the device is not connected
		ready = notConnected(dsctx.Status.NotConnectedMsg())
	}
	serr = errors.Join(serr, r.UpdateConfigsReady(ctx, cfgs, ready))
	if serr != nil {
		return true, errors.Join(err, serr)
	}
	return retry, err
}

// transact returns the outcome per config.
func (r *Transactor) transact(
	ctx context.Context,
	target *configv1.Target,
	dsctx *DatastoreHandle,
	cfgs *configv1.ConfigList,
) (map[string]txResult, bool, error) {
	log := log.FromContext(ctx)
	log.Debug("Transact")

	// the classification and the intents use the internal type; a copy, as
	// the conversion shares memory with cfgs
	configList := &config.ConfigList{}
	if err := configv1.Convert_v1_ConfigList_To_config_ConfigList(cfgs.DeepCopy(), configList, nil); err != nil {
		return nil, true, err
	}

	// reapply deviations for each config snippet
	// This ensure the deviations are applied
	for _, cfg := range configList.Items {
		if _, err := r.applyDeviation(ctx, &cfg); err != nil {
			return nil, true, err
		}
	}

	// what every config asks for: its spec, or its SensitiveConfig. A config
	// whose SensitiveConfig is not there yet is held: not part of the
	// transaction, ConfigReady=Pending.
	state, err := r.loadDesired(ctx, target, cfgs, configList.Items)
	if err != nil {
		return nil, true, err
	}
	if len(state.held) > 0 {
		log.Info("configs held, waiting for their resolved config", "configs", mapKeys(state.held))
		kept := configList.Items[:0]
		for _, cfg := range configList.Items {
			if _, held := state.held[config.GetGVKNSN(&cfg)]; !held {
				kept = append(kept, cfg)
			}
		}
		configList.Items = kept
	}
	// withHeld notes the outcomes (see retryUnrecoverable) and adds the held
	// configs to them
	withHeld := func(results map[string]txResult) map[string]txResult {
		r.noteOutcomes(state, results)
		if len(state.held) == 0 {
			return results
		}
		if results == nil {
			results = make(map[string]txResult, len(state.held))
		}
		for key, cond := range state.held {
			results[key] = txResult{configReady: cond}
		}
		return results
	}

	// determine change
	changed := func(cfg *config.Config) bool { return state.changed(cfg) }
	retry := func(cfg *config.Config) bool { return r.retryUnrecoverable(state, cfg) }
	configsToUpdate, configsToDelete := getConfigsToTransact(ctx, configList, changed, retry)

	if len(configsToUpdate) == 0 && len(configsToDelete) == 0 {
		log.Info("Transact skip, nothing to update")
		// the snapshot is still brought up to date: adopted entries, entries
		// that could not be opened, a rotated key
		if err := r.saveSnapshot(ctx, target, state, schemaIfNew(state, dsctx)); err != nil {
			return withHeld(nil), true, err
		}
		return withHeld(nil), false, nil
	}

	// before the dataserver has the intent: without the finalizer, a delete
	// would remove the Config without removing its intent
	for i := range cfgs.Items {
		if _, ok := configsToUpdate[config.GetGVKNSN(&cfgs.Items[i])]; !ok {
			continue
		}
		if err := r.finalizer.AddFinalizer(ctx, &cfgs.Items[i]); err != nil {
			return nil, true, err
		}
	}

	targetKey := storebackend.KeyFromNSN(target.GetNamespacedName())

	uuid := uuid.New()

	entries, err := r.sentEntries(state, configsToUpdate)
	if err != nil {
		return nil, true, err
	}

	// deleting configs are sent as delete intents with their deletion policy
	// (Orphan); the dataserver decides what an orphan delete does on the device
	withdraw := r.announce(target, entries, dsctx.Schema)
	rsp, err := r.setIntents(
		ctx,
		dsctx,
		targetKey,
		uuid.String(),
		configsToUpdate,
		configsToDelete,
		state,
		false)
	withdraw()
	if err == nil {
		for _, w := range rsp.GetWarnings() {
			log.Warn("transaction warning", "warning", w)
		}
	}
	res := dsclient.ClassifyTransactionResult(rsp, err, sets.KeySet(configsToUpdate).Union(sets.KeySet(configsToDelete)))
	switch res.Kind {
	case dsclient.TransactionNotConnected:
		// rejected as not connected (see Transact): not an outcome of the
		// configs, so it bypasses failAll, which would fail them (deletes
		// unrecoverably)
		log.Info("transaction needs the device, target not connected", "err", res.Err)
		return nil, false, targetNotConnectedError(res.Details)
	case dsclient.TransactionRequestError:
		// nothing attempted: a request-level error, or an unbuildable intent
		err := fmt.Errorf("transaction error: %w", res.Err)
		log.Warn("transaction failed", "recoverable", res.Retryable, "err", err)
		results := failAll(ctx, configsToUpdate, configsToDelete, err, res.Retryable)
		retry, err := deleteRetry(configsToDelete, res.Retryable, err)
		return withHeld(results), retry, err
	case dsclient.TransactionContractBroken:
		log.Error("transact dataserver error", "err", res.Err)
		results := failAll(ctx, configsToUpdate, configsToDelete, res.Err, false)
		retry, err := deleteRetry(configsToDelete, false, res.Err)
		return withHeld(results), retry, err
	case dsclient.TransactionFailed:
		results, retry, err := failedOutcomes(ctx, res.Intents, configsToUpdate, configsToDelete)
		log.Warn("transaction failed", "retry", retry, "err", err)
		retry, err = deleteRetry(configsToDelete, retry, err)
		return withHeld(results), retry, err
	case dsclient.TransactionCommitted:
	default:
		return nil, true, fmt.Errorf("unhandled transaction result %s", res.Kind)
	}
	log.Debug("transaction response", "rsp", prototext.Format(rsp))
	// committed: nothing is ready or released before the confirm
	if _, err := dsctx.Client.TransactionConfirm(ctx, &sdcpb.TransactionConfirmRequest{
		DatastoreName: dsctx.DatastoreName,
		TransactionId: uuid.String(),
	}); err != nil {
		return nil, true, err
	}
	now := metav1.Now()
	results := make(map[string]txResult, len(configsToUpdate))
	for key, cfg := range configsToUpdate {
		applied := &configv1.ConfigSpec{}
		if err := configv1.Convert_config_ConfigSpec_To_v1_ConfigSpec(&cfg.Spec, applied, nil); err != nil {
			return results, false, err
		}
		// a config sent unchanged with the others keeps its applied time.
		// New content is what changed against the snapshot, or what the
		// status does not show as applied yet: a status write that failed
		// after the snapshot was written.
		lastApplied := cfg.Status.LastAppliedTime
		if changed(cfg) || hasNewContent(ctx, cfg) {
			lastApplied = &now
		}
		results[key] = txResult{
			configReady: configv1.ConfigReady(cfg.GetGeneration(), intentWarnings(res.Intents[key])),
			applied:     applied,
			schema:      dsctx.Schema,
			lastApplied: lastApplied,
		}
	}

	// what was applied, for change detection and recovery. Before the
	// release: a failure is retried, and the retry sends the configs again.
	if err := r.recordApplied(ctx, target, state, configsToUpdate, configsToDelete, dsctx.Schema); err != nil {
		return withHeld(results), true, err
	}

	if err := r.releaseConfigs(ctx, cfgs, sets.KeySet(configsToDelete)); err != nil {
		return withHeld(results), true, err
	}
	r.forgetFailures(sets.KeySet(configsToDelete))

	return withHeld(results), false, nil
}

// retryUnrecoverable reports whether a Config with vars that failed
// unrecoverably is sent again although its generation did not change: what it
// asks for now is not what failed, i.e. a Secret it uses was corrected. Only
// the fingerprint is kept, in memory: after a restart such a Config is
// retried once, and its failure is noted again.
func (r *Transactor) retryUnrecoverable(state *desiredState, cfg *config.Config) bool {
	d, ok := state.byKey[config.GetGVKNSN(cfg)]
	if !ok || d.resolved == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	failed, seen := r.failed[config.GetGVKNSN(cfg)]
	return !seen || failed != d.plainHash
}

// noteOutcomes keeps, for retryUnrecoverable, the fingerprint of every Config
// with vars that failed unrecoverably, and forgets it once one is ready.
func (r *Transactor) noteOutcomes(state *desiredState, results map[string]txResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, res := range results {
		d, ok := state.byKey[key]
		if !ok || d.resolved == nil {
			continue
		}
		switch {
		case res.configReady.Reason == string(condv1.ConditionReasonUnrecoverable):
			r.failed[key] = d.plainHash
		case res.configReady.Status == metav1.ConditionTrue:
			delete(r.failed, key)
		}
	}
}

// forgetFailures drops what noteOutcomes kept for the released configs.
func (r *Transactor) forgetFailures(keys sets.Set[string]) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range keys {
		delete(r.failed, key)
	}
}

// ReleaseDeletingConfigs lets every deleting Config of the target go,
// without a transaction and whatever its deletion policy. It is used when no
// transaction will run anymore (the target is not found or being deleted),
// so a deletion does not wait on a target that is gone
// (sdcio/config-server#529). What the released Configs left on a device
// that comes back is reported as a target deviation.
func (r *Transactor) ReleaseDeletingConfigs(ctx context.Context, cfgs *configv1.ConfigList) error {
	deleting := sets.New[string]()
	for i := range cfgs.Items {
		if cfgs.Items[i].GetDeletionTimestamp() != nil {
			deleting.Insert(config.GetGVKNSN(&cfgs.Items[i]))
		}
	}
	if deleting.Len() == 0 {
		return nil
	}
	log.FromContext(ctx).Info("releasing deleting configs without transaction",
		"configs", sets.List(deleting))
	return r.releaseConfigs(ctx, cfgs, deleting)
}

// releaseConfigs lets the listed configs with a key in keys go: it deletes
// their deviation, while the finalizer still holds the Config so a failure
// is retried, then removes the finalizer so the apiserver can remove them.
func (r *Transactor) releaseConfigs(ctx context.Context, cfgs *configv1.ConfigList, keys sets.Set[string]) error {
	for i := range cfgs.Items {
		cfg := &cfgs.Items[i]
		if !keys.Has(config.GetGVKNSN(cfg)) {
			continue
		}
		if err := r.deleteDeviation(ctx, cfg); err != nil {
			return err
		}
		if err := r.finalizer.RemoveFinalizer(ctx, cfg); resource.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func (r *Transactor) setIntents(
	ctx context.Context,
	dsctx *DatastoreHandle,
	targetKey storebackend.Key,
	transactionID string,
	configsToUpdate, configsToDelete map[string]*config.Config,
	state *desiredState,
	dryRun bool,
) (*sdcpb.TransactionSetResponse, error) {
	log := log.FromContext(ctx).With("target", targetKey.String(), "transactionID", transactionID)

	configsToUpdateSet := sets.New[string]()
	configsToDeleteSet := sets.New[string]()

	intents := make([]*sdcpb.TransactionIntent, 0)

	for key, cfg := range configsToUpdate {
		configsToUpdateSet.Insert(key)
		d, ok := state.byKey[key]
		if !ok {
			return nil, fmt.Errorf("config %s: no desired state", key)
		}
		log.Info("Transaction intent update", "config", key, "revertive", cfg.IsRevertive(),
			"resolved", d.resolved != nil, "sensitivePaths", len(d.sensitivePaths))
		intent, err := config.BuildIntent(config.IntentApply, d.intentSource(cfg))
		if err != nil {
			log.Error("Transaction intent update config", "error", err)
			return nil, err
		}
		intents = append(intents, intent)
	}
	for key, cfg := range configsToDelete {
		configsToDeleteSet.Insert(key)
		log.Info("Transaction intent delete", "config", key, "revertive", cfg.IsRevertive())
		intent, err := config.BuildIntent(config.IntentDelete, config.SpecIntentSource(cfg))
		if err != nil {
			return nil, err
		}
		intents = append(intents, intent)
	}

	log.Info("Transaction",
		"configsToUpdate total", len(configsToUpdate),
		"configsToUpdate names", configsToUpdateSet.UnsortedList(),
		"configsToDelete total", len(configsToDelete),
		"configsToDelete names", configsToDeleteSet.UnsortedList(),
	)

	rsp, err := dsctx.Client.TransactionSet(ctx, &sdcpb.TransactionSetRequest{
		TransactionId: transactionID,
		DatastoreName: targetKey.String(),
		DryRun:        dryRun,
		Timeout:       ptr.To(int32(60)),
		Intents:       intents,
	})
	if rsp != nil {
		log.Debug("Transaction rsp", "rsp", prototext.Format(rsp))
	}
	return rsp, err
}

func (r *Transactor) deleteDeviation(ctx context.Context, cfg *configv1.Config) error {
	deviation := &configv1.Deviation{}
	deviation.Name = configv1.DeviationName(configv1.DeviationType_CONFIG, cfg.Name)
	deviation.Namespace = cfg.Namespace
	if err := r.client.Delete(ctx, deviation); err != nil {
		if resource.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func (r *Transactor) applyDeviation(ctx context.Context, config *config.Config) (configv1.Deviation, error) {
	key := types.NamespacedName{
		Name:      configv1.DeviationName(configv1.DeviationType_CONFIG, config.Name),
		Namespace: config.Namespace,
	}

	deviation := &configv1.Deviation{}
	if err := r.client.Get(ctx, key, deviation); err != nil {
		if resource.IgnoreNotFound(err) != nil {
			return configv1.Deviation{}, err
		}
		// Not found: create new deviation
		newDeviation := configv1.BuildDeviation(metav1.ObjectMeta{
			Name:            configv1.DeviationName(configv1.DeviationType_CONFIG, config.Name),
			Namespace:       config.Namespace,
			OwnerReferences: []metav1.OwnerReference{config.GetOwnerReference()},
			Labels:          config.Labels,
		}, &configv1.DeviationSpec{
			DeviationType: ptr.To(configv1.DeviationType_CONFIG),
		}, nil)

		if err := r.client.Create(ctx, newDeviation); err != nil {
			return configv1.Deviation{}, err
		}
		return *newDeviation, nil
	}
	return *deviation, nil
}

// getConfigsToTransact classifies the configs; changed reports whether a
// config asks for something other than what was last applied, retry whether
// an unrecoverable config is sent again although its generation did not
// change (see retryUnrecoverable).
//
// A config whose ConfigReady is not true for its current generation is sent
// again even when it did not change: e.g. the snapshot was written after the
// transaction but the status write failed, so only the status is behind.
func getConfigsToTransact(
	ctx context.Context,
	configList *config.ConfigList,
	changed func(cfg *config.Config) bool,
	retry func(cfg *config.Config) bool,
) (
	map[string]*config.Config,
	map[string]*config.Config,
) {
	log := log.FromContext(ctx)

	configsToUpdate := make(map[string]*config.Config)
	configsToDelete := make(map[string]*config.Config)
	nonRecoverable := make(map[string]*config.Config)
	configsNoChnge := make(map[string]*config.Config)

	// Classify configs: update / delete / non-recoverable / noop
	for i := range configList.Items {
		cfg := configList.Items[i].DeepCopy()
		key := config.GetGVKNSN(cfg)

		switch {
		// The delete intent does not depend on the spec, so the outcome of
		// the last apply (e.g. unrecoverable) must not hold a deletion back.
		case cfg.GetDeletionTimestamp() != nil:
			configsToDelete[key] = cfg

		case !cfg.IsRecoverable(ctx) && !retry(cfg):
			nonRecoverable[key] = cfg

		case !cfg.IsConfigConditionReady(), !readyForGeneration(cfg):
			configsToUpdate[key] = cfg

		case !changed(cfg):
			configsNoChnge[key] = cfg
			continue

		default:
			configsToUpdate[key] = cfg
		}
	}

	log.Debug("getConfigsAndDeviationsToTransact classification start",
		"configsToUpdate", mapKeys(configsToUpdate),
		"configsToDelete", mapKeys(configsToDelete),
		"nonRecoverable", mapKeys(nonRecoverable),
		"configsNoChange", mapKeys(configsNoChnge),
	)

	// --- 5) If we have changes, retry non-recoverables + add configs that did not change

	if len(configsToUpdate) > 0 || len(configsToDelete) > 0 {
		for key, cfg := range nonRecoverable {
			if cfg.GetDeletionTimestamp() != nil {
				configsToDelete[key] = cfg
			} else {
				configsToUpdate[key] = cfg
			}
		}
		for key, cfg := range configsNoChnge {
			if cfg.GetDeletionTimestamp() != nil {
				configsToDelete[key] = cfg
			} else {
				configsToUpdate[key] = cfg
			}
		}
	}

	log.Debug("getConfigsAndDeviationsToTransact classification after change",
		"configsToUpdate", mapKeys(configsToUpdate),
		"configsToDelete", mapKeys(configsToDelete),
		"nonRecoverable", mapKeys(nonRecoverable),
	)

	return configsToUpdate, configsToDelete
}

// schemaIfNew is the schema a snapshot is created with outside a
// transaction: the datastore's. An existing snapshot keeps its own.
func schemaIfNew(state *desiredState, dsctx *DatastoreHandle) *configv1.ConfigStatusLastKnownGoodSchema {
	if state.snapshot != nil || dsctx == nil {
		return nil
	}
	return dsctx.Schema
}

// readyForGeneration reports whether ConfigReady was written for the current
// generation. A condition without an observed generation (written before it
// was recorded) counts as current, so an upgrade does not resend every config.
func readyForGeneration(cfg *config.Config) bool {
	c := cfg.GetCondition(config.ConditionTypeConfigReady)
	return c.ObservedGeneration == 0 || c.ObservedGeneration == cfg.GetGeneration()
}

// hasNewContent reports whether the spec of cfg differs from its
// appliedConfig: never applied, or a different shasum. It is not change
// detection (that is the snapshot, see desiredState.changed): it decides
// whether a Config can be adopted into the snapshot and whether its
// lastAppliedTime moves.
func hasNewContent(ctx context.Context, cfg *config.Config) bool {
	return cfg.Status.AppliedConfig == nil ||
		cfg.Spec.GetShaSum(ctx) != cfg.Status.AppliedConfig.GetShaSum(ctx)
}

func mapKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// failAll gives every transacted config the same failure: the transaction
// has no outcome per intent.
func failAll(ctx context.Context, configsToUpdate, configsToDelete map[string]*config.Config, err error, recoverable bool) map[string]txResult {
	results := make(map[string]txResult, len(configsToUpdate)+len(configsToDelete))
	for _, cfgs := range []map[string]*config.Config{configsToUpdate, configsToDelete} {
		for key, cfg := range cfgs {
			results[key] = failedResult(ctx, cfg, "", err, recoverable)
		}
	}
	return results
}

// failedOutcomes gives every config of a failed transaction its intent's
// outcome: FAILED is unrecoverable, ABORTED is recoverable. It retries only
// when every intent was aborted: a FAILED intent is re-sent with the retried
// ones (getConfigsToTransact bundles non-recoverables with any change) and
// fails them again, so the retry waits for its spec change.
func failedOutcomes(ctx context.Context, intents map[string]dsclient.IntentOutcome, configsToUpdate, configsToDelete map[string]*config.Config) (map[string]txResult, bool, error) {
	var failed, aborted []string
	for _, cfgs := range []map[string]*config.Config{configsToUpdate, configsToDelete} {
		for key := range cfgs {
			if intents[key].Status == sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_ABORTED {
				aborted = append(aborted, key)
			} else {
				failed = append(failed, key)
			}
		}
	}
	slices.Sort(failed)
	slices.Sort(aborted)

	results := make(map[string]txResult, len(configsToUpdate)+len(configsToDelete))
	for _, cfgs := range []map[string]*config.Config{configsToUpdate, configsToDelete} {
		for key, cfg := range cfgs {
			intent := intents[key]
			isAborted := intent.Status == sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_ABORTED
			results[key] = failedResult(ctx, cfg, intentWarnings(intent), intentError(intent, failed), isAborted)
		}
	}
	retry := len(aborted) > 0 && len(failed) == 0
	return results, retry, fmt.Errorf("transaction failed: failed %v, aborted %v", failed, aborted)
}

// intentError joins the errors of a failed or aborted intent. An intent the
// dataserver reports without errors gets its outcome as the error, so its
// Config never shows an empty failure; failed names the FAILED intents of
// the transaction, the likely cause of an abort.
func intentError(intent dsclient.IntentOutcome, failed []string) error {
	var errs error
	for _, intentError := range intent.Errors {
		errs = errors.Join(errs, errors.New(intentError))
	}
	switch {
	case errs != nil:
		return errs
	case intent.Status != sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_ABORTED:
		return errors.New("intent failed, no reason reported")
	case len(failed) > 0:
		return fmt.Errorf("intent aborted, the transaction failed on %s", strings.Join(failed, ", "))
	default:
		return errors.New("intent aborted, no reason reported")
	}
}

// intentWarnings is the message part for the warnings of intent.
func intentWarnings(intent dsclient.IntentOutcome) string {
	return strings.Join(collectWarnings(intent.Warnings), "; ")
}

// deleteRetry keeps a failed transaction that carries deletes retrying with
// backoff. An update is retried when its spec changes, but a deleting Config
// has no such trigger: without a requeue it waits, finalizer and all, on an
// unrelated event. E.g. a device timeout (errTimeoutError, reported as
// codes.Unknown, so non recoverable) left a deleting child Config, and its
// ConfigSet, stuck until another config on the target changed.
func deleteRetry(configsToDelete map[string]*config.Config, retry bool, err error) (bool, error) {
	if len(configsToDelete) == 0 || retry {
		return retry, err
	}
	if err == nil {
		// intent errors only: return an error so the reconciler backs off
		// (exponential) instead of the fixed 500ms requeue
		err = fmt.Errorf("transaction failed for deleting configs %v, retrying", mapKeys(configsToDelete))
	}
	return true, err
}

// failedResult stamps the generation that was transacted, not the current
// one: a spec change in between must not be marked unrecoverable.
// The message of a deleting Config is prefixed with "deleting:", so its
// status shows that the delete failed, not an update (sdcio/config-server#548).
func failedResult(ctx context.Context, cfg *config.Config, msg string, err error, recoverable bool) txResult {
	log.FromContext(ctx).Warn("config transaction failed",
		"config", cfg.GetName(),
		"deleting", cfg.GetDeletionTimestamp() != nil,
		"recoverable", recoverable,
		"msg", msg,
		"err", err,
	)
	if err != nil {
		msg = fmt.Sprintf("%s err %s", msg, err.Error())
	}
	if cfg.GetDeletionTimestamp() != nil {
		msg = deletingPrefix + strings.TrimSpace(msg)
	}
	if recoverable {
		return txResult{configReady: configv1.ConfigFailed(cfg.GetGeneration(), msg)}
	}
	return txResult{configReady: configv1.ConfigFailedUnrecoverable(cfg.GetGeneration(), msg)}
}

func collectWarnings(errorsOrMsgs []string) []string {
	warnings := make([]string, 0, len(errorsOrMsgs))
	for _, err := range errorsOrMsgs {
		warnings = append(warnings, fmt.Sprintf("warning: %q", err))
	}
	return warnings
}
