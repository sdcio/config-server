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

package configsnapshot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/sdcio/config-server/apis/config"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/config-server/pkg/keyring"
	"github.com/sdcio/sdc-protos/config_read"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var dev1 = types.NamespacedName{Namespace: "default", Name: "dev1"}

func keyRing(t *testing.T, primary string, ids ...string) *keyring.KeyRing {
	t.Helper()
	keys := map[string]string{}
	for _, id := range ids {
		keys[id] = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte(id[len(id)-1:]), 32))
	}
	raw, err := json.Marshal(map[string]any{
		"primary": primary,
		"keys":    keys,
		"hashKey": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32)),
	})
	require.NoError(t, err)
	kr, err := keyring.NewFromBytes(raw)
	require.NoError(t, err)
	return kr
}

type env struct {
	client  client.Client
	updates int
	// conflicts is how many updates still fail with a conflict
	conflicts int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.AddToScheme(scheme))
	e := &env{}
	e.client = fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(
			&configv1.Target{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev1", UID: "target-uid"}},
			&configv1.Config{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "a", UID: "uid-a", Generation: 7}},
			&configv1.Config{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "b", UID: "uid-b", Generation: 1}},
		).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if e.conflicts > 0 {
					e.conflicts--
					return apierrors.NewConflict(schema.GroupResource{Resource: "targetsnapshots"}, obj.GetName(), nil)
				}
				e.updates++
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
	return e
}

func (e *env) server(t *testing.T, kr *keyring.KeyRing) *Server {
	t.Helper()
	store, err := NewStore(e.client, e.client, kr)
	require.NoError(t, err)
	return NewServer("", store)
}

func (e *env) snapshot(t *testing.T) *configv1.TargetSnapshot {
	t.Helper()
	snap := &configv1.TargetSnapshot{}
	require.NoError(t, e.client.Get(context.Background(), dev1, snap))
	spec := &config.TargetSnapshotSpec{}
	require.NoError(t, configv1.Convert_v1_TargetSnapshotSpec_To_config_TargetSnapshotSpec(snap.Spec.DeepCopy(), spec, nil))
	require.Empty(t, config.ValidateTargetSnapshotSpec(spec), "the apiserver accepts it")
	return snap
}

func modify(t *testing.T, s *Server, name, value string) {
	t.Helper()
	path, err := sdcpb.ParsePath("/system/password")
	require.NoError(t, err)
	modifyWith(t, s, name, value, path)
}

func modifyWith(t *testing.T, s *Server, name, value string, sensitive ...*sdcpb.Path) {
	t.Helper()
	_, err := s.Modify(context.Background(), &config_read.ModifyConfigRequest{
		TargetNamespace: "default", TargetName: "dev1",
		Config: &config_read.ConfigEntry{
			Name: name, Namespace: "default", Priority: 10, NonRevertive: true,
			Config:         []*config_read.ConfigBlob{{Path: "/", Value: []byte(value)}},
			SensitivePaths: sensitive,
		},
	})
	require.NoError(t, err)
}

func list(s *Server) (*config_read.ListConfigResponse, error) {
	return s.List(context.Background(), &config_read.ListConfigRequest{TargetNamespace: "default", TargetName: "dev1"})
}

func TestModifyListDelete(t *testing.T) {
	e := newEnv(t)
	kr := keyRing(t, "k1", "k1")
	s := e.server(t, kr)

	rsp, err := list(s)
	require.NoError(t, err)
	assert.Empty(t, rsp.GetConfig(), "no snapshot yet")

	modify(t, s, "a", `{"v":"s3cret"}`)
	snap := e.snapshot(t)
	assert.Equal(t, "dev1", snap.Labels[config.TargetNameKey])
	assert.Equal(t, "k1", snap.Labels[config.EncryptionKeyIDKey])
	require.Len(t, snap.OwnerReferences, 1)
	assert.Equal(t, types.UID("target-uid"), snap.OwnerReferences[0].UID)
	assert.NotContains(t, string(snap.Spec.Configs["a"].Payload.Data), "s3cret")

	rsp, err = list(s)
	require.NoError(t, err)
	require.Len(t, rsp.GetConfig(), 1)
	got := rsp.GetConfig()[0]
	assert.Equal(t, "a", got.GetName())
	assert.Equal(t, int32(10), got.GetPriority())
	assert.True(t, got.GetNonRevertive())
	assert.JSONEq(t, `{"v":"s3cret"}`, string(got.GetConfig()[0].GetValue()))
	require.Len(t, got.GetSensitivePaths(), 1)
	assert.Equal(t, "/system/password", got.GetSensitivePaths()[0].ToXPath(false))

	del := &config_read.DeleteConfigRequest{TargetNamespace: "default", TargetName: "dev1", Name: "a"}
	for range 2 {
		_, err = s.Delete(context.Background(), del)
		require.NoError(t, err, "deleting a missing entry succeeds")
	}
	_, err = s.Get(context.Background(), &config_read.GetConfigRequest{TargetNamespace: "default", TargetName: "dev1", Name: "a"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestModifyRecordsAnnouncedFields(t *testing.T) {
	e := newEnv(t)
	kr := keyRing(t, "k1", "k1")
	s := e.server(t, kr)
	entry := configv1.TargetSnapshotEntry{
		UID: "uid-a", Priority: 10, Generation: 3, ConfigHash: "cfg",
		Payload: configv1.EncryptedPayload{PlainHash: "announced"},
	}
	announce := func() func() {
		return s.store.Announce(dev1, Announcement{
			Entries: map[string]configv1.TargetSnapshotEntry{"a": entry},
			Schema:  &configv1.ConfigStatusLastKnownGoodSchema{Version: "1"},
		})
	}

	withdraw := announce()
	modify(t, s, "a", `{"v":1}`)
	withdraw()
	got := e.snapshot(t)
	assert.Equal(t, int64(3), got.Spec.Configs["a"].Generation)
	assert.Equal(t, "cfg", got.Spec.Configs["a"].ConfigHash)
	assert.Equal(t, "announced", got.Spec.Configs["a"].Payload.PlainHash)
	assert.Equal(t, "1", got.Spec.LastKnownGoodSchema.Version)

	// the same again is not written
	withdraw = announce()
	modify(t, s, "a", `{"v":1}`)
	withdraw()
	assert.Zero(t, e.updates)

	// a rollback after the withdrawal does not look like what was announced
	modify(t, s, "a", `{"v":0}`)
	rolledBack := e.snapshot(t).Spec.Configs["a"]
	assert.NotEqual(t, "announced", rolledBack.Payload.PlainHash)
	assert.Equal(t, types.UID("uid-a"), rolledBack.UID, "it is still an entry of the same Config")

	// a rollback during the next announcement takes its fields; the
	// transaction itself still replaces the content
	withdraw = announce()
	modify(t, s, "a", `{"v":-1}`)
	modify(t, s, "a", `{"v":1}`)
	withdraw()
	plain, err := kr.Decrypt(e.snapshot(t).Spec.Configs["a"].Payload)
	require.NoError(t, err)
	assert.Contains(t, string(plain), `{"v":1}`)
}

func TestWithdrawKeepsNewerAnnouncement(t *testing.T) {
	s := newEnv(t).server(t, keyRing(t, "k1", "k1")).store
	first := s.Announce(dev1, Announcement{})
	s.Announce(dev1, Announcement{Entries: map[string]configv1.TargetSnapshotEntry{"a": {Priority: 1}}})
	first()
	got, _ := s.announcement(dev1, "a")
	assert.NotNil(t, got)
}

func TestModifyRetriesOnConflict(t *testing.T) {
	e := newEnv(t)
	s := e.server(t, keyRing(t, "k1", "k1"))
	modify(t, s, "a", `{"v":1}`)
	e.conflicts = 2
	modify(t, s, "b", `{"v":2}`)
	assert.Len(t, e.snapshot(t).Spec.Configs, 2)
}

func TestKeyRotation(t *testing.T) {
	e := newEnv(t)
	modify(t, e.server(t, keyRing(t, "k1", "k1")), "a", `{"v":1}`)

	// both keys there: the next write moves every entry to the primary
	rotated := e.server(t, keyRing(t, "k2", "k1", "k2"))
	modify(t, rotated, "b", `{"v":2}`)
	snap := e.snapshot(t)
	assert.Equal(t, "k2", snap.Spec.Configs["a"].Payload.KeyID)
	assert.Equal(t, "k2", snap.Labels[config.EncryptionKeyIDKey])

	// the key is gone: the entry stays, the label names the key it needs, and
	// List fails instead of leaving it out
	lost := e.server(t, keyRing(t, "k3", "k3"))
	before := snap.Spec.Configs["a"]
	modify(t, lost, "b", `{"v":3}`)
	snap = e.snapshot(t)
	assert.Equal(t, before, snap.Spec.Configs["a"])
	assert.Equal(t, "k2", snap.Labels[config.EncryptionKeyIDKey])
	_, err := list(lost)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), `a (key "k2"`)
}

// A rollback of a delete brings the entry back as one of its Config.
func TestRollbackRestoresDeletedEntry(t *testing.T) {
	e := newEnv(t)
	s := e.server(t, keyRing(t, "k1", "k1"))
	modify(t, s, "a", `{"v":1}`)
	_, err := s.Delete(context.Background(), &config_read.DeleteConfigRequest{TargetNamespace: "default", TargetName: "dev1", Name: "a"})
	require.NoError(t, err)
	assert.Empty(t, e.snapshot(t).Spec.Configs)

	modify(t, s, "a", `{"v":1}`)
	got := e.snapshot(t).Spec.Configs["a"]
	assert.Equal(t, types.UID("uid-a"), got.UID)
	assert.Equal(t, int64(7), got.Generation)
	assert.NotEmpty(t, got.ConfigHash)
}

// Without a keyring entries are kept in clear. The first write with one
// encrypts them all; without it again they cannot be read, and stay.
func TestWithoutKeyRing(t *testing.T) {
	e := newEnv(t)
	noKeyRing := e.server(t, nil)
	modifyWith(t, noKeyRing, "a", `{"v":1}`)
	snap := e.snapshot(t)
	assert.Empty(t, snap.Spec.Configs["a"].Payload.KeyID)
	assert.NotContains(t, snap.Labels, config.EncryptionKeyIDKey)
	rsp, err := list(noKeyRing)
	require.NoError(t, err)
	require.Len(t, rsp.GetConfig(), 1)
	assert.JSONEq(t, `{"v":1}`, string(rsp.GetConfig()[0].GetConfig()[0].GetValue()))

	kr := keyRing(t, "k1", "k1")
	modifyWith(t, e.server(t, kr), "b", `{"v":2}`)
	snap = e.snapshot(t)
	a := snap.Spec.Configs["a"]
	assert.Equal(t, "k1", a.Payload.KeyID)
	assert.Equal(t, "k1", snap.Labels[config.EncryptionKeyIDKey])
	plain, err := kr.Decrypt(a.Payload)
	require.NoError(t, err)
	assert.Equal(t, kr.Fingerprint(plain), a.Payload.PlainHash)

	_, err = list(noKeyRing)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	modifyWith(t, noKeyRing, "b", `{"v":3}`)
	assert.Equal(t, a, e.snapshot(t).Spec.Configs["a"], "kept as it is")
}
