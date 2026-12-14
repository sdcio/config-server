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

package config

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/sdcio/config-server/apis/condition"
	"github.com/sdcio/sdc-protos/sdcpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// clearDeviationDataServer answers TransactionSet with the scripted
// response and records the confirmed transactions.
type clearDeviationDataServer struct {
	sdcpb.UnimplementedDataServerServer
	rsp *sdcpb.TransactionSetResponse

	mu        sync.Mutex
	confirmed []string
}

func (s *clearDeviationDataServer) TransactionSet(context.Context, *sdcpb.TransactionSetRequest) (*sdcpb.TransactionSetResponse, error) {
	return s.rsp, nil
}

func (s *clearDeviationDataServer) TransactionConfirm(_ context.Context, req *sdcpb.TransactionConfirmRequest) (*sdcpb.TransactionConfirmResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.confirmed = append(s.confirmed, req.GetTransactionId())
	return &sdcpb.TransactionConfirmResponse{}, nil
}

func (s *clearDeviationDataServer) confirms() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.confirmed
}

func newClearDeviationConfig(name string) *Config {
	return &Config{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec: ConfigSpec{
			Priority:  10,
			Revertive: ptr.To(false),
			Config: []ConfigBlob{{
				Path:  "/interface[name=ethernet-1/1]",
				Value: runtime.RawExtension{Raw: []byte(`{"admin-state":"enable"}`)},
			}},
		},
	}
}

// clearDeviations clears a deviation of the Configs bad and good on a ready
// target, against a dataserver answering rsp.
func clearDeviations(t *testing.T, rsp *sdcpb.TransactionSetResponse) (*TargetClearDeviationStatus, *clearDeviationDataServer) {
	t.Helper()
	ds := &clearDeviationDataServer{rsp: rsp}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	sdcpb.RegisterDataServerServer(srv, ds)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	t.Setenv("SDC_DATA_SERVER", lis.Addr().String())

	prev := configLister
	t.Cleanup(func() { configLister = prev })
	SetConfigLister(func(context.Context, client.Client, string, string) (map[string]*Config, error) {
		return map[string]*Config{"bad": newClearDeviationConfig("bad"), "good": newClearDeviationConfig("good")}, nil
	})

	target := &Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1"}}
	target.SetConditions(condition.Ready())
	obj, err := target.ClearDeviations(context.Background(), nil, &TargetClearDeviation{Spec: &TargetClearDeviationSpec{
		Config: []TargetClearDeviationConfig{
			{Name: "bad", Paths: []string{"/interface[name=ethernet-1/1]/description"}},
			{Name: "good", Paths: []string{"/interface[name=ethernet-1/1]/description"}},
		},
	}})
	require.NoError(t, err)
	return obj.(*TargetClearDeviation).Status, ds
}

func resultsByName(status *TargetClearDeviationStatus) map[string]TargetClearDeviationConfigResult {
	out := make(map[string]TargetClearDeviationConfigResult, len(status.Results))
	for _, r := range status.Results {
		out[r.Name] = r
	}
	return out
}

// A clear-deviation transaction is confirmed only when the dataserver
// commits it; each Config shows its intent's outcome with its errors and
// warnings, and succeeds only when confirmed.
func TestClearDeviations_ConfirmsOnlyOnSuccess(t *testing.T) {
	success := &sdcpb.TransactionSetResponseIntent{
		Status:   sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_SUCCESS,
		Warnings: []string{"deprecated leaf"},
	}
	failed := &sdcpb.TransactionSetResponseIntent{
		Status:   sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_FAILED,
		Errors:   []string{"mandatory leaf missing"},
		Warnings: []string{"deprecated leaf"},
	}
	aborted := &sdcpb.TransactionSetResponseIntent{
		Status: sdcpb.TransactionIntentStatus_TRANSACTION_INTENT_STATUS_ABORTED,
		Errors: []string{"aborted, the transaction failed on default.bad"},
	}

	t.Run("success", func(t *testing.T) {
		status, ds := clearDeviations(t, &sdcpb.TransactionSetResponse{
			Status:  sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS,
			Intents: map[string]*sdcpb.TransactionSetResponseIntent{"default.bad": success, "default.good": success},
		})
		assert.Len(t, ds.confirms(), 1)
		assert.Empty(t, status.Message)
		results := resultsByName(status)
		for _, name := range []string{"bad", "good"} {
			assert.True(t, results[name].Success, name)
			assert.Equal(t, []string{"deprecated leaf"}, results[name].Warnings, name)
		}
	})

	t.Run("failed", func(t *testing.T) {
		status, ds := clearDeviations(t, &sdcpb.TransactionSetResponse{
			Status:  sdcpb.TransactionStatus_TRANSACTION_STATUS_FAILED,
			Intents: map[string]*sdcpb.TransactionSetResponseIntent{"default.bad": failed, "default.good": aborted},
		})
		assert.Empty(t, ds.confirms(), "a failed transaction is not confirmed")
		assert.Contains(t, status.Message, "transaction failed")
		results := resultsByName(status)
		assert.False(t, results["bad"].Success)
		assert.Equal(t, []string{"mandatory leaf missing"}, results["bad"].Errors)
		assert.Equal(t, []string{"deprecated leaf"}, results["bad"].Warnings)
		assert.False(t, results["good"].Success)
		assert.Equal(t, []string{"aborted, the transaction failed on default.bad"}, results["good"].Errors)
	})

	t.Run("contract error", func(t *testing.T) {
		status, ds := clearDeviations(t, &sdcpb.TransactionSetResponse{
			Status:  sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS,
			Intents: map[string]*sdcpb.TransactionSetResponseIntent{"default.bad": success},
		})
		assert.Empty(t, ds.confirms(), "a contract error is not confirmed")
		assert.Contains(t, status.Message, "no outcome for intent default.good")
		results := resultsByName(status)
		for _, name := range []string{"bad", "good"} {
			assert.False(t, results[name].Success, name)
			assert.Contains(t, results[name].Errors, status.Message, name)
		}
	})
}
