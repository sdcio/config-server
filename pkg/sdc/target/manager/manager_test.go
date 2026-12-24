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
	"errors"
	"testing"
	"time"

	configv1 "github.com/sdcio/config-server/apis/config/v1"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakeDeleter struct {
	err    error
	called int
	gotCtx context.Context
	name   string
}

func (f *fakeDeleter) DeleteDataStore(ctx context.Context, in *sdcpb.DeleteDataStoreRequest, _ ...grpc.CallOption) (*sdcpb.DeleteDataStoreResponse, error) {
	f.called++
	f.gotCtx = ctx
	f.name = in.GetName()
	return &sdcpb.DeleteDataStoreResponse{}, f.err
}

// Regression coverage for sdcio/config-server#516.
func TestDeleteDatastore(t *testing.T) {
	cases := map[string]struct {
		err     error
		wantErr bool
	}{
		"deleted":                        {err: nil, wantErr: false},
		"already absent (grpc NotFound)": {err: status.Error(codes.NotFound, "missing"), wantErr: false},
		"already absent (message)":       {err: errors.New("unknown datastore default/dev1"), wantErr: false},
		"rpc failure keeps finalizer":    {err: status.Error(codes.Internal, "boom"), wantErr: true},
		"timeout keeps finalizer":        {err: status.Error(codes.DeadlineExceeded, "timeout"), wantErr: true},
		"cancellation keeps finalizer":   {err: status.Error(codes.Canceled, "context canceled"), wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeDeleter{err: tc.err}
			err := deleteDatastore(context.Background(), f, "default/dev1")
			assert.Equal(t, 1, f.called)
			assert.Equal(t, "default/dev1", f.name)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// The delete RPC must run on a bounded context.
func TestDeleteDatastoreBoundedContext(t *testing.T) {
	f := &fakeDeleter{}
	assert.NoError(t, deleteDatastore(context.Background(), f, "default/dev1"))
	deadline, ok := f.gotCtx.Deadline()
	assert.True(t, ok, "delete must have a deadline")
	assert.WithinDuration(t, time.Now().Add(datastoreDeleteTimeout), deadline, time.Second)
}

// Dataserver unavailable: deletion fails, so the finalizer is retained.
// DeleteDatastore needs no in-memory runtime (e.g. after a restart).
func TestManagerDeleteDatastoreWithoutDataserver(t *testing.T) {
	m := NewTargetManager(nil, nil)
	assert.Error(t, m.DeleteDatastore(context.Background(), testTargetKey()))
}

// Delete without a runtime (e.g. after restart) is a no-op success.
func TestManagerDeleteWithoutRuntime(t *testing.T) {
	m := NewTargetManager(nil, nil)
	assert.NoError(t, m.Delete(context.Background(), testTargetKey()))
}

// Delete of a runtime that was created but never started returns at once
// and unregisters it.
func TestManagerDeleteNeverStartedRuntime(t *testing.T) {
	m := NewTargetManager(nil, nil)
	key := testTargetKey()
	m.GetOrCreate(key)

	assert.NoError(t, m.Delete(context.Background(), key))
	assert.Nil(t, m.GetRuntimeForTarget(context.Background(), key))
}

// A runtime whose loop has not exited stays registered, so the retry waits
// for the same runtime instead of racing it (sdcio/config-server#516).
func TestManagerDeleteKeepsRuntimeUntilStopped(t *testing.T) {
	m := NewTargetManager(nil, nil)
	key := testTargetKey()
	rt := m.GetOrCreate(key)
	rt.startOnce.Do(func() {}) // pretend the loop is running (run needs a dataserver)

	errCh := make(chan error, 1)
	go func() { errCh <- m.Delete(context.Background(), key) }()
	time.Sleep(50 * time.Millisecond)
	assert.NotNil(t, m.GetRuntimeForTarget(context.Background(), key), "runtime must stay registered while stopping")

	close(rt.done) // the loop exits
	select {
	case err := <-errCh:
		assert.NoError(t, err)
	case <-time.After(runtimeStopTimeout + time.Second):
		t.Fatal("Delete did not return after the run loop exited")
	}
	assert.Nil(t, m.GetRuntimeForTarget(context.Background(), key))
}

// #589 review (faebr): deleting a target removes its TargetSnapshot gauges,
// so a target deleted while its snapshot was locked does not keep the alert
// firing.
func TestManagerDeleteForgetsSnapshotGauges(t *testing.T) {
	key := testTargetKey()
	recordSnapshotState(&configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}},
		&desiredState{locked: true})

	m := NewTargetManager(nil, nil)
	assert.NoError(t, m.Delete(context.Background(), key))
	assert.False(t, snapshotLocked.DeleteLabelValues(key.Namespace, key.Name), "locked gauge removed")
	assert.False(t, snapshotUnopened.DeleteLabelValues(key.Namespace, key.Name), "unopened gauge removed")
}
