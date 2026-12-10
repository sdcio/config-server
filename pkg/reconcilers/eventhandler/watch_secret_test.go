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

package eventhandler

import (
	"context"
	"testing"

	invv1 "github.com/sdcio/config-server/apis/inv/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// recordingQueue records every request added by an event handler.
type recordingQueue struct {
	items []reconcile.Request
}

func (q *recordingQueue) Add(item reconcile.Request) {
	q.items = append(q.items, item)
}

func (q *recordingQueue) keys() []types.NamespacedName {
	keys := make([]types.NamespacedName, 0, len(q.items))
	for _, item := range q.items {
		keys = append(keys, item.NamespacedName)
	}
	return keys
}

func newFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, invv1.AddToScheme(s))
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

func testSecretObj(namespace, name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeBasicAuth,
	}
}

func testSchema(namespace, name string, credentials ...string) *invv1.Schema {
	repos := make([]*invv1.SchemaSpecRepository, 0, len(credentials))
	for _, cred := range credentials {
		repos = append(repos, &invv1.SchemaSpecRepository{
			Repository: invv1.Repository{
				RepoURL:     "https://github.com/example/" + name,
				Credentials: cred,
			},
		})
	}
	return &invv1.Schema{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       invv1.SchemaSpec{Repositories: repos},
	}
}

func TestSecretForSchemaEventHandler(t *testing.T) {
	c := newFakeClient(t,
		// two schemas sharing one secret: both must be requeued
		testSchema("ns1", "srl-24.10", "git-cred"),
		testSchema("ns1", "srl-25.3", "git-cred"),
		// two repos using the same secret: requeued once, not twice
		testSchema("ns1", "srl-multi", "git-cred", "git-cred"),
		// only the second repo uses the secret: still requeued
		testSchema("ns1", "sros-mixed", "", "git-cred"),
		// different secret: not requeued
		testSchema("ns1", "sros-25.3", "other-cred"),
		// same secret name in another namespace: not requeued
		testSchema("ns2", "srl-24.10", "git-cred"),
	)
	h := &SecretForSchemaEventHandler{Client: c, ControllerName: "schema"}

	q := &recordingQueue{}
	h.add(context.Background(), testSecretObj("ns1", "git-cred"), q)

	assert.ElementsMatch(t, []types.NamespacedName{
		{Namespace: "ns1", Name: "srl-24.10"},
		{Namespace: "ns1", Name: "srl-25.3"},
		{Namespace: "ns1", Name: "srl-multi"},
		{Namespace: "ns1", Name: "sros-mixed"},
	}, q.keys())
}

func TestSecretForSchemaEventHandlerNoMatch(t *testing.T) {
	c := newFakeClient(t, testSchema("ns1", "srl-24.10", "git-cred"))
	h := &SecretForSchemaEventHandler{Client: c, ControllerName: "schema"}

	q := &recordingQueue{}
	h.add(context.Background(), testSecretObj("ns1", "unrelated"), q)
	// a non-secret object is ignored
	h.add(context.Background(), testSchema("ns1", "srl-24.10", "git-cred"), q)

	assert.Empty(t, q.items)
}

func testWorkspace(namespace, name, credentials string) *invv1.Workspace {
	return &invv1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: invv1.WorkspaceSpec{
			Repository: invv1.Repository{
				RepoURL:     "https://github.com/example/" + name,
				Credentials: credentials,
			},
		},
	}
}

func TestSecretForWorkspaceEventHandler(t *testing.T) {
	c := newFakeClient(t,
		testWorkspace("ns1", "ws-a", "git-cred"),
		testWorkspace("ns1", "ws-b", "git-cred"),
		testWorkspace("ns1", "ws-c", "other-cred"),
		testWorkspace("ns2", "ws-a", "git-cred"),
	)
	h := &SecretForWorkspaceEventHandler{Client: c, ControllerName: "workspace"}

	q := &recordingQueue{}
	h.add(context.Background(), testSecretObj("ns1", "git-cred"), q)

	assert.ElementsMatch(t, []types.NamespacedName{
		{Namespace: "ns1", Name: "ws-a"},
		{Namespace: "ns1", Name: "ws-b"},
	}, q.keys())
}
