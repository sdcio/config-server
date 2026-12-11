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
	"net"
	"sync"
	"testing"

	"github.com/sdcio/config-server/apis/condition"
	internalconfig "github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// grpcDataServer serves the scripted fakeDataServer over gRPC, for the
// callers that dial the dataserver themselves.
type grpcDataServer struct {
	sdcpb.UnimplementedDataServerServer
	mu sync.Mutex
	ds *fakeDataServer
}

func (s *grpcDataServer) TransactionSet(ctx context.Context, req *sdcpb.TransactionSetRequest) (*sdcpb.TransactionSetResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ds.TransactionSet(ctx, req)
}

func (s *grpcDataServer) TransactionConfirm(ctx context.Context, req *sdcpb.TransactionConfirmRequest) (*sdcpb.TransactionConfirmResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ds.TransactionConfirm(ctx, req)
}

func (s *grpcDataServer) confirms() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ds.confirms
}

// startGRPCDataServer serves ds on a local port that SDC_DATA_SERVER points
// to.
func startGRPCDataServer(t *testing.T, ds *fakeDataServer) *grpcDataServer {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := &grpcDataServer{ds: ds}
	srv := grpc.NewServer()
	sdcpb.RegisterDataServerServer(srv, gs)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	t.Setenv("SDC_DATA_SERVER", lis.Addr().String())
	return gs
}

func newDryRunTarget() *configv1.Target {
	target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	target.Status.DiscoveryInfo = &configv1.DiscoveryInfo{Provider: "srl.nokia.sdcio.dev", Version: "24.10.1"}
	return target
}

// dryRun runs the dry run of an update of the Config name, as the config
// store handler builds it.
func dryRun(t *testing.T, name string) (*internalconfig.Config, error) {
	t.Helper()
	c := toInternalConfig(t, newTargetConfig(name, 10))
	update, err := internalconfig.GetIntentUpdate(c, true)
	require.NoError(t, err)
	intents := []*sdcpb.TransactionIntent{{
		Intent:   internalconfig.GetGVKNSN(c),
		Priority: int32(c.Spec.Priority),
		Update:   update,
	}}
	_, err = RunDryRunTransaction(context.Background(), c, newDryRunTarget(), intents, true)
	return c, err
}

// A dry run shows the outcome of the Config's intent like a transaction: a
// FAILED intent is unrecoverable with its errors and warnings, an ABORTED one
// is retryable with the abort reason, SUCCESS is ready with the warnings.
// A dry run is never confirmed.
func TestRunDryRunTransaction_Outcomes(t *testing.T) {
	withWarning := func(rsp *sdcpb.TransactionSetResponse) *sdcpb.TransactionSetResponse {
		rsp.Intents["default.cfg"].Warnings = []string{"deprecated leaf"}
		rsp.Warnings = []string{"schema outdated"}
		return rsp
	}
	cases := map[string]struct {
		rsp         func(intents sets.Set[string]) *sdcpb.TransactionSetResponse
		wantErr     bool
		recoverable bool
		wantReason  condition.ConditionReason
		wantMsg     []string
	}{
		"failed": {
			rsp: func(intents sets.Set[string]) *sdcpb.TransactionSetResponse {
				return withWarning(outcomeResponse(intents, failedWith(intents, "mandatory leaf missing"), ""))
			},
			wantErr:    true,
			wantReason: condition.ConditionReasonUnrecoverable,
			wantMsg:    []string{"mandatory leaf missing", "deprecated leaf", "schema outdated"},
		},
		"aborted": {
			rsp: func(intents sets.Set[string]) *sdcpb.TransactionSetResponse {
				return withWarning(outcomeResponse(intents, nil, "aborted, the transaction failed on default.other"))
			},
			wantErr:     true,
			recoverable: true,
			wantReason:  condition.ConditionReasonFailed,
			wantMsg:     []string{"aborted, the transaction failed on default.other", "deprecated leaf", "schema outdated"},
		},
		"success": {
			rsp: func(intents sets.Set[string]) *sdcpb.TransactionSetResponse {
				return withWarning(outcomeResponse(intents, nil, ""))
			},
			wantReason: condition.ConditionReasonReady,
			wantMsg:    []string{"deprecated leaf", "schema outdated"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gs := startGRPCDataServer(t, &fakeDataServer{rsp: tc.rsp})

			c, err := dryRun(t, "cfg")
			ready := c.GetCondition(condition.ConditionTypeReady)
			assert.Equal(t, string(tc.wantReason), ready.Reason)
			for _, msg := range tc.wantMsg {
				assert.Contains(t, ready.Message, msg)
			}
			assert.Empty(t, gs.confirms(), "a dry run is not confirmed")
			if !tc.wantErr {
				require.NoError(t, err)
				assert.NotNil(t, c.Status.AppliedConfig)
				return
			}
			require.Error(t, err)
			var txErr *TransactionError
			require.ErrorAs(t, err, &txErr)
			assert.Equal(t, tc.recoverable, txErr.Recoverable)
			assert.Contains(t, err.Error(), tc.wantMsg[0], "the user sees the intent's reason")
			assert.Nil(t, c.Status.AppliedConfig)
		})
	}
}

// A dry run the dataserver answers with a request error validated nothing:
// the Config fails with the error, retryable by its gRPC code.
func TestRunDryRunTransaction_RequestError(t *testing.T) {
	cases := map[string]struct {
		err         error
		recoverable bool
	}{
		"transient":              {err: status.Error(codes.Aborted, "transaction ongoing"), recoverable: true},
		"permanent":              {err: status.Error(codes.Unknown, "boom"), recoverable: false},
		"dataserver unreachable": {err: status.Error(codes.Unavailable, "dataserver unreachable"), recoverable: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gs := startGRPCDataServer(t, &fakeDataServer{err: tc.err})

			c, err := dryRun(t, "cfg")
			require.Error(t, err)
			var txErr *TransactionError
			require.ErrorAs(t, err, &txErr)
			assert.Equal(t, tc.recoverable, txErr.Recoverable)
			assert.Equal(t, "transaction error: "+tc.err.Error(), err.Error())
			ready := c.GetCondition(condition.ConditionTypeReady)
			assert.Equal(t, string(condition.ConditionReasonFailed), ready.Reason)
			assert.Equal(t, err.Error(), ready.Message)
			assert.Empty(t, gs.confirms())
			assert.Nil(t, c.Status.AppliedConfig)
		})
	}
}

// A dry run the dataserver rejects as not connected validated nothing: the
// Config fails retryably, worded like the regular transaction's Ready.
func TestRunDryRunTransaction_TargetNotConnected(t *testing.T) {
	gs := startGRPCDataServer(t, &fakeDataServer{err: errDeviceNotConnected})

	c, err := dryRun(t, "cfg")
	require.Error(t, err)
	var txErr *TransactionError
	require.ErrorAs(t, err, &txErr)
	assert.True(t, txErr.Recoverable)
	assert.ErrorIs(t, err, ErrTargetNotConnected)
	assert.Equal(t, "target not connected: default.dev1: not connected: dial tcp 10.0.0.1:57400: i/o timeout", err.Error())
	ready := c.GetCondition(condition.ConditionTypeReady)
	assert.Equal(t, string(condition.ConditionReasonFailed), ready.Reason)
	assert.Equal(t, err.Error(), ready.Message)
	assert.Empty(t, gs.confirms())
	assert.Nil(t, c.Status.AppliedConfig)
}

// A dry-run answer that breaks the transaction contract is a dataserver
// error: the Config is unrecoverable with it.
func TestRunDryRunTransaction_DataServerContractError(t *testing.T) {
	startGRPCDataServer(t, &fakeDataServer{rsp: func(sets.Set[string]) *sdcpb.TransactionSetResponse {
		return &sdcpb.TransactionSetResponse{Status: sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS}
	}})

	c, err := dryRun(t, "cfg")
	require.Error(t, err)
	var txErr *TransactionError
	require.ErrorAs(t, err, &txErr)
	assert.False(t, txErr.Recoverable)
	assert.Contains(t, err.Error(), "no outcome for intent default.cfg")
	ready := c.GetCondition(condition.ConditionTypeReady)
	assert.Equal(t, string(condition.ConditionReasonUnrecoverable), ready.Reason)
	assert.Contains(t, ready.Message, "no outcome for intent default.cfg")
}
