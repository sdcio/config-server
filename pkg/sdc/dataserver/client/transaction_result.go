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
	"strings"

	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/sets"
)

// TransactionResultKind names what one TransactionSet attempt amounted to.
// Callers switch on it and handle every kind.
type TransactionResultKind int

const (
	// TransactionCommitted: the transaction is SUCCESS and waits for a
	// confirm.
	TransactionCommitted TransactionResultKind = iota + 1
	// TransactionFailed: the transaction is FAILED, every intent sent has
	// its intent outcome (FAILED or ABORTED).
	TransactionFailed
	// TransactionNotConnected: the dataserver rejected the request because
	// the device is not connected; nothing was attempted.
	TransactionNotConnected
	// TransactionRequestError: any other request error; nothing was
	// attempted.
	TransactionRequestError
	// TransactionContractBroken: the response breaks the dataserver
	// contract; nothing in it is attributed to an intent.
	TransactionContractBroken
)

func (k TransactionResultKind) String() string {
	switch k {
	case TransactionCommitted:
		return "Committed"
	case TransactionFailed:
		return "Failed"
	case TransactionNotConnected:
		return "NotConnected"
	case TransactionRequestError:
		return "RequestError"
	case TransactionContractBroken:
		return "ContractBroken"
	default:
		return fmt.Sprintf("TransactionResultKind(%d)", int(k))
	}
}

// IntentOutcome is what the dataserver reports for one intent of a
// transaction.
type IntentOutcome struct {
	Status   sdcpb.TransactionIntentStatus
	Errors   []string
	Warnings []string
}

// TransactionResult is the transaction result of one TransactionSet: its
// kind plus the fields that kind carries.
type TransactionResult struct {
	Kind TransactionResultKind
	// Intents is the intent outcome of every intent sent (Committed, Failed).
	Intents map[string]IntentOutcome
	// Warnings are the global warnings of the transaction (Committed, Failed).
	Warnings []string
	// Err is the request error (NotConnected, RequestError) or the contract
	// violation (ContractBroken).
	Err error
	// Retryable reports a transient request error by its gRPC code
	// (RequestError only). Retry of a failed transaction is caller policy.
	Retryable bool
	// Details is the dataserver's message without the gRPC status prefix
	// (NotConnected).
	Details string
}

// ClassifyTransactionResult turns the response and request error of a
// TransactionSet that sent the intents named sent into a transaction result.
// A request error wins over any response.
func ClassifyTransactionResult(rsp *sdcpb.TransactionSetResponse, err error, sent sets.Set[string]) TransactionResult {
	if err != nil {
		if isNotConnected(err) {
			return TransactionResult{Kind: TransactionNotConnected, Err: err, Details: status.Convert(err).Message()}
		}
		return TransactionResult{Kind: TransactionRequestError, Err: err, Retryable: IsRetryable(err)}
	}
	if err := CheckTransactionOutcomes(rsp, sent); err != nil {
		return TransactionResult{Kind: TransactionContractBroken, Err: err}
	}
	kind := TransactionFailed
	if rsp.GetStatus() == sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS {
		kind = TransactionCommitted
	}
	intents := make(map[string]IntentOutcome, sent.Len())
	for name := range sent {
		intent := rsp.GetIntents()[name]
		intents[name] = IntentOutcome{
			Status:   intent.GetStatus(),
			Errors:   intent.GetErrors(),
			Warnings: intent.GetWarnings(),
		}
	}
	return TransactionResult{Kind: kind, Intents: intents, Warnings: rsp.GetWarnings()}
}

// IntentNames returns the names of the intents of req.
func IntentNames(req *sdcpb.TransactionSetRequest) sets.Set[string] {
	names := sets.New[string]()
	for _, intent := range req.GetIntents() {
		names.Insert(intent.GetIntent())
	}
	return names
}

// CheckTransactionOutcomes reports a TransactionSet response that breaks the
// contract as a dataserver error: every intent sent has an intent outcome, no
// intent outcome is for an intent that was not sent, and the transaction is
// SUCCESS when every intent is SUCCESS and FAILED when none is. Such a
// response is an error for the whole transaction, nothing in it is
// attributed to an intent.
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

// isNotConnected reports the dataserver's ErrNotConnected, which it sends as
// codes.Unavailable with "not connected" in the message. The message is
// checked as well: a dataserver that is itself unreachable is also
// Unavailable, and that one stays a regular retryable request error.
//
// TODO: matching the message couples this to the wording of the
// dataserver's ErrNotConnected; switch to a structured error detail once the
// dataserver sends one.
func isNotConnected(err error) bool {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.Unavailable {
		return false
	}
	return strings.Contains(strings.ToLower(st.Message()), "not connected")
}

// IsRetryable reports a transient request error by its gRPC status code,
// also when err wraps the status. A device that is not connected
// (Unavailable) counts as transient.
func IsRetryable(err error) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch st.Code() {
	case codes.Aborted, codes.ResourceExhausted, codes.Unavailable, codes.DeadlineExceeded:
		return true
	default:
		return false
	}
}
