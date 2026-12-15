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
	"errors"
	"fmt"
	"testing"

	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/sets"
)

var (
	txSuccess     = sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS
	txFailed      = sdcpb.TransactionStatus_TRANSACTION_STATUS_FAILED
	intentSuccess = sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_SUCCESS
	intentFailed  = sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_FAILED
	intentAborted = sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_ABORTED
)

func intentsRsp(st sdcpb.TransactionStatus, intents map[string]sdcpb.TransactionIntentStatus) *sdcpb.TransactionSetResponse {
	rsp := &sdcpb.TransactionSetResponse{Status: st, Intents: map[string]*sdcpb.TransactionSetResponseIntent{}}
	for name, s := range intents {
		rsp.Intents[name] = &sdcpb.TransactionSetResponseIntent{Status: s}
	}
	return rsp
}

func TestClassifyTransactionResult_RequestError(t *testing.T) {
	cases := map[string]struct {
		err       error
		kind      TransactionResultKind
		retryable bool
	}{
		"aborted":            {err: status.Error(codes.Aborted, "transaction ongoing"), kind: TransactionRequestError, retryable: true},
		"resource exhausted": {err: status.Error(codes.ResourceExhausted, "too many"), kind: TransactionRequestError, retryable: true},
		"unavailable, dataserver unreachable": {
			err:  status.Error(codes.Unavailable, "connection error: desc = \"transport: Error while dialing: connection refused\""),
			kind: TransactionRequestError, retryable: true,
		},
		"deadline exceeded": {err: status.Error(codes.DeadlineExceeded, "timeout"), kind: TransactionRequestError, retryable: true},
		"unknown":           {err: status.Error(codes.Unknown, "boom"), kind: TransactionRequestError, retryable: false},
		"invalid argument":  {err: status.Error(codes.InvalidArgument, "bad path"), kind: TransactionRequestError, retryable: false},
		"datastore locked":  {err: status.Error(codes.Aborted, "datastore locked"), kind: TransactionRequestError, retryable: true},
		"no gRPC status":    {err: errors.New("not connected"), kind: TransactionRequestError, retryable: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// a response next to a request error is ignored: nothing was attempted
			res := ClassifyTransactionResult(intentsRsp(txSuccess, nil), tc.err, sets.New("a"))
			assert.Equal(t, tc.kind, res.Kind)
			assert.Equal(t, tc.retryable, res.Retryable)
			assert.Equal(t, tc.err, res.Err)
			assert.Nil(t, res.Intents)
		})
	}
}

func TestIsRetryable(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"nil":                 {nil, false},
		"aborted":             {status.Error(codes.Aborted, "transaction ongoing"), true},
		"resource exhausted":  {status.Error(codes.ResourceExhausted, "backpressure"), true},
		"not connected":       {status.Error(codes.Unavailable, "default.dev1: not connected"), true},
		"deadline exceeded":   {status.Error(codes.DeadlineExceeded, "timeout"), true},
		"failed precondition": {status.Error(codes.FailedPrecondition, "invalid"), false},
		"wrapped status":      {fmt.Errorf("transaction confirm failed: %w", status.Error(codes.Aborted, "transaction ongoing")), true},
		"no gRPC status":      {errors.New("boom"), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsRetryable(tc.err))
		})
	}
}

func TestClassifyTransactionResult_NotConnected(t *testing.T) {
	err := status.Error(codes.Unavailable, "default.dev1: Not Connected: dial tcp 10.0.0.1:57400: i/o timeout")

	res := ClassifyTransactionResult(nil, err, sets.New("a"))
	assert.Equal(t, TransactionNotConnected, res.Kind)
	assert.Equal(t, "default.dev1: Not Connected: dial tcp 10.0.0.1:57400: i/o timeout", res.Details,
		"the dataserver's message without the gRPC status prefix")
	assert.Equal(t, err, res.Err)
	assert.False(t, res.Retryable, "retryability is decided only for a request error")
}

func TestClassifyTransactionResult_Committed(t *testing.T) {
	rsp := intentsRsp(txSuccess, map[string]sdcpb.TransactionIntentStatus{"a": intentSuccess, "b": intentSuccess})
	rsp.Warnings = []string{"schema outdated"}
	rsp.Intents["a"].Warnings = []string{"deprecated leaf"}

	res := ClassifyTransactionResult(rsp, nil, sets.New("a", "b"))
	require.Equal(t, TransactionCommitted, res.Kind)
	assert.NoError(t, res.Err)
	assert.Equal(t, []string{"schema outdated"}, res.Warnings)
	assert.Equal(t, map[string]IntentOutcome{
		"a": {Status: intentSuccess, Warnings: []string{"deprecated leaf"}},
		"b": {Status: intentSuccess},
	}, res.Intents)
}

func TestClassifyTransactionResult_Failed(t *testing.T) {
	rsp := intentsRsp(txFailed, map[string]sdcpb.TransactionIntentStatus{"bad": intentFailed, "other": intentAborted})
	rsp.Warnings = []string{"schema outdated"}
	rsp.Intents["bad"].Errors = []string{"rejected", "leaf missing"}
	rsp.Intents["bad"].Warnings = []string{"deprecated leaf"}
	rsp.Intents["other"].Errors = []string{"aborted, the transaction failed on bad"}

	res := ClassifyTransactionResult(rsp, nil, sets.New("bad", "other"))
	require.Equal(t, TransactionFailed, res.Kind)
	assert.NoError(t, res.Err)
	assert.False(t, res.Retryable, "retry of a failed transaction is caller policy")
	assert.Equal(t, []string{"schema outdated"}, res.Warnings)
	assert.Equal(t, map[string]IntentOutcome{
		"bad":   {Status: intentFailed, Errors: []string{"rejected", "leaf missing"}, Warnings: []string{"deprecated leaf"}},
		"other": {Status: intentAborted, Errors: []string{"aborted, the transaction failed on bad"}},
	}, res.Intents)
}

func TestClassifyTransactionResult_ContractBroken(t *testing.T) {
	sent := sets.New("a", "b")
	cases := map[string]struct {
		rsp  *sdcpb.TransactionSetResponse
		want string
	}{
		"outcome for an intent not sent": {
			rsp:  intentsRsp(txSuccess, map[string]sdcpb.TransactionIntentStatus{"a": intentSuccess, "b": intentSuccess, "c": intentSuccess}),
			want: "dataserver reported an outcome for intent c that was not sent",
		},
		"no outcome for an intent sent": {
			rsp:  intentsRsp(txSuccess, map[string]sdcpb.TransactionIntentStatus{"a": intentSuccess}),
			want: "dataserver reported no outcome for intent b",
		},
		"unspecified intent status": {
			rsp: intentsRsp(txSuccess, map[string]sdcpb.TransactionIntentStatus{
				"a": intentSuccess, "b": sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_UNSPECIFIED,
			}),
			want: "dataserver reported no outcome for intent b",
		},
		"unspecified transaction status": {
			rsp:  intentsRsp(sdcpb.TransactionStatus_TRANSACTION_STATUS_UNSPECIFIED, map[string]sdcpb.TransactionIntentStatus{"a": intentSuccess, "b": intentSuccess}),
			want: "dataserver reported transaction status TRANSACTION_STATUS_UNSPECIFIED",
		},
		"no response and no error": {
			rsp:  nil,
			want: "dataserver reported transaction status TRANSACTION_STATUS_UNSPECIFIED",
		},
		"failed intent in a committed transaction": {
			rsp:  intentsRsp(txSuccess, map[string]sdcpb.TransactionIntentStatus{"a": intentFailed, "b": intentSuccess}),
			want: "dataserver reported intent a TRANSACTION_INTENT_STATUS_FAILED in a TRANSACTION_STATUS_SUCCESS transaction",
		},
		"aborted intent in a committed transaction": {
			rsp:  intentsRsp(txSuccess, map[string]sdcpb.TransactionIntentStatus{"a": intentSuccess, "b": intentAborted}),
			want: "dataserver reported intent b TRANSACTION_INTENT_STATUS_ABORTED in a TRANSACTION_STATUS_SUCCESS transaction",
		},
		"successful intent in a failed transaction": {
			rsp:  intentsRsp(txFailed, map[string]sdcpb.TransactionIntentStatus{"a": intentFailed, "b": intentSuccess}),
			want: "dataserver reported intent b TRANSACTION_INTENT_STATUS_SUCCESS in a TRANSACTION_STATUS_FAILED transaction",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res := ClassifyTransactionResult(tc.rsp, nil, sent)
			assert.Equal(t, TransactionContractBroken, res.Kind)
			require.Error(t, res.Err)
			assert.Equal(t, tc.want, res.Err.Error())
			assert.False(t, res.Retryable)
			assert.Nil(t, res.Intents, "nothing in the answer is attributed to an intent")
		})
	}
}

func TestIntentNames(t *testing.T) {
	req := &sdcpb.TransactionSetRequest{Intents: []*sdcpb.TransactionIntent{{Intent: "a"}, {Intent: "b"}}}
	assert.Equal(t, sets.New("a", "b"), IntentNames(req))
}
