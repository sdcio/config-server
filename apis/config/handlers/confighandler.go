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

package handlers

import (
	"context"
	"fmt"

	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	targetmanager "github.com/sdcio/config-server/pkg/sdc/target/manager"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type ConfigStoreHandler struct {
	Client client.Client
}

func (r *ConfigStoreHandler) DryRunCreateFn(ctx context.Context, key types.NamespacedName, obj runtime.Object, dryrun bool) (runtime.Object, error) {
	c, target, err := r.prepareConfigAndTarget(ctx, obj)
	if err != nil {
		return obj, err
	}

	// a Config with vars is validated from its spec: the dry-run does not
	// resolve its vars
	intent, err := config.BuildIntent(config.IntentApply, config.SpecIntentSource(c))
	if err != nil {
		return nil, err
	}
	return targetmanager.RunDryRunTransaction(ctx, c, target, []*sdcpb.TransactionIntent{intent}, dryrun)
}
func (r *ConfigStoreHandler) DryRunUpdateFn(ctx context.Context, key types.NamespacedName, obj, old runtime.Object, dryrun bool) (runtime.Object, error) {
	return r.DryRunCreateFn(ctx, key, obj, dryrun)
}
func (r *ConfigStoreHandler) DryRunDeleteFn(ctx context.Context, key types.NamespacedName, obj runtime.Object, dryrun bool) (runtime.Object, error) {
	c, target, err := r.prepareConfigAndTarget(ctx, obj)
	if err != nil {
		return obj, err
	}

	intent, err := config.BuildIntent(config.IntentDelete, config.SpecIntentSource(c))
	if err != nil {
		return nil, err
	}
	return targetmanager.RunDryRunTransaction(ctx, c, target, []*sdcpb.TransactionIntent{intent}, dryrun)
}

// prepareConfigAndTarget validates labels, resolves the
// Target reference from the config's labels and fetches that Target, ensuring
// it's ready.
func (r *ConfigStoreHandler) prepareConfigAndTarget(
	ctx context.Context,
	obj runtime.Object,
) (*config.Config, *configv1.Target, error) {
	c, ok := obj.(*config.Config)
	if !ok {
		return nil, nil, fmt.Errorf("expected *config.Config, got %T", obj)
	}

	targetKey, err := config.GetTargetKey(c)
	if err != nil {
		return nil, nil, err
	}

	target := &configv1.Target{}
	if err := r.Client.Get(ctx, targetKey, target); err != nil {
		return nil, nil, err
	}
	if !target.IsReady() {
		return nil, nil, fmt.Errorf("target not ready %s", targetKey)
	}
	return c, target, nil
}
