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

package client

import (
	"fmt"

	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"k8s.io/apimachinery/pkg/util/sets"
)

// IntentNames returns the names of the intents of req.
func IntentNames(req *sdcpb.TransactionSetRequest) sets.Set[string] {
	names := sets.New[string]()
	for _, intent := range req.GetIntents() {
		names.Insert(intent.GetIntent())
	}
	return names
}

// CheckTransactionOutcomes reports a transaction answer that breaks the
// contract as a dataserver error: every intent sent has an outcome, no
// outcome is for an intent that was not sent, and the transaction is SUCCESS
// when every intent is SUCCESS and FAILED when none is. Such an answer is an
// error for the whole transaction, nothing in it is attributed to an intent.
func CheckTransactionOutcomes(rsp *sdcpb.TransactionSetResponse, sent sets.Set[string]) error {
	for name := range rsp.GetIntents() {
		if !sent.Has(name) {
			return fmt.Errorf("dataserver reported an outcome for intent %s that was not sent", name)
		}
	}
	committed := rsp.GetStatus() == sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS
	if !committed && rsp.GetStatus() != sdcpb.TransactionStatus_TRANSACTION_STATUS_FAILED {
		return fmt.Errorf("dataserver reported transaction status %s", rsp.GetStatus())
	}
	for _, name := range sets.List(sent) {
		status := rsp.GetIntents()[name].GetStatus()
		if status == sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_UNSPECIFIED {
			return fmt.Errorf("dataserver reported no outcome for intent %s", name)
		}
		if (status == sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_SUCCESS) != committed {
			return fmt.Errorf("dataserver reported intent %s %s in a %s transaction", name, status, rsp.GetStatus())
		}
	}
	return nil
}
