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

package rollout

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/henderiw/apiserver-store/pkg/storebackend"
	memstore "github.com/henderiw/apiserver-store/pkg/storebackend/memory"
	condv1 "github.com/sdcio/config-server/apis/condition/v1"
	configapi "github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// rolloutDataServer answers TransactionSet with the scripted status per
// datastore and records confirms and cancels per datastore.
type rolloutDataServer struct {
	sdcpb.UnimplementedDataServerServer
	status map[string]sdcpb.TransactionStatus

	mu        sync.Mutex
	confirmed sets.Set[string]
	cancelled sets.Set[string]
}

func (s *rolloutDataServer) TransactionSet(_ context.Context, req *sdcpb.TransactionSetRequest) (*sdcpb.TransactionSetResponse, error) {
	return &sdcpb.TransactionSetResponse{Status: s.status[req.GetDatastoreName()]}, nil
}

func (s *rolloutDataServer) TransactionConfirm(_ context.Context, req *sdcpb.TransactionConfirmRequest) (*sdcpb.TransactionConfirmResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.confirmed.Insert(req.GetDatastoreName())
	return &sdcpb.TransactionConfirmResponse{}, nil
}

func (s *rolloutDataServer) TransactionCancel(_ context.Context, req *sdcpb.TransactionCancelRequest) (*sdcpb.TransactionCancelResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelled.Insert(req.GetDatastoreName())
	return &sdcpb.TransactionCancelResponse{}, nil
}

// startRolloutDataServer serves ds on a local port the rollout dials.
func startRolloutDataServer(t *testing.T, ds *rolloutDataServer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	sdcpb.RegisterDataServerServer(srv, ds)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	t.Setenv("SDC_DATA_SERVER", lis.Addr().String())
}

func newRolloutTransactionManager(t *testing.T, targets ...string) *transactionManager {
	t.Helper()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme)
	updateStore := memstore.NewStore[storebackend.Storer[*configapi.Config]]()
	deleteStore := memstore.NewStore[storebackend.Storer[*configapi.Config]]()
	for _, name := range targets {
		target := &configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
		target.SetConditions(condv1.Ready())
		builder = builder.WithObjects(target)
		key := storebackend.KeyFromNSN(types.NamespacedName{Namespace: namespace, Name: name})
		require.NoError(t, updateStore.Create(ctx, key, memstore.NewStore[*configapi.Config]()))
	}
	return NewTransactionManager(updateStore, deleteStore, builder.Build(), 5*time.Second, 2*time.Second, false)
}

// A rollout confirms only when every target reports its transaction
// SUCCESS; otherwise the targets that succeeded are cancelled and none is
// confirmed.
func TestTransactToAllTargets_ConfirmsOnlyOnSuccess(t *testing.T) {
	success := sdcpb.TransactionStatus_TRANSACTION_STATUS_SUCCESS
	failed := sdcpb.TransactionStatus_TRANSACTION_STATUS_FAILED
	cases := map[string]struct {
		status        map[string]sdcpb.TransactionStatus
		wantErr       bool
		wantConfirmed sets.Set[string]
		wantCancelled sets.Set[string]
	}{
		"all succeed": {
			status:        map[string]sdcpb.TransactionStatus{"default.dev1": success, "default.dev2": success},
			wantConfirmed: sets.New("default.dev1", "default.dev2"),
			wantCancelled: sets.New[string](),
		},
		"one fails": {
			status:        map[string]sdcpb.TransactionStatus{"default.dev1": success, "default.dev2": failed},
			wantErr:       true,
			wantConfirmed: sets.New[string](),
			wantCancelled: sets.New("default.dev1"),
		},
		"one without a status": {
			status:        map[string]sdcpb.TransactionStatus{"default.dev1": success},
			wantErr:       true,
			wantConfirmed: sets.New[string](),
			wantCancelled: sets.New("default.dev1"),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ds := &rolloutDataServer{status: tc.status, confirmed: sets.New[string](), cancelled: sets.New[string]()}
			startRolloutDataServer(t, ds)
			tm := newRolloutTransactionManager(t, "dev1", "dev2")

			_, err := tm.TransactToAllTargets(context.Background(), "rollout-1")
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.wantConfirmed, ds.confirmed, "confirmed")
			assert.Equal(t, tc.wantCancelled, ds.cancelled, "cancelled")
		})
	}
}
