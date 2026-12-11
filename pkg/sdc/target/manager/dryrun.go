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
	"context"
	"fmt"
	"strings"

	"github.com/henderiw/apiserver-store/pkg/storebackend"
	"github.com/henderiw/logger/log"
	"github.com/sdcio/config-server/apis/condition"
	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	dsclient "github.com/sdcio/config-server/pkg/sdc/dataserver/client"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"google.golang.org/protobuf/encoding/prototext"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
)

// RunDryRunTransaction runs a TransactionSet dry run of intents on a
// short-lived data-server client and sets the Ready condition of c from the
// outcome of its intent: FAILED is unrecoverable, ABORTED is retryable, both
// with the intent's errors and the warnings and an error naming the outcome.
// A dry run rejected as not connected validated nothing: it fails retryably
// with an error that wraps ErrTargetNotConnected. A dry run is not confirmed.
func RunDryRunTransaction(
	ctx context.Context,
	c *config.Config,
	target *configv1.Target,
	intents []*sdcpb.TransactionIntent,
	dryrun bool,
) (runtime.Object, error) {
	cfg := &dsclient.Config{
		Address:  dsclient.GetDataServerAddress(),
		Insecure: true,
	}

	dsClient, closeFn, err := dsclient.NewEphemeral(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := closeFn(); err != nil {
			// You can use your preferred logging framework here
			fmt.Printf("failed to close connection: %v\n", err)
		}
	}()

	targetKey := storebackend.KeyFromNSN(target.GetNamespacedName())

	req := &sdcpb.TransactionSetRequest{
		TransactionId: config.GetGVKNSN(c),
		DatastoreName: targetKey.String(),
		DryRun:        dryrun,
		Timeout:       ptr.To(int32(60)),
		Intents:       intents,
	}

	rsp, err := dsClient.TransactionSet(ctx, req)
	if err == nil {
		log.FromContext(ctx).Debug("dry run response", "rsp", prototext.Format(rsp))
	}
	res := dsclient.ClassifyTransactionResult(rsp, err, dsclient.IntentNames(req))
	switch res.Kind {
	case dsclient.TransactionNotConnected:
		err := NewTransactionError(targetNotConnectedError(res.Details), true)
		c.SetConditions(condition.Failed(err.Error()))
		return c, err
	case dsclient.TransactionRequestError:
		err := requestError(res.Err, res.Retryable)
		c.SetConditions(condition.Failed(err.Error()))
		return c, err
	case dsclient.TransactionContractBroken:
		c.SetConditions(condition.FailedUnRecoverable(res.Err.Error()))
		return c, NewTransactionError(res.Err, false)
	case dsclient.TransactionFailed:
		intent := res.Intents[config.GetGVKNSN(c)]
		aborted := intent.Status == sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_ABORTED
		outcome := "failed"
		if aborted {
			outcome = "aborted"
		}
		err := NewTransactionError(fmt.Errorf("intent %s %s: %s", config.GetGVKNSN(c), outcome, strings.Join(intent.Errors, "; ")), aborted)
		msg := strings.TrimSpace(fmt.Sprintf("%s err %s", transactionWarnings(res), err.Error()))
		if aborted {
			c.SetConditions(condition.Failed(msg))
		} else {
			c.SetConditions(condition.FailedUnRecoverable(msg))
		}
		return c, err
	case dsclient.TransactionCommitted:
		c.SetConditions(condition.ReadyWithMsg(transactionWarnings(res)))
		c.Status.LastKnownGoodSchema = &config.ConfigStatusLastKnownGoodSchema{
			Vendor:  target.Status.DiscoveryInfo.Provider,
			Version: target.Status.DiscoveryInfo.Version,
		}
		c.Status.AppliedConfig = &c.Spec
		return c, nil
	default:
		return c, fmt.Errorf("unhandled transaction result %s", res.Kind)
	}
}
